package adbnet

import (
	"encoding/binary"
	"net/netip"
	"slices"
	"testing"
	"time"
)

func buildTestResponse(answers, additionals []dnsRR) []byte {
	buf := make([]byte, 12)
	binary.BigEndian.PutUint16(buf[2:4], 0x8400) // authoritative response
	binary.BigEndian.PutUint16(buf[6:8], uint16(len(answers)))
	binary.BigEndian.PutUint16(buf[10:12], uint16(len(additionals)))

	appendRR := func(rr dnsRR) {
		buf = appendDNSName(buf, rr.Name)
		buf = binary.BigEndian.AppendUint16(buf, rr.Type)
		cls := rr.Class
		if cls == 0 {
			cls = dnsClassIN
		}
		buf = binary.BigEndian.AppendUint16(buf, cls)
		buf = binary.BigEndian.AppendUint32(buf, rr.TTL)

		var rdata []byte
		switch rr.Type {
		case dnsTypePTR:
			rdata = appendDNSName(nil, rr.PtrName)
		case dnsTypeSRV:
			rdata = binary.BigEndian.AppendUint16(rdata, 0) // priority
			rdata = binary.BigEndian.AppendUint16(rdata, 0) // weight
			rdata = binary.BigEndian.AppendUint16(rdata, rr.SRVPort)
			rdata = appendDNSName(rdata, rr.SRVTarget)
		case dnsTypeA:
			a4 := rr.Addr.As4()
			rdata = a4[:]
		case dnsTypeAAAA:
			a16 := rr.Addr.As16()
			rdata = a16[:]
		}
		buf = binary.BigEndian.AppendUint16(buf, uint16(len(rdata)))
		buf = append(buf, rdata...)
	}

	for _, rr := range answers {
		appendRR(rr)
	}
	for _, rr := range additionals {
		appendRR(rr)
	}
	return buf
}

func TestDNSQueryRoundTrip(t *testing.T) {
	raw := buildDNSQuery(
		dnsQuestion{Name: "_adb-tls-connect._tcp.local.", Type: dnsTypePTR, Class: dnsClassIN},
		dnsQuestion{Name: "_adb._tcp.local.", Type: dnsTypePTR, Class: dnsClassIN},
	)
	pkt, err := parseDNSPacket(raw)
	if err != nil {
		t.Fatalf("parseDNSPacket() error: %v", err)
	}
	if len(pkt.Questions) != 2 {
		t.Fatalf("questions = %d, want 2", len(pkt.Questions))
	}
	if pkt.Questions[0].Name != "_adb-tls-connect._tcp.local." || pkt.Questions[0].Type != dnsTypePTR {
		t.Fatalf("q[0] = %+v", pkt.Questions[0])
	}
	if pkt.Questions[1].Name != "_adb._tcp.local." || pkt.Questions[1].Type != dnsTypePTR {
		t.Fatalf("q[1] = %+v", pkt.Questions[1])
	}
}

func TestDecodeDNSName(t *testing.T) {
	t.Run("compression pointer", func(t *testing.T) {
		pkt := []byte{
			// 0: "_tcp.local."
			4, '_', 't', 'c', 'p',
			5, 'l', 'o', 'c', 'a', 'l',
			0,
			// 12: "_adb" + pointer to offset 0
			4, '_', 'a', 'd', 'b',
			0xC0, 0x00,
		}
		name, nextOff, err := decodeDNSName(pkt, 12)
		if err != nil {
			t.Fatalf("decodeDNSName() error: %v", err)
		}
		if name != "_adb._tcp.local." {
			t.Fatalf("name = %q, want _adb._tcp.local.", name)
		}
		if nextOff != len(pkt) {
			t.Fatalf("nextOff = %d, want %d", nextOff, len(pkt))
		}
	})

	t.Run("cyclic pointer loop", func(t *testing.T) {
		pkt := []byte{0xC0, 0x00}
		if _, _, err := decodeDNSName(pkt, 0); err == nil {
			t.Fatal("expected error for cyclic pointer")
		}
	})

	t.Run("truncated label", func(t *testing.T) {
		pkt := []byte{10, 'a', 'b', 'c'}
		if _, _, err := decodeDNSName(pkt, 0); err == nil {
			t.Fatal("expected error for truncated label")
		}
	})
}

func TestMDNSCacheIngest(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)

	t.Run("single packet PTR SRV A for both watched services", func(t *testing.T) {
		cache := newMDNSCache()
		raw := buildTestResponse(
			[]dnsRR{
				{Name: "_adb-tls-connect._tcp.local.", Type: dnsTypePTR, TTL: 120, PtrName: "adb-ABC123._adb-tls-connect._tcp.local."},
				{Name: "_adb._tcp.local.", Type: dnsTypePTR, TTL: 120, PtrName: "pixel._adb._tcp.local."},
				{Name: "_adb-tls-pairing._tcp.local.", Type: dnsTypePTR, TTL: 120, PtrName: "pair._adb-tls-pairing._tcp.local."},
			},
			[]dnsRR{
				{Name: "adb-ABC123._adb-tls-connect._tcp.local.", Type: dnsTypeSRV, Class: dnsClassIN | 0x8000, TTL: 120, SRVPort: 41235, SRVTarget: "Android.local."},
				{Name: "Android.local.", Type: dnsTypeA, Class: dnsClassIN | 0x8000, TTL: 120, Addr: netip.MustParseAddr("192.168.1.55")},
				{Name: "pixel._adb._tcp.local.", Type: dnsTypeSRV, TTL: 120, SRVPort: 5555, SRVTarget: "pixel.local."},
				{Name: "pixel.local.", Type: dnsTypeA, TTL: 120, Addr: netip.MustParseAddr("192.168.1.77")},
				{Name: "pair._adb-tls-pairing._tcp.local.", Type: dnsTypeSRV, TTL: 120, SRVPort: 37000, SRVTarget: "Android.local."},
			},
		)
		pkt, err := parseDNSPacket(raw)
		if err != nil {
			t.Fatalf("parseDNSPacket() error: %v", err)
		}
		eps, followUps := cache.ingest(pkt, now)
		if len(followUps) != 0 {
			t.Fatalf("unexpected followUps: %+v", followUps)
		}
		want := []Endpoint{
			{Addr: "192.168.1.55:41235", Instance: "adb-ABC123", Service: "_adb-tls-connect._tcp", Source: "mdns"},
			{Addr: "192.168.1.77:5555", Instance: "pixel", Service: "_adb._tcp", Source: "mdns"},
		}
		if !slices.Equal(eps, want) {
			t.Fatalf("endpoints = %+v, want %+v", eps, want)
		}
	})

	t.Run("multi-step resolution and goodbye", func(t *testing.T) {
		cache := newMDNSCache()

		// 1. PTR only -> follow-up SRV
		p1, _ := parseDNSPacket(buildTestResponse([]dnsRR{
			{Name: "_adb-tls-connect._tcp.local.", Type: dnsTypePTR, TTL: 120, PtrName: "phone._adb-tls-connect._tcp.local."},
		}, nil))
		eps, f1 := cache.ingest(p1, now)
		if len(eps) != 0 || len(f1) != 1 || f1[0].Type != dnsTypeSRV {
			t.Fatalf("step 1 got eps=%+v f1=%+v", eps, f1)
		}

		// 2. SRV only -> follow-up A
		p2, _ := parseDNSPacket(buildTestResponse([]dnsRR{
			{Name: "phone._adb-tls-connect._tcp.local.", Type: dnsTypeSRV, TTL: 120, SRVPort: 38888, SRVTarget: "phone.local."},
		}, nil))
		eps, f2 := cache.ingest(p2, now.Add(time.Second))
		if len(eps) != 0 || len(f2) != 1 || f2[0].Type != dnsTypeA || f2[0].Name != "phone.local." {
			t.Fatalf("step 2 got eps=%+v f2=%+v", eps, f2)
		}

		// 3. A arrives -> resolved!
		p3, _ := parseDNSPacket(buildTestResponse([]dnsRR{
			{Name: "phone.local.", Type: dnsTypeA, TTL: 120, Addr: netip.MustParseAddr("10.0.0.42")},
		}, nil))
		eps, f3 := cache.ingest(p3, now.Add(2*time.Second))
		if len(f3) != 0 || len(eps) != 1 || eps[0].Addr != "10.0.0.42:38888" {
			t.Fatalf("step 3 got eps=%+v f3=%+v", eps, f3)
		}

		// 4. Goodbye PTR (TTL=0) removes service
		p4, _ := parseDNSPacket(buildTestResponse([]dnsRR{
			{Name: "_adb-tls-connect._tcp.local.", Type: dnsTypePTR, TTL: 0, PtrName: "phone._adb-tls-connect._tcp.local."},
		}, nil))
		eps, _ = cache.ingest(p4, now.Add(3*time.Second))
		if len(eps) != 0 {
			t.Fatalf("step 4 expected 0 endpoints after goodbye, got %+v", eps)
		}
	})

	t.Run("prefers IPv4 over IPv6 and skips link-local IPv6", func(t *testing.T) {
		cache := newMDNSCache()
		p1, _ := parseDNSPacket(buildTestResponse(
			[]dnsRR{{Name: "_adb._tcp.local.", Type: dnsTypePTR, TTL: 120, PtrName: "dev._adb._tcp.local."}},
			[]dnsRR{
				{Name: "dev._adb._tcp.local.", Type: dnsTypeSRV, TTL: 120, SRVPort: 5555, SRVTarget: "dev.local."},
				{Name: "dev.local.", Type: dnsTypeAAAA, TTL: 120, Addr: netip.MustParseAddr("fe80::1")},
				{Name: "dev.local.", Type: dnsTypeAAAA, TTL: 120, Addr: netip.MustParseAddr("fd00::12")},
			},
		))
		eps, _ := cache.ingest(p1, now)
		if len(eps) != 1 || eps[0].Addr != "[fd00::12]:5555" {
			t.Fatalf("got %+v, want [fd00::12]:5555", eps)
		}

		// Now IPv4 arrives -> preferred over IPv6
		p2, _ := parseDNSPacket(buildTestResponse([]dnsRR{
			{Name: "dev.local.", Type: dnsTypeA, TTL: 120, Addr: netip.MustParseAddr("192.168.1.90")},
		}, nil))
		eps, _ = cache.ingest(p2, now.Add(time.Second))
		if len(eps) != 1 || eps[0].Addr != "192.168.1.90:5555" {
			t.Fatalf("got %+v, want 192.168.1.90:5555", eps)
		}
	})
}
