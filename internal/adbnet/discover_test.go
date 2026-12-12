package adbnet

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Foxhind/macdroidfs/internal/adb"
)

type mockConnector struct {
	mu           sync.Mutex
	connects     []string
	disconnects  []string
	connectErrFn func(addr string) error
}

func (m *mockConnector) Connect(ctx context.Context, addr string) (string, error) {
	m.mu.Lock()
	m.connects = append(m.connects, addr)
	fn := m.connectErrFn
	m.mu.Unlock()
	if fn != nil {
		if err := fn(addr); err != nil {
			return "", err
		}
	}
	return "connected to " + addr, nil
}

func (m *mockConnector) Disconnect(ctx context.Context, addr string) error {
	m.mu.Lock()
	m.disconnects = append(m.disconnects, addr)
	m.mu.Unlock()
	return nil
}

func (m *mockConnector) snapshot() (connects, disconnects []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.connects), slices.Clone(m.disconnects)
}

func TestDiscovererConnectAndDeduplicate(t *testing.T) {
	mock := &mockConnector{}
	d := New(mock, Config{MDNS: true, SubnetScan: true, Log: log.New(io.Discard, "", 0)})

	// 1. New mDNS endpoint connects.
	d.handleEndpoint(context.Background(), Endpoint{
		Addr:     "192.168.1.50:41235",
		Instance: "adb-ABC123",
		Service:  "_adb-tls-connect._tcp",
		Source:   "mdns",
	})

	// 2. Same address already active ("device") -> skipped.
	d.UpdateDevices([]adb.Device{{Serial: "192.168.1.50:41235", State: "device"}})
	d.handleEndpoint(context.Background(), Endpoint{
		Addr:   "192.168.1.50:41235",
		Source: "subnet",
	})

	// 3. Unauthorized device -> also skipped (do not spam connect).
	d.UpdateDevices([]adb.Device{{Serial: "192.168.1.60:5555", State: "unauthorized"}})
	d.handleEndpoint(context.Background(), Endpoint{
		Addr:   "192.168.1.60:5555",
		Source: "subnet",
	})

	// 4. ADB already shows mDNS transport serial (with or without trailing dot) -> skipped.
	d.UpdateDevices([]adb.Device{
		{Serial: "adb-XYZ789._adb-tls-connect._tcp.", State: "device"},
	})
	d.handleEndpoint(context.Background(), Endpoint{
		Addr:     "192.168.1.70:39000",
		Instance: "adb-XYZ789",
		Service:  "_adb-tls-connect._tcp",
		Source:   "mdns",
	})

	// 5. New subnet endpoint connects.
	d.handleEndpoint(context.Background(), Endpoint{
		Addr:   "192.168.1.80:5555",
		Source: "subnet",
		Iface:  "en0",
	})

	connects, _ := mock.snapshot()
	want := []string{"192.168.1.50:41235", "192.168.1.80:5555"}
	if !slices.Equal(connects, want) {
		t.Fatalf("connects = %v, want %v", connects, want)
	}
}

func TestDiscovererShouldSkipProbe(t *testing.T) {
	mock := &mockConnector{}
	d := New(mock, Config{MDNS: true, SubnetScan: true})
	ownIPs := map[netip.Addr]bool{netip.MustParseAddr("192.168.1.10"): true}
	d.UpdateDevices([]adb.Device{{Serial: "192.168.1.50:5555", State: "device"}})

	if !d.shouldSkipProbe(netip.MustParseAddr("192.168.1.10"), ownIPs) {
		t.Fatal("expected own IP to be skipped")
	}
	if !d.shouldSkipProbe(netip.MustParseAddr("192.168.1.50"), ownIPs) {
		t.Fatal("expected already-connected IP to be skipped")
	}
	if d.shouldSkipProbe(netip.MustParseAddr("192.168.1.51"), ownIPs) {
		t.Fatal("expected unconnected peer IP not to be skipped")
	}
}

func TestDiscovererFailureBackoffAndPortChangeReset(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	mock := &mockConnector{
		connectErrFn: func(addr string) error {
			return errors.New("connection refused")
		},
	}
	d := New(mock, Config{MDNS: true, SubnetScan: true})
	d.nowFunc = func() time.Time { return now }

	ep := Endpoint{
		Addr:     "192.168.1.50:40001",
		Instance: "adb-ABC",
		Service:  "_adb-tls-connect._tcp",
		Source:   "mdns",
	}
	d.handleEndpoint(context.Background(), ep)
	// Immediate retry within 30s backoff is suppressed.
	now = now.Add(10 * time.Second)
	d.handleEndpoint(context.Background(), ep)

	connects, _ := mock.snapshot()
	if len(connects) != 1 {
		t.Fatalf("expected 1 connect during backoff, got %v", connects)
	}

	// After 30s passes, retry is allowed.
	now = now.Add(25 * time.Second)
	d.handleEndpoint(context.Background(), ep)
	connects, _ = mock.snapshot()
	if len(connects) != 2 {
		t.Fatalf("expected retry after backoff, got %v", connects)
	}

	// New port for the same mDNS instance resets failure cooldown immediately.
	epNewPort := ep
	epNewPort.Addr = "192.168.1.50:40002"
	d.handleEndpoint(context.Background(), epNewPort)
	connects, _ = mock.snapshot()
	if len(connects) != 3 || connects[2] != "192.168.1.50:40002" {
		t.Fatalf("expected immediate connect on new port, got %v", connects)
	}
}

func TestDiscovererOfflineReconnect(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	mock := &mockConnector{}
	d := New(mock, Config{MDNS: true, SubnetScan: true})
	d.nowFunc = func() time.Time { return now }

	d.UpdateDevices([]adb.Device{{Serial: "192.168.1.50:5555", State: "offline"}})
	ep := Endpoint{Addr: "192.168.1.50:5555", Source: "subnet"}

	// Freshly offline (<10s) -> skipped.
	now = now.Add(5 * time.Second)
	d.handleEndpoint(context.Background(), ep)
	connects, disconnects := mock.snapshot()
	if len(connects) != 0 || len(disconnects) != 0 {
		t.Fatalf("expected skip when offline <10s, got c=%v d=%v", connects, disconnects)
	}

	// Stuck offline (>=10s) -> Disconnect then Connect.
	now = now.Add(6 * time.Second)
	d.handleEndpoint(context.Background(), ep)
	connects, disconnects = mock.snapshot()
	if !slices.Equal(disconnects, []string{"192.168.1.50:5555"}) ||
		!slices.Equal(connects, []string{"192.168.1.50:5555"}) {
		t.Fatalf("expected disconnect+connect after >=10s offline, got c=%v d=%v", connects, disconnects)
	}
}

func TestDiscovererSerialFilter(t *testing.T) {
	t.Run("usb serial skips subnet and filters mdns", func(t *testing.T) {
		mock := &mockConnector{}
		d := New(mock, Config{MDNS: true, SubnetScan: true, Serial: "ABC123"})
		if d.subnetScanAllowed() {
			t.Fatal("expected subnet scan to be skipped for non-host:port -s serial")
		}
		d.handleEndpoint(context.Background(), Endpoint{
			Addr: "192.168.1.50:41234", Instance: "adb-OTHER", Service: "_adb-tls-connect._tcp", Source: "mdns",
		})
		d.handleEndpoint(context.Background(), Endpoint{
			Addr: "192.168.1.51:41235", Instance: "adb-ABC123-xyz", Service: "_adb-tls-connect._tcp", Source: "mdns",
		})
		connects, _ := mock.snapshot()
		if !slices.Equal(connects, []string{"192.168.1.51:41235"}) {
			t.Fatalf("connects = %v, want [192.168.1.51:41235]", connects)
		}
	})

	t.Run("ip:port serial matches exact endpoint", func(t *testing.T) {
		mock := &mockConnector{}
		d := New(mock, Config{MDNS: true, SubnetScan: true, Serial: "192.168.1.50:5555"})
		if !d.subnetScanAllowed() {
			t.Fatal("expected subnet scan to be allowed for ip:port -s serial")
		}
		d.handleEndpoint(context.Background(), Endpoint{Addr: "192.168.1.51:5555", Source: "subnet"})
		d.handleEndpoint(context.Background(), Endpoint{Addr: "192.168.1.50:5555", Source: "subnet"})
		connects, _ := mock.snapshot()
		if !slices.Equal(connects, []string{"192.168.1.50:5555"}) {
			t.Fatalf("connects = %v, want [192.168.1.50:5555]", connects)
		}
	})
}

func TestDiscovererRun(t *testing.T) {
	mock := &mockConnector{}
	var logBuf bytes.Buffer
	var logMu sync.Mutex
	d := New(mock, Config{
		MDNS:         true,
		SubnetScan:   true,
		ScanInterval: time.Hour,
		Log: log.New(syncWriter{mu: &logMu, buf: &logBuf}, "", 0),
	})
	d.mdnsRunner = func(ctx context.Context, _ *log.Logger, onFound func(Endpoint)) {
		onFound(Endpoint{
			Addr:     "192.168.1.44:41234",
			Instance: "adb-RUN1",
			Service:  "_adb-tls-connect._tcp",
			Source:   "mdns",
		})
		<-ctx.Done()
	}
	d.subnetsFunc = func(ctx context.Context) ([]Subnet, map[netip.Addr]bool, error) {
		return []Subnet{{
			Iface:   "en0",
			LocalIP: netip.MustParseAddr("192.168.1.10"),
			Prefix:  netip.MustParsePrefix("192.168.1.8/30"), // hosts .9, .10
			Default: true,
		}}, map[netip.Addr]bool{netip.MustParseAddr("192.168.1.10"): true}, nil
	}
	d.dial = func(ctx context.Context, addr string) (net.Conn, error) {
		if addr == "192.168.1.9:5555" {
			return nil, errors.New("refused")
		}
		return nil, errors.New("unexpected")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	d.Run(ctx)

	connects, _ := mock.snapshot()
	if !slices.Equal(connects, []string{"192.168.1.44:41234"}) {
		t.Fatalf("connects = %v, want [192.168.1.44:41234]", connects)
	}

	logMu.Lock()
	logs := logBuf.String()
	logMu.Unlock()
	for _, want := range []string{
		"adb discovery: started",
		"adb scan: 192.168.1.8/30 on en0 from 192.168.1.10",
		"adb scan: pass done (1 probed, 0 skipped, 0 open across 1 subnets",
		"adb discovery: connecting to 192.168.1.44:41234",
		"adb discovery: connected to 192.168.1.44:41234",
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("missing log substring %q in:\n%s", want, logs)
		}
	}
}

type syncWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}
