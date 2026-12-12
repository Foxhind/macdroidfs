package adbnet

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"sync"
	"testing"
)

func TestParseRouteDefault(t *testing.T) {
	t.Run("ipv4 gateway", func(t *testing.T) {
		out := `
   route to: default
destination: default
       mask: default
    gateway: 192.168.1.1
  interface: en0
      flags: <UP,GATEWAY,DONE,STATIC,PRCLONING,GLOBAL>
`
		gw, ifc := parseRouteDefault(out)
		if gw != netip.MustParseAddr("192.168.1.1") || ifc != "en0" {
			t.Fatalf("got (%v, %q), want (192.168.1.1, en0)", gw, ifc)
		}
	})

	t.Run("vpn link gateway", func(t *testing.T) {
		out := `
   route to: default
destination: default
    gateway: link#15
  interface: utun4
`
		gw, ifc := parseRouteDefault(out)
		if gw.IsValid() || ifc != "utun4" {
			t.Fatalf("got (%v, %q), want (invalid, utun4)", gw, ifc)
		}
	})
}

func TestParseNetstatDefaults(t *testing.T) {
	out := `
Routing tables

Internet:
Destination        Gateway            Flags               Netif Expire
default            link#15            UCSg                utun4
default            10.20.30.1         UGScIg                en0
default            192.168.50.1       UGScg                 en5
10.20.30/24        link#6             UCS                   en0
`
	routes := parseNetstatDefaults(out)
	want := []defaultRoute{
		{Gateway: netip.MustParseAddr("10.20.30.1"), Iface: "en0"},
		{Gateway: netip.MustParseAddr("192.168.50.1"), Iface: "en5"},
	}
	if !slices.Equal(routes, want) {
		t.Fatalf("got %+v, want %+v", routes, want)
	}
}

func TestOrderSubnets(t *testing.T) {
	s1 := Subnet{
		Iface:   "bridge100",
		LocalIP: netip.MustParseAddr("192.168.64.1"),
		Prefix:  netip.MustParsePrefix("192.168.64.0/24"),
	}
	s2 := Subnet{
		Iface:   "en0",
		LocalIP: netip.MustParseAddr("192.168.1.42"),
		Prefix:  netip.MustParsePrefix("192.168.1.0/24"),
	}
	s3 := Subnet{
		Iface:   "en5",
		LocalIP: netip.MustParseAddr("10.0.0.12"),
		Prefix:  netip.MustParsePrefix("10.0.0.0/24"),
	}
	sDup := Subnet{
		Iface:   "en7",
		LocalIP: netip.MustParseAddr("192.168.1.99"),
		Prefix:  netip.MustParsePrefix("192.168.1.0/24"),
	}

	t.Run("default gateway first and deduplicated", func(t *testing.T) {
		ordered := orderSubnets(
			[]Subnet{s1, sDup, s3, s2},
			netip.MustParseAddr("192.168.1.1"),
			"en0",
			nil,
		)
		if len(ordered) != 3 {
			t.Fatalf("len = %d, want 3: %+v", len(ordered), ordered)
		}
		if ordered[0].Iface != "en0" || !ordered[0].Default || ordered[0].Gateway != netip.MustParseAddr("192.168.1.1") {
			t.Fatalf("first subnet = %+v, want en0 default with gw 192.168.1.1", ordered[0])
		}
		if ordered[1].Iface != "en5" || ordered[2].Iface != "bridge100" {
			t.Fatalf("unexpected remaining order: %+v", ordered)
		}
	})

	t.Run("vpn fallback uses netstat gateway", func(t *testing.T) {
		ordered := orderSubnets(
			[]Subnet{s1, s2, s3},
			netip.Addr{},
			"utun4",
			[]defaultRoute{{Gateway: netip.MustParseAddr("10.0.0.1"), Iface: "en5"}},
		)
		if len(ordered) != 3 {
			t.Fatalf("len = %d, want 3", len(ordered))
		}
		if ordered[0].Iface != "en5" || !ordered[0].Default || ordered[0].Gateway != netip.MustParseAddr("10.0.0.1") {
			t.Fatalf("first subnet = %+v, want en5 default via fallback", ordered[0])
		}
	})

	t.Run("no default gateway prioritizes private en*", func(t *testing.T) {
		pub := Subnet{
			Iface:   "en1",
			LocalIP: netip.MustParseAddr("198.51.100.5"),
			Prefix:  netip.MustParsePrefix("198.51.100.0/24"),
		}
		ordered := orderSubnets([]Subnet{pub, s1, s3}, netip.Addr{}, "", nil)
		if ordered[0].Iface != "en5" || ordered[1].Iface != "bridge100" || ordered[2].Iface != "en1" {
			t.Fatalf("unexpected order without gateway: %+v", ordered)
		}
	})
}

func TestBidirectionalIPs(t *testing.T) {
	t.Run("middle of /24", func(t *testing.T) {
		got := BidirectionalIPs(
			netip.MustParseAddr("192.168.1.10"),
			netip.MustParsePrefix("192.168.1.0/24"),
			6,
		)
		want := []netip.Addr{
			netip.MustParseAddr("192.168.1.11"),
			netip.MustParseAddr("192.168.1.9"),
			netip.MustParseAddr("192.168.1.12"),
			netip.MustParseAddr("192.168.1.8"),
			netip.MustParseAddr("192.168.1.13"),
			netip.MustParseAddr("192.168.1.7"),
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("near lower boundary .2", func(t *testing.T) {
		got := BidirectionalIPs(
			netip.MustParseAddr("192.168.1.2"),
			netip.MustParsePrefix("192.168.1.0/24"),
			6,
		)
		want := []netip.Addr{
			netip.MustParseAddr("192.168.1.3"),
			netip.MustParseAddr("192.168.1.1"),
			netip.MustParseAddr("192.168.1.4"),
			netip.MustParseAddr("192.168.1.5"),
			netip.MustParseAddr("192.168.1.6"),
			netip.MustParseAddr("192.168.1.7"),
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("near upper boundary .253", func(t *testing.T) {
		got := BidirectionalIPs(
			netip.MustParseAddr("192.168.1.253"),
			netip.MustParsePrefix("192.168.1.0/24"),
			6,
		)
		want := []netip.Addr{
			netip.MustParseAddr("192.168.1.254"),
			netip.MustParseAddr("192.168.1.252"),
			netip.MustParseAddr("192.168.1.251"),
			netip.MustParseAddr("192.168.1.250"),
			netip.MustParseAddr("192.168.1.249"),
			netip.MustParseAddr("192.168.1.248"),
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("full /24 count", func(t *testing.T) {
		got := BidirectionalIPs(
			netip.MustParseAddr("192.168.1.42"),
			netip.MustParsePrefix("192.168.1.0/24"),
			1024,
		)
		if len(got) != 253 {
			t.Fatalf("len = %d, want 253", len(got))
		}
		for _, a := range got {
			if a == netip.MustParseAddr("192.168.1.0") ||
				a == netip.MustParseAddr("192.168.1.255") ||
				a == netip.MustParseAddr("192.168.1.42") {
				t.Fatalf("unexpected address %v in output", a)
			}
		}
	})

	t.Run("/30 /31 /32 and /16 cap", func(t *testing.T) {
		got30 := BidirectionalIPs(netip.MustParseAddr("10.0.0.1"), netip.MustParsePrefix("10.0.0.0/30"), 10)
		if !slices.Equal(got30, []netip.Addr{netip.MustParseAddr("10.0.0.2")}) {
			t.Fatalf("/30 got %v", got30)
		}
		got31 := BidirectionalIPs(netip.MustParseAddr("10.0.0.0"), netip.MustParsePrefix("10.0.0.0/31"), 10)
		if !slices.Equal(got31, []netip.Addr{netip.MustParseAddr("10.0.0.1")}) {
			t.Fatalf("/31 got %v", got31)
		}
		got32 := BidirectionalIPs(netip.MustParseAddr("10.0.0.1"), netip.MustParsePrefix("10.0.0.1/32"), 10)
		if len(got32) != 0 {
			t.Fatalf("/32 got %v, want empty", got32)
		}
		got16 := BidirectionalIPs(netip.MustParseAddr("172.16.50.100"), netip.MustParsePrefix("172.16.0.0/16"), 1024)
		if len(got16) != 1024 {
			t.Fatalf("/16 len = %d, want 1024", len(got16))
		}
	})
}

func TestScanSubnet(t *testing.T) {
	sub := Subnet{
		Iface:   "en0",
		LocalIP: netip.MustParseAddr("192.168.1.4"),
		Prefix:  netip.MustParsePrefix("192.168.1.0/29"), // hosts .1 .. .6
	}

	var mu sync.Mutex
	var probed []string
	var found []Endpoint

	dial := func(ctx context.Context, addr string) (net.Conn, error) {
		mu.Lock()
		probed = append(probed, addr)
		mu.Unlock()
		if addr == "192.168.1.5:5555" {
			c1, c2 := net.Pipe()
			c2.Close()
			return c1, nil
		}
		return nil, errors.New("refused")
	}

	skip := func(ip netip.Addr) bool {
		return ip == netip.MustParseAddr("192.168.1.3")
	}

	stats := scanSubnet(context.Background(), sub, 5555, 16, 1, dial, skip, func(ep Endpoint) {
		mu.Lock()
		found = append(found, ep)
		mu.Unlock()
	})
	if stats != (scanStats{Probed: 4, Skipped: 1, Found: 1}) {
		t.Fatalf("stats = %+v, want {Probed:4 Skipped:1 Found:1}", stats)
	}

	wantProbed := []string{
		"192.168.1.5:5555",
		"192.168.1.6:5555",
		"192.168.1.2:5555",
		"192.168.1.1:5555",
	}
	if !slices.Equal(probed, wantProbed) {
		t.Fatalf("probed = %v, want %v", probed, wantProbed)
	}
	wantFound := []Endpoint{{Addr: "192.168.1.5:5555", Source: "subnet", Iface: "en0"}}
	if !slices.Equal(found, wantFound) {
		t.Fatalf("found = %+v, want %+v", found, wantFound)
	}
}
