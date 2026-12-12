package adbnet

import (
	"context"
	"log"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Foxhind/macdroidfs/internal/adb"
)

const (
	defaultScanInterval     = 30 * time.Second
	defaultConnectWorkers   = 4
	offlineReconnectGrace   = 10 * time.Second
	initialFailureBackoff   = 30 * time.Second
	maxFailureBackoff       = 5 * time.Minute
	connectOperationTimeout = 10 * time.Second
)

// ADBConnector is the subset of *adb.Client used by Discoverer.
type ADBConnector interface {
	Connect(ctx context.Context, addr string) (string, error)
	Disconnect(ctx context.Context, addr string) error
}

// Config configures network ADB discovery.
type Config struct {
	MDNS         bool
	SubnetScan   bool
	Port         int
	Serial       string
	ScanInterval time.Duration
	Log          *log.Logger
}

type failState struct {
	until   time.Time
	backoff time.Duration
	logged  bool
}

// Discoverer watches the local network for ADB devices via mDNS and
// bidirectional subnet scanning, and connects the local adb server to them.
type Discoverer struct {
	adb ADBConnector
	cfg Config

	mu           sync.Mutex
	activeAddrs  map[string]bool
	activeMDNS   map[string]bool
	offlineSince map[string]time.Time
	connecting   map[string]bool
	failUntil    map[string]failState
	lastMDNSAddr map[string]string
	loggedSkip   map[string]bool

	sem         chan struct{}
	nowFunc     func() time.Time
	dial        dialFunc
	subnetsFunc func(context.Context) ([]Subnet, map[netip.Addr]bool, error)
	mdnsRunner  func(context.Context, *log.Logger, func(Endpoint))
}

// New returns a Discoverer configured with cfg.
func New(connector ADBConnector, cfg Config) *Discoverer {
	if cfg.Port <= 0 {
		cfg.Port = DefaultADBPort
	}
	if cfg.ScanInterval <= 0 {
		cfg.ScanInterval = defaultScanInterval
	}
	return &Discoverer{
		adb:          connector,
		cfg:          cfg,
		activeAddrs:  map[string]bool{},
		activeMDNS:   map[string]bool{},
		offlineSince: map[string]time.Time{},
		connecting:   map[string]bool{},
		failUntil:    map[string]failState{},
		lastMDNSAddr: map[string]string{},
		loggedSkip:   map[string]bool{},
		sem:          make(chan struct{}, defaultConnectWorkers),
		nowFunc: time.Now,
		dial: func(ctx context.Context, addr string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		},
		subnetsFunc: LocalSubnets,
		mdnsRunner:   runMDNS,
	}
}

func (d *Discoverer) now() time.Time {
	if d.nowFunc != nil {
		return d.nowFunc()
	}
	return time.Now()
}

func (d *Discoverer) logf(format string, args ...any) {
	if d.cfg.Log != nil {
		d.cfg.Log.Printf(format, args...)
	}
}

func onOff(v bool) string {
	if v {
		return "on"
	}
	return "off"
}

func epDesc(ep Endpoint) string {
	switch {
	case ep.Source == "mdns" && ep.Instance != "":
		return ep.Source + ", " + ep.Instance
	case ep.Iface != "":
		return ep.Source + " on " + ep.Iface
	default:
		return ep.Source
	}
}

// UpdateDevices updates the discoverer with the latest list from `adb devices -l`
// so already-connected devices are not probed or reconnected unnecessarily.
func (d *Discoverer) UpdateDevices(list []adb.Device) {
	now := d.now()
	activeAddrs := make(map[string]bool, len(list))
	activeMDNS := make(map[string]bool, len(list))
	nowOffline := map[string]bool{}

	d.mu.Lock()
	defer d.mu.Unlock()
	for _, dev := range list {
		switch dev.State {
		case "device", "unauthorized":
			activeAddrs[dev.Serial] = true
			norm := strings.TrimSuffix(strings.ToLower(dev.Serial), ".")
			if norm != "" {
				activeMDNS[norm] = true
			}
			delete(d.failUntil, dev.Serial)
			delete(d.offlineSince, dev.Serial)
		case "offline":
			nowOffline[dev.Serial] = true
			if _, ok := d.offlineSince[dev.Serial]; !ok {
				d.offlineSince[dev.Serial] = now
			}
		}
	}
	for serial := range d.offlineSince {
		if !nowOffline[serial] {
			delete(d.offlineSince, serial)
		}
	}
	for key := range d.loggedSkip {
		if !activeMDNS[key] {
			delete(d.loggedSkip, key)
		}
	}
	d.activeAddrs = activeAddrs
	d.activeMDNS = activeMDNS
}

func (d *Discoverer) matchesSerial(ep Endpoint) bool {
	if d.cfg.Serial == "" {
		return true
	}
	if ep.Addr == d.cfg.Serial {
		return true
	}
	if ep.Source == "mdns" && ep.Instance != "" {
		return strings.Contains(ep.Instance, d.cfg.Serial) ||
			strings.HasPrefix(d.cfg.Serial, ep.Instance+".")
	}
	return false
}

func (d *Discoverer) subnetScanAllowed() bool {
	if d.cfg.Serial == "" {
		return true
	}
	host, port, err := net.SplitHostPort(d.cfg.Serial)
	return err == nil && host != "" && port != ""
}

func (d *Discoverer) shouldSkipProbe(ip netip.Addr, ownIPs map[netip.Addr]bool) bool {
	if ownIPs[ip] {
		return true
	}
	addr := net.JoinHostPort(ip.String(), strconv.Itoa(d.cfg.Port))
	if d.cfg.Serial != "" && addr != d.cfg.Serial {
		return true
	}
	now := d.now()

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.activeAddrs[addr] || d.connecting[addr] {
		return true
	}
	if fs, ok := d.failUntil[addr]; ok && now.Before(fs.until) {
		return true
	}
	if since, ok := d.offlineSince[addr]; ok && now.Sub(since) < offlineReconnectGrace {
		return true
	}
	return false
}

func (d *Discoverer) handleEndpoint(ctx context.Context, ep Endpoint) {
	if ctx.Err() != nil || ep.Addr == "" || !d.matchesSerial(ep) {
		return
	}

	now := d.now()
	var mdnsKey string
	if ep.Source == "mdns" && ep.Instance != "" && ep.Service != "" {
		mdnsKey = strings.ToLower(ep.Instance + "." + ep.Service)
	}

	var needDisconnect bool
	d.mu.Lock()
	if d.activeAddrs[ep.Addr] {
		d.mu.Unlock()
		return
	}
	if mdnsKey != "" && d.activeMDNS[mdnsKey] {
		shouldLog := !d.loggedSkip[mdnsKey]
		d.loggedSkip[mdnsKey] = true
		d.mu.Unlock()
		if shouldLog {
			d.logf("adb discovery: skipping %s (%s already connected in adb)", ep.Addr, ep.Instance)
		}
		return
	}
	if mdnsKey != "" {
		if prevAddr, seen := d.lastMDNSAddr[mdnsKey]; seen && prevAddr != ep.Addr {
			delete(d.failUntil, ep.Addr)
		}
		d.lastMDNSAddr[mdnsKey] = ep.Addr
	}
	if d.connecting[ep.Addr] {
		d.mu.Unlock()
		return
	}
	if fs, ok := d.failUntil[ep.Addr]; ok && now.Before(fs.until) {
		d.mu.Unlock()
		return
	}
	if since, ok := d.offlineSince[ep.Addr]; ok {
		if now.Sub(since) < offlineReconnectGrace {
			d.mu.Unlock()
			return
		}
		needDisconnect = true
	}
	d.connecting[ep.Addr] = true
	d.mu.Unlock()

	select {
	case d.sem <- struct{}{}:
	case <-ctx.Done():
		d.mu.Lock()
		delete(d.connecting, ep.Addr)
		d.mu.Unlock()
		return
	}
	defer func() {
		<-d.sem
		d.mu.Lock()
		delete(d.connecting, ep.Addr)
		d.mu.Unlock()
	}()

	if needDisconnect {
		d.logf("adb discovery: reconnecting offline device %s", ep.Addr)
		dctx, dcancel := context.WithTimeout(ctx, connectOperationTimeout)
		_ = d.adb.Disconnect(dctx, ep.Addr)
		dcancel()
	}

	d.logf("adb discovery: connecting to %s (%s)", ep.Addr, epDesc(ep))
	cctx, cancel := context.WithTimeout(ctx, connectOperationTimeout)
	msg, err := d.adb.Connect(cctx, ep.Addr)
	cancel()

	if err != nil {
		if ctx.Err() != nil {
			return
		}
		d.mu.Lock()
		fs := d.failUntil[ep.Addr]
		if fs.backoff <= 0 {
			fs.backoff = initialFailureBackoff
		} else {
			fs.backoff = min(fs.backoff*2, maxFailureBackoff)
		}
		fs.until = d.now().Add(fs.backoff)
		shouldLog := !fs.logged
		fs.logged = true
		d.failUntil[ep.Addr] = fs
		d.mu.Unlock()
		if shouldLog {
			d.logf("adb discovery: %v (retrying after %s)", err, fs.backoff)
		}
		return
	}

	d.mu.Lock()
	delete(d.failUntil, ep.Addr)
	if needDisconnect {
		d.offlineSince[ep.Addr] = d.now()
	}
	d.mu.Unlock()

	summary := strings.TrimSpace(msg)
	if summary == "" {
		summary = "connected to " + ep.Addr
	}
	d.logf("adb discovery: %s (%s)", summary, epDesc(ep))
}

// Run starts enabled discovery mechanisms (mDNS and/or subnet scanning) and
// blocks until ctx is cancelled.
func (d *Discoverer) Run(ctx context.Context) {
	if !d.cfg.MDNS && !d.cfg.SubnetScan {
		<-ctx.Done()
		return
	}
	d.logf("adb discovery: started (mDNS: %s, subnet scan: %s, port %d)",
		onOff(d.cfg.MDNS), onOff(d.cfg.SubnetScan), d.cfg.Port)

	foundCh := make(chan Endpoint, 64)
	emit := func(ep Endpoint) {
		select {
		case foundCh <- ep:
		case <-ctx.Done():
		}
	}

	var workersWG sync.WaitGroup
	for range defaultConnectWorkers {
		workersWG.Add(1)
		go func() {
			defer workersWG.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case ep := <-foundCh:
					d.handleEndpoint(ctx, ep)
				}
			}
		}()
	}

	var sourcesWG sync.WaitGroup
	if d.cfg.MDNS {
		sourcesWG.Add(1)
		go func() {
			defer sourcesWG.Done()
			d.mdnsRunner(ctx, d.cfg.Log, emit)
		}()
	}
	if d.cfg.SubnetScan {
		sourcesWG.Add(1)
		go func() {
			defer sourcesWG.Done()
			d.runSubnetLoop(ctx, emit)
		}()
	}

	<-ctx.Done()
	sourcesWG.Wait()
	workersWG.Wait()
}

func (d *Discoverer) runSubnetLoop(ctx context.Context, emit func(Endpoint)) {
	for ctx.Err() == nil {
		if d.subnetScanAllowed() {
			subnets, ownIPs, err := d.subnetsFunc(ctx)
			if err != nil {
				d.logf("adb scan: list subnets: %v", err)
			} else if len(subnets) == 0 {
				d.logf("adb scan: no local IPv4 subnets to scan")
			} else {
				passStart := time.Now()
				var totalProbed, totalSkipped, totalFound int
				skip := func(ip netip.Addr) bool {
					return d.shouldSkipProbe(ip, ownIPs)
				}
				onFound := func(ep Endpoint) {
					d.logf("adb scan: found open port %s on %s", ep.Addr, ep.Iface)
					emit(ep)
				}
				for _, s := range subnets {
					if ctx.Err() != nil {
						return
					}
					targetCount := len(BidirectionalIPs(s.LocalIP, s.Prefix, defaultMaxHostsPerSubnet))
					switch {
					case s.Default && s.Gateway.IsValid():
						d.logf("adb scan: %s on %s from %s (±, %d hosts, default gateway %s)",
							s.Prefix, s.Iface, s.LocalIP, targetCount, s.Gateway)
					case s.Default:
						d.logf("adb scan: %s on %s from %s (±, %d hosts, default route)",
							s.Prefix, s.Iface, s.LocalIP, targetCount)
					default:
						d.logf("adb scan: %s on %s from %s (±, %d hosts)",
							s.Prefix, s.Iface, s.LocalIP, targetCount)
					}
					st := scanSubnet(ctx, s, d.cfg.Port, defaultMaxHostsPerSubnet, defaultScanWorkers, d.dial, skip, onFound)
					totalProbed += st.Probed
					totalSkipped += st.Skipped
					totalFound += st.Found
				}
				if ctx.Err() == nil {
					d.logf("adb scan: pass done (%d probed, %d skipped, %d open across %d subnets in %s)",
						totalProbed, totalSkipped, totalFound, len(subnets), time.Since(passStart).Round(time.Millisecond))
				}
			}
		}

		t := time.NewTimer(d.cfg.ScanInterval)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}
