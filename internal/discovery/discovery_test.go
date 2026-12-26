// SPDX-License-Identifier: Apache-2.0
package discovery_test

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/discovery"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

func TestTXTRecordsRoundTrip(t *testing.T) {
	ad := discovery.Advertisement{
		InstanceName:   "rayflock-studio",
		ManagerID:      "mgr-01",
		Version:        "0.1.0",
		TLSFingerprint: "sha256:abcdef0123456789",
		Port:           8443,
		ExtraTXT:       map[string]string{"cluster": "studio-a"},
	}
	raw := discovery.BuildTXTRecords(ad)
	parsed := discovery.ParseTXTRecords(raw)

	if parsed[discovery.TXTKeyManagerID] != "mgr-01" ||
		parsed[discovery.TXTKeyVersion] != "0.1.0" ||
		parsed[discovery.TXTKeyTLSFingerprint] != "sha256:abcdef0123456789" ||
		parsed[discovery.TXTKeyPort] != "8443" ||
		parsed["cluster"] != "studio-a" {
		t.Fatalf("TXT roundtrip mismatch: %+v", parsed)
	}
}

func TestTailscaleDetectionAndAddrParsing(t *testing.T) {
	tsTrue := []string{
		"100.64.0.1",
		"100.100.42.7",
		"100.127.255.254",
		"fd7a:115c:a1e0::42",
		"mac-studio.tail1234.ts.net",
		"render-mgr.ts.net.",
	}
	for _, h := range tsTrue {
		if !discovery.IsTailscaleHost(h) {
			t.Fatalf("expected IsTailscaleHost(%q) = true", h)
		}
	}
	tsFalse := []string{
		"100.63.255.255",
		"100.128.0.1",
		"192.168.1.50",
		"10.0.0.5",
		"studio.local",
		"example.com",
		"",
	}
	for _, h := range tsFalse {
		if discovery.IsTailscaleHost(h) {
			t.Fatalf("expected IsTailscaleHost(%q) = false", h)
		}
	}
	if !discovery.IsTailscaleIP(net.ParseIP("100.88.1.2")) || discovery.IsTailscaleIP(net.ParseIP("192.168.0.1")) {
		t.Fatalf("IsTailscaleIP check failed")
	}

	// ParseManagerAddr formats.
	parseCases := []struct {
		raw      string
		wantHost string
		wantPort int
	}{
		{"192.168.1.10:9443", "192.168.1.10", 9443},
		{"100.88.1.5", "100.88.1.5", protocol.DefaultManagerPort},
		{"https://studio.tail123.ts.net:8443/api", "studio.tail123.ts.net", 8443},
		{"https://studio.tail123.ts.net", "studio.tail123.ts.net", protocol.DefaultManagerPort},
		{"[fd7a:115c:a1e0::1]:9000", "fd7a:115c:a1e0::1", 9000},
		{"fd7a:115c:a1e0::1", "fd7a:115c:a1e0::1", protocol.DefaultManagerPort},
	}
	for _, tc := range parseCases {
		h, p, err := discovery.ParseManagerAddr(tc.raw, protocol.DefaultManagerPort)
		if err != nil || h != tc.wantHost || p != tc.wantPort {
			t.Fatalf("ParseManagerAddr(%q) = (%q, %d, %v), want (%q, %d, nil)", tc.raw, h, p, err, tc.wantHost, tc.wantPort)
		}
	}
	if _, _, err := discovery.ParseManagerAddr("bad:99999", 8443); err == nil {
		t.Fatalf("expected error for out-of-range port")
	}
}

func TestPeerResolverPriorityAndFallback(t *testing.T) {
	ctx := context.Background()

	// 1) Explicit --manager beats Tailscale beats mDNS LAN, and merges discovered metadata.
	resolver := &discovery.PeerResolver{
		ExplicitManagers: []string{"192.168.1.50:8443"},
		TailscalePeers:   []string{"100.77.12.3:8443", "studio.tail99.ts.net"},
		Discoverer: &discovery.StaticDiscoverer{
			Peers: []discovery.PeerInfo{
				{ManagerID: "mgr-lan", Host: "192.168.1.50", Port: 8443, Address: "192.168.1.50:8443", TLSFingerprint: "fp-explicit-meta", Source: discovery.SourceMDNS},
				{ManagerID: "mgr-mdns-lan", Host: "192.168.1.99", Port: 8443, Address: "192.168.1.99:8443", Source: discovery.SourceMDNS},
				{ManagerID: "mgr-mdns-ts", Host: "100.90.1.2", Port: 8443, Address: "100.90.1.2:8443", Source: discovery.SourceMDNS},
			},
		},
	}

	peers, err := resolver.Resolve(ctx)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if len(peers) != 5 {
		t.Fatalf("expected 5 deduplicated peers, got %d: %+v", len(peers), peers)
	}
	// #0 must be Explicit (with enriched metadata from mDNS!).
	if peers[0].Source != discovery.SourceExplicit || peers[0].Address != "192.168.1.50:8443" || peers[0].TLSFingerprint != "fp-explicit-meta" {
		t.Fatalf("peer[0] mismatch: %+v", peers[0])
	}
	// #1..#3 must be Tailscale (including the mDNS-discovered 100.90.1.2 promoted to SourceTailscale!).
	for i := 1; i <= 3; i++ {
		if peers[i].Source != discovery.SourceTailscale {
			t.Fatalf("expected peer[%d] SourceTailscale, got %+v", i, peers[i])
		}
	}
	// #4 must be mDNS LAN.
	if peers[4].Source != discovery.SourceMDNS || peers[4].Address != "192.168.1.99:8443" {
		t.Fatalf("peer[4] mismatch: %+v", peers[4])
	}

	// ResolvePrimary with ExplicitManagers returns immediately even if Discoverer fails.
	fastResolver := &discovery.PeerResolver{
		ExplicitManagers: []string{"10.0.0.42:8443"},
		Discoverer:       &discovery.StaticDiscoverer{Err: errors.New("mdns multicast disabled")},
	}
	primary, err := fastResolver.ResolvePrimary(ctx)
	if err != nil || primary.Address != "10.0.0.42:8443" || primary.Source != discovery.SourceExplicit {
		t.Fatalf("ResolvePrimary explicit failed: %+v err=%v", primary, err)
	}

	// 2) Without ExplicitManagers, Tailscale wins over mDNS LAN.
	tsOverMDNS := &discovery.PeerResolver{
		Discoverer: &discovery.StaticDiscoverer{
			Peers: []discovery.PeerInfo{
				{ManagerID: "lan-only", Host: "192.168.1.20", Port: 8443, Address: "192.168.1.20:8443", Source: discovery.SourceMDNS},
				{ManagerID: "ts-node", Host: "workstation.tail.ts.net", Port: 8443, Address: "workstation.tail.ts.net:8443", Source: discovery.SourceMDNS},
			},
		},
	}
	primary, err = tsOverMDNS.ResolvePrimary(ctx)
	if err != nil || primary.Source != discovery.SourceTailscale || primary.Host != "workstation.tail.ts.net" {
		t.Fatalf("expected Tailscale priority over mDNS LAN, got %+v err=%v", primary, err)
	}

	// 3) Graceful fallback when mDNS fails but TailscalePeers are configured.
	fallbackResolver := &discovery.PeerResolver{
		TailscalePeers: []string{"100.64.10.20:8443"},
		Discoverer:     &discovery.StaticDiscoverer{Err: errors.New("sandbox blocks multicast")},
	}
	primary, err = fallbackResolver.ResolvePrimary(ctx)
	if err != nil || primary.Address != "100.64.10.20:8443" {
		t.Fatalf("expected graceful fallback to Tailscale peer, got %+v err=%v", primary, err)
	}

	// 4) NoopAdvertiser lifecycle.
	var adv discovery.Advertiser = &discovery.NoopAdvertiser{}
	if err := adv.Start(ctx, discovery.Advertisement{ManagerID: "mgr-test", Version: "0.1.0", Port: 8443}); err != nil {
		t.Fatalf("NoopAdvertiser.Start: %v", err)
	}
	if err := adv.Stop(); err != nil {
		t.Fatalf("NoopAdvertiser.Stop: %v", err)
	}
}

func TestMDNSWireRoundTripAndTailscalePreference(t *testing.T) {
	ad := discovery.Advertisement{
		InstanceName:   "rayflock-blackwell",
		ManagerID:      "mgr-42",
		Version:        "0.1.0",
		TLSFingerprint: "sha256:deadbeef",
		Port:           8443,
	}

	// Build wire DNS-SD response carrying both LAN IPv4 and Tailscale CGNAT IPv4.
	pkt := discovery.BuildServiceResponse(
		ad,
		"studio-host.local",
		[]net.IP{net.ParseIP("192.168.1.44"), net.ParseIP("100.88.77.66")},
		nil,
		120,
	)
	peers := discovery.ParseServiceResponse(pkt, "_rayflock._tcp.local.", time.Now().UTC())
	if len(peers) != 1 {
		t.Fatalf("expected 1 parsed peer, got %d: %+v", len(peers), peers)
	}
	p := peers[0]
	if p.ManagerID != "mgr-42" || p.Version != "0.1.0" || p.TLSFingerprint != "sha256:deadbeef" || p.Port != 8443 {
		t.Fatalf("parsed peer metadata mismatch: %+v", p)
	}
	// Must prefer Tailscale 100.88.77.66 over LAN 192.168.1.44 and tag SourceTailscale!
	if p.Host != "100.88.77.66" || p.Address != "100.88.77.66:8443" || p.Source != discovery.SourceTailscale {
		t.Fatalf("expected Tailscale IP selection, got %+v", p)
	}

	// LAN-only response stays SourceMDNS.
	lanPkt := discovery.BuildServiceResponse(ad, "studio-lan.local", []net.IP{net.ParseIP("192.168.1.44")}, nil, 120)
	lanPeers := discovery.ParseServiceResponse(lanPkt, "_rayflock._tcp.local.", time.Now().UTC())
	if len(lanPeers) != 1 || lanPeers[0].Host != "192.168.1.44" || lanPeers[0].Source != discovery.SourceMDNS {
		t.Fatalf("expected LAN mDNS peer, got %+v", lanPeers)
	}

	// Malformed/truncated packets must never panic.
	for _, bad := range [][]byte{{}, {0, 1, 2}, make([]byte, 12), {0, 0, 0x84, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0xC0, 0x0C}} {
		_ = discovery.ParseServiceResponse(bad, "_rayflock._tcp.local.", time.Now().UTC())
	}

	// PTR query packet should be non-empty.
	if q := discovery.BuildPTRQuery("_rayflock._tcp.local."); len(q) < 20 {
		t.Fatalf("BuildPTRQuery too short: %d", len(q))
	}
}

func TestMDNSGracefulFallbackInSandbox(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	adv := discovery.NewMDNSAdvertiser(true)
	if err := adv.Start(ctx, discovery.Advertisement{
		ManagerID:      "mgr-sandbox",
		Version:        "0.1.0",
		TLSFingerprint: "fp-test",
		Port:           8443,
	}); err != nil {
		t.Fatalf("MDNSAdvertiser with AllowFallback=true should not fail: %v", err)
	}
	if err := adv.Stop(); err != nil {
		t.Fatalf("MDNSAdvertiser.Stop: %v", err)
	}

	disc := discovery.NewMDNSDiscoverer(true)
	if _, err := disc.Discover(ctx, 100*time.Millisecond); err != nil {
		t.Fatalf("MDNSDiscoverer with AllowFallback=true should not fail: %v", err)
	}
}
