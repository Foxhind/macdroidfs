// Package adbnet discovers Android devices on the local network over mDNS
// (DNS-SD) and bidirectional local IPv4 subnet scanning, and connects the
// local adb server to them.
package adbnet

import (
	"context"
	"encoding/binary"
	"net"
	"net/netip"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultADBPort is the classic ADB over TCP/IP port.
	DefaultADBPort = 5555

	defaultMaxHostsPerSubnet = 1024
	defaultDialTimeout       = 450 * time.Millisecond
	defaultScanWorkers       = 48
)

// Endpoint is a discovered network ADB target.
type Endpoint struct {
	Addr     string // host:port passed to adb connect
	Instance string // mDNS instance name, e.g. "adb-XXXX-YYYY"
	Service  string // mDNS service type without .local., e.g. "_adb-tls-connect._tcp"
	Source   string // "mdns" or "subnet"
	Iface    string // network interface name when known
}

// Subnet describes one active local IPv4 subnet on the host.
type Subnet struct {
	Iface   string
	LocalIP netip.Addr
	Prefix  netip.Prefix
	Gateway netip.Addr
	Default bool
}

type defaultRoute struct {
	Gateway netip.Addr
	Iface   string
}

// DefaultGateway returns the IPv4 default gateway and interface used to reach
// the internet, or a zero Addr if none is found.
func DefaultGateway(ctx context.Context) (netip.Addr, string) {
	gw, iface := routeDefault(ctx)
	if gw.IsValid() && gw.Is4() {
		return gw, iface
	}
	for _, fb := range netstatDefaults(ctx) {
		if fb.Gateway.IsValid() && fb.Gateway.Is4() {
			return fb.Gateway, fb.Iface
		}
	}
	return netip.Addr{}, iface
}

func routeDefault(ctx context.Context) (netip.Addr, string) {
	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, "/sbin/route", "-n", "get", "default").Output()
	if err != nil {
		return netip.Addr{}, ""
	}
	return parseRouteDefault(string(out))
}

func parseRouteDefault(out string) (netip.Addr, string) {
	var gw netip.Addr
	var iface string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "gateway:"); ok {
			if addr, err := netip.ParseAddr(strings.TrimSpace(rest)); err == nil && addr.Is4() {
				gw = addr
			}
		} else if rest, ok := strings.CutPrefix(line, "interface:"); ok {
			iface = strings.TrimSpace(rest)
		}
	}
	return gw, iface
}

func netstatDefaults(ctx context.Context) []defaultRoute {
	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, "/usr/sbin/netstat", "-rn", "-f", "inet").Output()
	if err != nil {
		return nil
	}
	return parseNetstatDefaults(string(out))
}

func parseNetstatDefaults(out string) []defaultRoute {
	var routes []defaultRoute
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 || fields[0] != "default" {
			continue
		}
		addr, err := netip.ParseAddr(fields[1])
		if err != nil || !addr.Is4() {
			continue
		}
		flags := fields[2]
		if !strings.Contains(flags, "U") || !strings.Contains(flags, "G") {
			continue
		}
		routes = append(routes, defaultRoute{Gateway: addr, Iface: fields[3]})
	}
	return routes
}

// LocalSubnets enumerates active non-loopback, non-point-to-point IPv4 subnets,
// ordered with the internet default gateway subnet first. It also returns the
// set of the host's own local IPv4 addresses.
func LocalSubnets(ctx context.Context) ([]Subnet, map[netip.Addr]bool, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, nil, err
	}
	ownIPs := map[netip.Addr]bool{}
	var raw []Subnet
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 ||
			ifc.Flags&net.FlagLoopback != 0 ||
			ifc.Flags&net.FlagPointToPoint != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipNet.IP.To4()
			if ip4 == nil {
				continue
			}
			addr, ok := netip.AddrFromSlice(ip4)
			if !ok || !addr.Is4() {
				continue
			}
			if addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsMulticast() || addr.IsUnspecified() {
				continue
			}
			ones, bits := ipNet.Mask.Size()
			if bits != 32 || ones <= 0 || ones >= 32 {
				continue
			}
			ownIPs[addr] = true
			prefix := netip.PrefixFrom(addr, ones).Masked()
			raw = append(raw, Subnet{
				Iface:   ifc.Name,
				LocalIP: addr,
				Prefix:  prefix,
			})
		}
	}

	gw, gwIface := routeDefault(ctx)
	var fallbacks []defaultRoute
	if !gw.IsValid() || !anySubnetContains(raw, gw) {
		fallbacks = netstatDefaults(ctx)
	}
	return orderSubnets(raw, gw, gwIface, fallbacks), ownIPs, nil
}

func anySubnetContains(subnets []Subnet, addr netip.Addr) bool {
	if !addr.IsValid() || !addr.Is4() {
		return false
	}
	for _, s := range subnets {
		if s.Prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func orderSubnets(raw []Subnet, gw netip.Addr, gwIface string, fallbackGWs []defaultRoute) []Subnet {
	if len(raw) == 0 {
		return nil
	}
	subnets := slices.Clone(raw)

	defIdx := -1
	var defGW netip.Addr

	// 1. Prefer a subnet containing the primary default gateway.
	if gw.IsValid() && gw.Is4() {
		for i, s := range subnets {
			if s.Prefix.Contains(gw) {
				if defIdx == -1 || (s.Iface == gwIface && subnets[defIdx].Iface != gwIface) {
					defIdx = i
					defGW = gw
				}
			}
		}
	}

	// 2. Fall back to netstat default gateways (e.g. when a VPN owns route default).
	if defIdx == -1 {
		for _, fb := range fallbackGWs {
			if !fb.Gateway.IsValid() || !fb.Gateway.Is4() {
				continue
			}
			for i, s := range subnets {
				if s.Prefix.Contains(fb.Gateway) {
					if defIdx == -1 || (s.Iface == fb.Iface && subnets[defIdx].Iface != fb.Iface) {
						defIdx = i
						defGW = fb.Gateway
					}
				}
			}
			if defIdx != -1 {
				break
			}
		}
	}

	// 3. Fall back to matching the default route's interface name.
	if defIdx == -1 && gwIface != "" {
		for i, s := range subnets {
			if s.Iface == gwIface {
				defIdx = i
				break
			}
		}
	}

	if defIdx != -1 {
		subnets[defIdx].Default = true
		subnets[defIdx].Gateway = defGW
	}

	// Deduplicate by masked prefix, keeping the preferred entry.
	byPrefix := make(map[netip.Prefix]Subnet, len(subnets))
	for _, s := range subnets {
		key := s.Prefix.Masked()
		prev, exists := byPrefix[key]
		if !exists || subnetBetter(s, prev) {
			byPrefix[key] = s
		}
	}

	out := make([]Subnet, 0, len(byPrefix))
	for _, s := range byPrefix {
		out = append(out, s)
	}
	slices.SortFunc(out, compareSubnets)
	return out
}

func subnetBetter(a, b Subnet) bool {
	if a.Default != b.Default {
		return a.Default
	}
	aEn := strings.HasPrefix(a.Iface, "en")
	bEn := strings.HasPrefix(b.Iface, "en")
	if aEn != bEn {
		return aEn
	}
	if a.Iface != b.Iface {
		return a.Iface < b.Iface
	}
	return a.LocalIP.Less(b.LocalIP)
}

func compareSubnets(a, b Subnet) int {
	if a.Default != b.Default {
		if a.Default {
			return -1
		}
		return 1
	}
	aPriv, bPriv := a.LocalIP.IsPrivate(), b.LocalIP.IsPrivate()
	if aPriv != bPriv {
		if aPriv {
			return -1
		}
		return 1
	}
	aEn, bEn := strings.HasPrefix(a.Iface, "en"), strings.HasPrefix(b.Iface, "en")
	if aEn != bEn {
		if aEn {
			return -1
		}
		return 1
	}
	if a.Iface != b.Iface {
		return strings.Compare(a.Iface, b.Iface)
	}
	return a.LocalIP.Compare(b.LocalIP)
}

func addrToU32(a netip.Addr) uint32 {
	b := a.As4()
	return binary.BigEndian.Uint32(b[:])
}

func u32ToAddr(v uint32) netip.Addr {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], v)
	return netip.AddrFrom4(b)
}

// BidirectionalIPs returns up to maxHosts host IPv4 addresses within prefix,
// ordered outward from localIP in both directions (+1, -1, +2, -2, ...).
// localIP itself, the network address, and the broadcast address are never
// included (for /31 point-to-point prefixes, the peer address is returned).
func BidirectionalIPs(localIP netip.Addr, prefix netip.Prefix, maxHosts int) []netip.Addr {
	if !localIP.Is4() || !prefix.IsValid() || prefix.Bits() >= 32 || maxHosts <= 0 {
		return nil
	}
	masked := prefix.Masked()
	netU32 := addrToU32(masked.Addr())
	hostBits := 32 - masked.Bits()
	bcastU32 := netU32 | uint32((uint64(1)<<hostBits)-1)

	firstHost, lastHost := netU32+1, bcastU32-1
	if masked.Bits() == 31 {
		firstHost, lastHost = netU32, netU32+1
	}
	if firstHost > lastHost {
		return nil
	}

	self := addrToU32(localIP)
	out := make([]netip.Addr, 0, min(maxHosts, int(lastHost-firstHost+1)))
	for d := uint32(1); len(out) < maxHosts; d++ {
		added := false
		if self <= lastHost && lastHost-self >= d {
			cand := self + d
			if cand >= firstHost {
				out = append(out, u32ToAddr(cand))
				added = true
			}
		}
		if len(out) < maxHosts && self >= firstHost && self-firstHost >= d {
			cand := self - d
			if cand <= lastHost {
				out = append(out, u32ToAddr(cand))
				added = true
			}
		}
		if !added {
			break
		}
	}
	return out
}

type dialFunc func(ctx context.Context, addr string) (net.Conn, error)

type scanStats struct {
	Probed  int
	Skipped int
	Found   int
}

func scanSubnet(
	ctx context.Context,
	s Subnet,
	port int,
	maxHosts int,
	workers int,
	dial dialFunc,
	skip func(netip.Addr) bool,
	onFound func(Endpoint),
) scanStats {
	targets := BidirectionalIPs(s.LocalIP, s.Prefix, maxHosts)
	if len(targets) == 0 {
		return scanStats{}
	}
	if workers <= 0 {
		workers = defaultScanWorkers
	}
	if workers > len(targets) {
		workers = len(targets)
	}

	var probed, skipped, found atomic.Int64
	jobs := make(chan netip.Addr)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ip := range jobs {
				if ctx.Err() != nil {
					return
				}
				if skip != nil && skip(ip) {
					skipped.Add(1)
					continue
				}
				probed.Add(1)
				addr := net.JoinHostPort(ip.String(), strconv.Itoa(port))
				dctx, cancel := context.WithTimeout(ctx, defaultDialTimeout)
				conn, err := dial(dctx, addr)
				cancel()
				if err != nil {
					continue
				}
				conn.Close()
				found.Add(1)
				// Give adbd a moment to return to accept() before adb connect dials it.
				t := time.NewTimer(30 * time.Millisecond)
				select {
				case <-ctx.Done():
					t.Stop()
					return
				case <-t.C:
				}
				onFound(Endpoint{
					Addr:   addr,
					Source: "subnet",
					Iface:  s.Iface,
				})
			}
		}()
	}

	for _, ip := range targets {
		select {
		case <-ctx.Done():
			close(jobs)
			wg.Wait()
			return scanStats{
				Probed:  int(probed.Load()),
				Skipped: int(skipped.Load()),
				Found:   int(found.Load()),
			}
		case jobs <- ip:
		}
	}
	close(jobs)
	wg.Wait()
	return scanStats{
		Probed:  int(probed.Load()),
		Skipped: int(skipped.Load()),
		Found:   int(found.Load()),
	}
}
