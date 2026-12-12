package adbnet

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	mdnsPort = 5353

	dnsTypeA    uint16 = 1
	dnsTypePTR  uint16 = 12
	dnsTypeTXT  uint16 = 16
	dnsTypeAAAA uint16 = 28
	dnsTypeSRV  uint16 = 33

	dnsClassIN uint16 = 1

	mdnsFollowUpCooldown = 2 * time.Second
)

var (
	mdnsGroup   = [4]byte{224, 0, 0, 251}
	mdnsUDPAddr = &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: mdnsPort}

	watchedMDNSServices = []string{
		"_adb-tls-connect._tcp.local.",
		"_adb._tcp.local.",
	}
)

type dnsQuestion struct {
	Name  string
	Type  uint16
	Class uint16
}

type dnsRR struct {
	Name      string
	Type      uint16
	Class     uint16
	TTL       uint32
	Data      []byte
	PtrName   string
	SRVPort   uint16
	SRVTarget string
	Addr      netip.Addr
}

type dnsPacket struct {
	ID          uint16
	Flags       uint16
	Questions   []dnsQuestion
	Answers     []dnsRR
	Authorities []dnsRR
	Additionals []dnsRR
}

func (p dnsPacket) isResponse() bool {
	return p.Flags&0x8000 != 0 || len(p.Answers) > 0 || len(p.Additionals) > 0 || len(p.Authorities) > 0
}

func buildDNSQuery(questions ...dnsQuestion) []byte {
	buf := make([]byte, 12, 64)
	binary.BigEndian.PutUint16(buf[0:2], 0) // ID = 0 per RFC 6762
	binary.BigEndian.PutUint16(buf[2:4], 0) // Standard query
	binary.BigEndian.PutUint16(buf[4:6], uint16(len(questions)))
	for _, q := range questions {
		buf = appendDNSName(buf, q.Name)
		cls := q.Class
		if cls == 0 {
			cls = dnsClassIN
		}
		buf = binary.BigEndian.AppendUint16(buf, q.Type)
		buf = binary.BigEndian.AppendUint16(buf, cls)
	}
	return buf
}

func appendDNSName(buf []byte, name string) []byte {
	trimmed := strings.TrimSuffix(name, ".")
	if trimmed == "" {
		return append(buf, 0)
	}
	for _, label := range strings.Split(trimmed, ".") {
		if len(label) == 0 || len(label) > 63 {
			continue
		}
		buf = append(buf, byte(len(label)))
		buf = append(buf, label...)
	}
	return append(buf, 0)
}

func decodeDNSName(pkt []byte, off int) (string, int, error) {
	if off < 0 || off >= len(pkt) {
		return "", 0, errors.New("dns: offset out of bounds")
	}
	var labels []string
	cur := off
	nextOff := -1
	jumps := 0

	for {
		if cur >= len(pkt) {
			return "", 0, errors.New("dns: truncated name")
		}
		b := pkt[cur]
		switch {
		case b == 0:
			if nextOff == -1 {
				nextOff = cur + 1
			}
			if len(labels) == 0 {
				return ".", nextOff, nil
			}
			return strings.Join(labels, ".") + ".", nextOff, nil
		case b&0xC0 == 0xC0:
			if cur+1 >= len(pkt) {
				return "", 0, errors.New("dns: truncated compression pointer")
			}
			ptr := int(binary.BigEndian.Uint16(pkt[cur:cur+2]) & 0x3FFF)
			if ptr >= len(pkt) {
				return "", 0, errors.New("dns: compression pointer out of bounds")
			}
			if nextOff == -1 {
				nextOff = cur + 2
			}
			jumps++
			if jumps > 16 {
				return "", 0, errors.New("dns: compression pointer loop")
			}
			cur = ptr
		case b&0xC0 != 0:
			return "", 0, fmt.Errorf("dns: invalid label tag 0x%02x", b)
		default:
			l := int(b)
			cur++
			if cur+l > len(pkt) {
				return "", 0, errors.New("dns: truncated label")
			}
			labels = append(labels, string(pkt[cur:cur+l]))
			cur += l
		}
	}
}

func parseDNSPacket(pkt []byte) (dnsPacket, error) {
	if len(pkt) < 12 {
		return dnsPacket{}, errors.New("dns: short header")
	}
	out := dnsPacket{
		ID:    binary.BigEndian.Uint16(pkt[0:2]),
		Flags: binary.BigEndian.Uint16(pkt[2:4]),
	}
	qd := int(binary.BigEndian.Uint16(pkt[4:6]))
	an := int(binary.BigEndian.Uint16(pkt[6:8]))
	ns := int(binary.BigEndian.Uint16(pkt[8:10]))
	ar := int(binary.BigEndian.Uint16(pkt[10:12]))

	off := 12
	for range qd {
		name, next, err := decodeDNSName(pkt, off)
		if err != nil {
			return out, err
		}
		if next+4 > len(pkt) {
			return out, errors.New("dns: truncated question")
		}
		out.Questions = append(out.Questions, dnsQuestion{
			Name:  name,
			Type:  binary.BigEndian.Uint16(pkt[next : next+2]),
			Class: binary.BigEndian.Uint16(pkt[next+2 : next+4]),
		})
		off = next + 4
	}

	var err error
	if out.Answers, off, err = parseRRs(pkt, off, an); err != nil {
		return out, err
	}
	if out.Authorities, off, err = parseRRs(pkt, off, ns); err != nil {
		return out, err
	}
	if out.Additionals, _, err = parseRRs(pkt, off, ar); err != nil {
		return out, err
	}
	return out, nil
}

func parseRRs(pkt []byte, off, count int) ([]dnsRR, int, error) {
	if count == 0 {
		return nil, off, nil
	}
	out := make([]dnsRR, 0, min(count, 32))
	for range count {
		name, next, err := decodeDNSName(pkt, off)
		if err != nil {
			return nil, 0, err
		}
		if next+10 > len(pkt) {
			return nil, 0, errors.New("dns: truncated RR header")
		}
		rrType := binary.BigEndian.Uint16(pkt[next : next+2])
		rrClass := binary.BigEndian.Uint16(pkt[next+2 : next+4])
		ttl := binary.BigEndian.Uint32(pkt[next+4 : next+8])
		rdlen := int(binary.BigEndian.Uint16(pkt[next+8 : next+10]))
		rdataOff := next + 10
		if rdataOff+rdlen > len(pkt) {
			return nil, 0, errors.New("dns: truncated RR rdata")
		}
		rr := dnsRR{
			Name:  name,
			Type:  rrType,
			Class: rrClass,
			TTL:   ttl,
			Data:  pkt[rdataOff : rdataOff+rdlen],
		}
		switch rrType {
		case dnsTypePTR:
			ptrName, _, err := decodeDNSName(pkt, rdataOff)
			if err == nil {
				rr.PtrName = ptrName
			}
		case dnsTypeSRV:
			if rdlen >= 6 {
				rr.SRVPort = binary.BigEndian.Uint16(pkt[rdataOff+4 : rdataOff+6])
				target, _, err := decodeDNSName(pkt, rdataOff+6)
				if err == nil {
					rr.SRVTarget = target
				}
			}
		case dnsTypeA:
			if rdlen == 4 {
				rr.Addr = netip.AddrFrom4([4]byte(rr.Data))
			}
		case dnsTypeAAAA:
			if rdlen == 16 {
				rr.Addr = netip.AddrFrom16([16]byte(rr.Data))
			}
		}
		out = append(out, rr)
		off = rdataOff + rdlen
	}
	return out, off, nil
}

type ptrEntry struct {
	Instance string
	Expires  time.Time
}

type srvEntry struct {
	Target  string
	Port    uint16
	Expires time.Time
}

type addrEntry struct {
	Addr    netip.Addr
	Expires time.Time
}

type mdnsCache struct {
	ptrs      map[string]map[string]ptrEntry // serviceLower -> instanceLower -> ptrEntry
	srvs      map[string]srvEntry            // instanceLower -> srvEntry
	addrs4    map[string][]addrEntry         // hostLower -> []addrEntry
	addrs6    map[string][]addrEntry         // hostLower -> []addrEntry
	lastQuery map[string]time.Time
}

func newMDNSCache() *mdnsCache {
	return &mdnsCache{
		ptrs:      map[string]map[string]ptrEntry{},
		srvs:      map[string]srvEntry{},
		addrs4:    map[string][]addrEntry{},
		addrs6:    map[string][]addrEntry{},
		lastQuery: map[string]time.Time{},
	}
}

func isWatchedService(svcLower string) bool {
	for _, s := range watchedMDNSServices {
		if svcLower == s {
			return true
		}
	}
	return false
}

func serviceShortName(svcLower string) string {
	return strings.TrimSuffix(svcLower, ".local.")
}

func instanceShortName(instance, svcLower string) string {
	lower := strings.ToLower(instance)
	suffix := "." + svcLower
	if strings.HasSuffix(lower, suffix) && len(instance) > len(suffix) {
		return instance[:len(instance)-len(suffix)]
	}
	if head, _, ok := strings.Cut(strings.TrimSuffix(instance, "."), "."); ok {
		return head
	}
	return strings.TrimSuffix(instance, ".")
}

func (c *mdnsCache) ingest(pkt dnsPacket, now time.Time) ([]Endpoint, []dnsQuestion) {
	if !pkt.isResponse() {
		return nil, nil
	}

	// Process all sections first so PTR+SRV+A packed into one response resolve immediately.
	for _, rr := range pkt.Answers {
		c.applyRR(rr, now)
	}
	for _, rr := range pkt.Additionals {
		c.applyRR(rr, now)
	}
	for _, rr := range pkt.Authorities {
		c.applyRR(rr, now)
	}

	c.prune(now)

	var endpoints []Endpoint
	var followUps []dnsQuestion
	seenFollowUp := map[string]bool{}
	addFollowUp := func(q dnsQuestion) {
		key := strconv.Itoa(int(q.Type)) + ":" + strings.ToLower(q.Name)
		if seenFollowUp[key] {
			return
		}
		if last, ok := c.lastQuery[key]; ok && now.Sub(last) < mdnsFollowUpCooldown {
			return
		}
		c.lastQuery[key] = now
		seenFollowUp[key] = true
		followUps = append(followUps, q)
	}

	for _, svcLower := range watchedMDNSServices {
		instMap := c.ptrs[svcLower]
		for instLower, ptr := range instMap {
			srv, ok := c.srvs[instLower]
			if !ok {
				addFollowUp(dnsQuestion{Name: ptr.Instance, Type: dnsTypeSRV, Class: dnsClassIN})
				continue
			}
			if srv.Port == 0 || srv.Target == "" {
				continue
			}
			ip, ok := c.pickAddr(strings.ToLower(srv.Target))
			if !ok {
				addFollowUp(dnsQuestion{Name: srv.Target, Type: dnsTypeA, Class: dnsClassIN})
				continue
			}
			endpoints = append(endpoints, Endpoint{
				Addr:     net.JoinHostPort(ip.String(), strconv.Itoa(int(srv.Port))),
				Instance: instanceShortName(ptr.Instance, svcLower),
				Service:  serviceShortName(svcLower),
				Source:   "mdns",
			})
		}
	}
	return endpoints, followUps
}

func (c *mdnsCache) hasServiceInstance(serviceShort, instance string) bool {
	svcLower := strings.ToLower(serviceShort) + ".local."
	instMap := c.ptrs[svcLower]
	for instLower, ptr := range instMap {
		if !strings.EqualFold(instanceShortName(ptr.Instance, svcLower), instance) {
			continue
		}
		srv, ok := c.srvs[instLower]
		if !ok || srv.Port == 0 || srv.Target == "" {
			continue
		}
		if _, ok := c.pickAddr(strings.ToLower(srv.Target)); ok {
			return true
		}
	}
	return false
}

func (c *mdnsCache) applyRR(rr dnsRR, now time.Time) {
	nameLower := strings.ToLower(rr.Name)
	cacheFlush := rr.Class&0x8000 != 0
	expires := now.Add(time.Duration(rr.TTL) * time.Second)

	switch rr.Type {
	case dnsTypePTR:
		if !isWatchedService(nameLower) || rr.PtrName == "" {
			return
		}
		instLower := strings.ToLower(rr.PtrName)
		if rr.TTL == 0 {
			if m := c.ptrs[nameLower]; m != nil {
				delete(m, instLower)
			}
			return
		}
		m := c.ptrs[nameLower]
		if m == nil {
			m = map[string]ptrEntry{}
			c.ptrs[nameLower] = m
		}
		m[instLower] = ptrEntry{Instance: rr.PtrName, Expires: expires}

	case dnsTypeSRV:
		if rr.TTL == 0 {
			delete(c.srvs, nameLower)
			return
		}
		if rr.SRVTarget == "" {
			return
		}
		c.srvs[nameLower] = srvEntry{
			Target:  rr.SRVTarget,
			Port:    rr.SRVPort,
			Expires: expires,
		}

	case dnsTypeA:
		if !rr.Addr.Is4() {
			return
		}
		c.addrs4[nameLower] = updateAddrList(c.addrs4[nameLower], rr.Addr, rr.TTL, expires, cacheFlush)

	case dnsTypeAAAA:
		if !rr.Addr.Is6() {
			return
		}
		c.addrs6[nameLower] = updateAddrList(c.addrs6[nameLower], rr.Addr, rr.TTL, expires, cacheFlush)
	}
}

func updateAddrList(list []addrEntry, addr netip.Addr, ttl uint32, expires time.Time, cacheFlush bool) []addrEntry {
	if ttl == 0 {
		out := list[:0]
		for _, e := range list {
			if e.Addr != addr {
				out = append(out, e)
			}
		}
		return out
	}
	entry := addrEntry{Addr: addr, Expires: expires}
	if cacheFlush {
		return []addrEntry{entry}
	}
	for i := range list {
		if list[i].Addr == addr {
			list[i] = entry
			return list
		}
	}
	return append(list, entry)
}

func (c *mdnsCache) prune(now time.Time) {
	for svc, m := range c.ptrs {
		for inst, e := range m {
			if !e.Expires.After(now) {
				delete(m, inst)
			}
		}
		if len(m) == 0 {
			delete(c.ptrs, svc)
		}
	}
	for inst, e := range c.srvs {
		if !e.Expires.After(now) {
			delete(c.srvs, inst)
		}
	}
	pruneAddrMap(c.addrs4, now)
	pruneAddrMap(c.addrs6, now)
}

func pruneAddrMap(m map[string][]addrEntry, now time.Time) {
	for host, list := range m {
		kept := list[:0]
		for _, e := range list {
			if e.Expires.After(now) {
				kept = append(kept, e)
			}
		}
		if len(kept) == 0 {
			delete(m, host)
		} else {
			m[host] = kept
		}
	}
}

func (c *mdnsCache) pickAddr(hostLower string) (netip.Addr, bool) {
	for _, e := range c.addrs4[hostLower] {
		return e.Addr, true
	}
	for _, e := range c.addrs6[hostLower] {
		if !e.Addr.IsLinkLocalUnicast() && !e.Addr.IsLinkLocalMulticast() {
			return e.Addr, true
		}
	}
	return netip.Addr{}, false
}

func browseQuestions() []dnsQuestion {
	qs := make([]dnsQuestion, 0, len(watchedMDNSServices))
	for _, svc := range watchedMDNSServices {
		qs = append(qs, dnsQuestion{Name: svc, Type: dnsTypePTR, Class: dnsClassIN})
	}
	return qs
}

func openMDNSSocket(ctx context.Context) (*net.UDPConn, bool, error) {
	lc := net.ListenConfig{
		Control: func(network, address string, c syscall.RawConn) error {
			var sockErr error
			if err := c.Control(func(fd uintptr) {
				if err := syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1); err != nil {
					sockErr = err
					return
				}
				_ = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEPORT, 1)
			}); err != nil {
				return err
			}
			return sockErr
		},
	}
	pc, err := lc.ListenPacket(ctx, "udp4", ":5353")
	bound5353 := err == nil
	if err == nil {
		uc := pc.(*net.UDPConn)
		setMDNSMulticastOpts(uc)
		return uc, true, nil
	}
	uc, ferr := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if ferr != nil {
		return nil, bound5353, fmt.Errorf("listen :5353 (%w) and fallback (%w)", err, ferr)
	}
	setMDNSMulticastOpts(uc)
	return uc, false, nil
}

func setMDNSMulticastOpts(uc *net.UDPConn) {
	raw, err := uc.SyscallConn()
	if err != nil {
		return
	}
	_ = raw.Control(func(fd uintptr) {
		_ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, syscall.IP_MULTICAST_TTL, 255)
		_ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, syscall.IP_MULTICAST_LOOP, 1)
	})
}

func activeMulticastIPv4s() []netip.Addr {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []netip.Addr
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 ||
			ifc.Flags&net.FlagMulticast == 0 ||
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
			if !ok || !addr.Is4() || addr.IsLoopback() || addr.IsUnspecified() || addr.IsLinkLocalUnicast() {
				continue
			}
			out = append(out, addr)
		}
	}
	return out
}

func joinMDNSGroups(uc *net.UDPConn, joined map[netip.Addr]bool) []netip.Addr {
	ifAddrs := activeMulticastIPv4s()
	raw, err := uc.SyscallConn()
	if err != nil {
		return ifAddrs
	}
	_ = raw.Control(func(fd uintptr) {
		for _, ip4 := range ifAddrs {
			if joined[ip4] {
				continue
			}
			mreq := &syscall.IPMreq{
				Multiaddr: mdnsGroup,
				Interface: ip4.As4(),
			}
			err := syscall.SetsockoptIPMreq(int(fd), syscall.IPPROTO_IP, syscall.IP_ADD_MEMBERSHIP, mreq)
			if err == nil || errors.Is(err, syscall.EADDRINUSE) {
				joined[ip4] = true
			}
		}
		if len(ifAddrs) == 0 && !joined[netip.IPv4Unspecified()] {
			mreq := &syscall.IPMreq{Multiaddr: mdnsGroup}
			if err := syscall.SetsockoptIPMreq(int(fd), syscall.IPPROTO_IP, syscall.IP_ADD_MEMBERSHIP, mreq); err == nil {
				joined[netip.IPv4Unspecified()] = true
			}
		}
	})
	return ifAddrs
}

func sendMDNSQuery(uc *net.UDPConn, sendMu *sync.Mutex, ifAddrs []netip.Addr, questions ...dnsQuestion) {
	if len(questions) == 0 {
		return
	}
	pkt := buildDNSQuery(questions...)
	sendMu.Lock()
	defer sendMu.Unlock()
	if len(ifAddrs) == 0 {
		_, _ = uc.WriteToUDP(pkt, mdnsUDPAddr)
		return
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		_, _ = uc.WriteToUDP(pkt, mdnsUDPAddr)
		return
	}
	for _, ip4 := range ifAddrs {
		_ = raw.Control(func(fd uintptr) {
			_ = syscall.SetsockoptInet4Addr(int(fd), syscall.IPPROTO_IP, syscall.IP_MULTICAST_IF, ip4.As4())
		})
		_, _ = uc.WriteToUDP(pkt, mdnsUDPAddr)
	}
}

func runMDNS(ctx context.Context, logger *log.Logger, onFound func(Endpoint)) {
	for ctx.Err() == nil {
		uc, bound5353, err := openMDNSSocket(ctx)
		if err != nil {
			if logger != nil && ctx.Err() == nil {
				logger.Printf("adb mdns: %v", err)
			}
			t := time.NewTimer(5 * time.Second)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C:
				continue
			}
		}
		if !bound5353 && logger != nil {
			logger.Printf("adb mdns: port 5353 unavailable, using ephemeral fallback socket")
		}
		runMDNSSession(ctx, uc, bound5353, logger, onFound)
		uc.Close()
		if ctx.Err() != nil {
			return
		}
		t := time.NewTimer(2 * time.Second)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

func formatIPAddrs(addrs []netip.Addr) string {
	if len(addrs) == 0 {
		return "default"
	}
	parts := make([]string, len(addrs))
	for i, a := range addrs {
		parts[i] = a.String()
	}
	return strings.Join(parts, ", ")
}

func runMDNSSession(ctx context.Context, uc *net.UDPConn, bound5353 bool, logger *log.Logger, onFound func(Endpoint)) {
	stop := context.AfterFunc(ctx, func() { uc.Close() })
	defer stop()

	var (
		sendMu sync.Mutex
		ifMu   sync.Mutex
		joined = map[netip.Addr]bool{}
	)
	ifAddrs := joinMDNSGroups(uc, joined)
	if logger != nil {
		sockDesc := ":5353"
		if !bound5353 {
			sockDesc = "ephemeral socket"
		}
		logger.Printf("adb mdns: listening on %s for _adb-tls-connect._tcp, _adb._tcp (interfaces: %s)", sockDesc, formatIPAddrs(ifAddrs))
	}
	getIfAddrs := func(refresh bool) []netip.Addr {
		ifMu.Lock()
		defer ifMu.Unlock()
		if refresh {
			next := joinMDNSGroups(uc, joined)
			if logger != nil && !slices.Equal(next, ifAddrs) {
				logger.Printf("adb mdns: interfaces updated (%s)", formatIPAddrs(next))
			}
			ifAddrs = next
		}
		return ifAddrs
	}

	// Send initial queries at t=0, +1s, +3s, then every 30s.
	qDone := make(chan struct{})
	defer close(qDone)
	go func() {
		browse := browseQuestions()
		sendMDNSQuery(uc, &sendMu, getIfAddrs(false), browse...)
		for _, delay := range []time.Duration{1 * time.Second, 2 * time.Second} {
			t := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-qDone:
				t.Stop()
				return
			case <-t.C:
				sendMDNSQuery(uc, &sendMu, getIfAddrs(false), browse...)
			}
		}
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-qDone:
				return
			case <-ticker.C:
				sendMDNSQuery(uc, &sendMu, getIfAddrs(true), browse...)
			}
		}
	}()

	cache := newMDNSCache()
	announced := map[string]Endpoint{}
	buf := make([]byte, 8192)
	for {
		n, _, err := uc.ReadFromUDP(buf)
		if err != nil {
			return
		}
		pkt, err := parseDNSPacket(buf[:n])
		if err != nil {
			continue
		}
		endpoints, followUps := cache.ingest(pkt, time.Now())
		if len(followUps) > 0 {
			sendMDNSQuery(uc, &sendMu, getIfAddrs(false), followUps...)
		}
		if pkt.isResponse() && logger != nil {
			for key, prev := range announced {
				if !cache.hasServiceInstance(prev.Service, prev.Instance) {
					logger.Printf("adb mdns: lost %s (%s, %s)", prev.Addr, prev.Service, prev.Instance)
					delete(announced, key)
				}
			}
		}
		for _, ep := range endpoints {
			key := strings.ToLower(ep.Service + "\x00" + ep.Instance)
			if prev, ok := announced[key]; !ok || prev.Addr != ep.Addr {
				if logger != nil {
					logger.Printf("adb mdns: found %s (%s, %s)", ep.Addr, ep.Service, ep.Instance)
				}
				announced[key] = ep
			}
			onFound(ep)
		}
	}
}
