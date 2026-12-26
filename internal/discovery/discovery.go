// SPDX-License-Identifier: Apache-2.0
package discovery

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

// PeerSource identifies how a Manager endpoint was discovered or configured.
type PeerSource string

const (
	SourceExplicit  PeerSource = "explicit"
	SourceTailscale PeerSource = "tailscale"
	SourceMDNS      PeerSource = "mdns"
	SourceLAN       PeerSource = "lan"
)

// TXT record keys published via mDNS (_rayflock._tcp.local.).
const (
	TXTKeyVersion        = "version"
	TXTKeyManagerID      = "manager_id"
	TXTKeyTLSFingerprint = "tls_fp"
	TXTKeyPort           = "port"
)

// PeerInfo describes a resolved or discovered RayFlock Manager endpoint.
type PeerInfo struct {
	ManagerID      string            `json:"manager_id,omitempty"`
	Instance       string            `json:"instance,omitempty"`
	Host           string            `json:"host"`
	Port           int               `json:"port"`
	Address        string            `json:"address"`
	Addresses      []string          `json:"addresses,omitempty"`
	Version        string            `json:"version,omitempty"`
	TLSFingerprint string            `json:"tls_fp,omitempty"`
	Source         PeerSource        `json:"source"`
	TXT            map[string]string `json:"txt,omitempty"`
	LastSeen       time.Time         `json:"last_seen"`
}

// Advertisement configures an mDNS _rayflock._tcp.local. service announcement.
type Advertisement struct {
	InstanceName   string
	ManagerID      string
	Version        string
	TLSFingerprint string
	Port           int
	Interfaces     []net.Interface
	ExtraTXT       map[string]string
}

// Advertiser publishes a Manager instance on the local network.
type Advertiser interface {
	Start(ctx context.Context, ad Advertisement) error
	Stop() error
}

// Discoverer locates Manager instances on the local network.
type Discoverer interface {
	Discover(ctx context.Context, timeout time.Duration) ([]PeerInfo, error)
}

// BuildTXTRecords encodes Advertisement metadata into DNS-SD TXT key=value records.
func BuildTXTRecords(ad Advertisement) []string {
	port := ad.Port
	if port <= 0 {
		port = protocol.DefaultManagerPort
	}
	kv := map[string]string{
		TXTKeyVersion:        ad.Version,
		TXTKeyManagerID:      ad.ManagerID,
		TXTKeyTLSFingerprint: ad.TLSFingerprint,
		TXTKeyPort:           strconv.Itoa(port),
	}
	for k, v := range ad.ExtraTXT {
		if k != "" {
			kv[k] = v
		}
	}
	keys := make([]string, 0, len(kv))
	for k := range kv {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	records := make([]string, 0, len(keys))
	for _, k := range keys {
		records = append(records, k+"="+kv[k])
	}
	return records
}

// ParseTXTRecords parses DNS-SD TXT key=value records into a map.
func ParseTXTRecords(txt []string) map[string]string {
	out := make(map[string]string, len(txt))
	for _, entry := range txt {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		if k != "" {
			out[k] = strings.TrimSpace(v)
		}
	}
	return out
}

// MDNSAdvertiser publishes RFC 6762/6763 DNS-SD announcements for _rayflock._tcp.local.
// using pure Go stdlib multicast UDP (CGO_ENABLED=0, zero deprecated linkname dependencies).
type MDNSAdvertiser struct {
	AllowFallback bool

	mu         sync.Mutex
	conn       *net.UDPConn
	cancel     context.CancelFunc
	wg         sync.WaitGroup
	goodbyePkt []byte
}

// NewMDNSAdvertiser returns an RFC 6762/6763 mDNS advertiser.
func NewMDNSAdvertiser(allowFallback bool) *MDNSAdvertiser {
	return &MDNSAdvertiser{AllowFallback: allowFallback}
}

func (a *MDNSAdvertiser) Start(ctx context.Context, ad Advertisement) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := a.Stop(); err != nil {
		return err
	}

	host, _ := os.Hostname()
	if host == "" {
		host = "rayflock"
	}
	ipv4s, ipv6s := collectLocalIPs(ad.Interfaces)
	announcePkt := BuildServiceResponse(ad, host, ipv4s, ipv6s, 120)
	goodbyePkt := BuildServiceResponse(ad, host, ipv4s, ipv6s, 0)

	var iface *net.Interface
	if len(ad.Interfaces) > 0 {
		iface = &ad.Interfaces[0]
	}

	conn, err := net.ListenMulticastUDP("udp4", iface, mdnsUDPAddr4)
	if err != nil {
		if a.AllowFallback {
			return nil
		}
		return fmt.Errorf("mdns listen %s: %w", mdnsUDPAddr4.String(), err)
	}

	runCtx, cancel := context.WithCancel(context.Background())

	a.mu.Lock()
	a.conn = conn
	a.cancel = cancel
	a.goodbyePkt = goodbyePkt
	a.wg.Add(1)
	a.mu.Unlock()

	// Send initial unsolicited mDNS announcement.
	_, _ = conn.WriteToUDP(announcePkt, mdnsUDPAddr4)

	svc := serviceFQDN()
	go func() {
		defer a.wg.Done()
		buf := make([]byte, 4096)
		for {
			if runCtx.Err() != nil {
				return
			}
			_ = conn.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
			n, src, err := conn.ReadFromUDP(buf)
			if err != nil {
				var ne net.Error
				if errors.As(err, &ne) && ne.Timeout() {
					continue
				}
				return
			}
			if n < 12 || !isPTRQueryFor(buf[:n], svc) {
				continue
			}
			// Reply via multicast (RFC 6762) and also unicast if query came from non-5353 port.
			_, _ = conn.WriteToUDP(announcePkt, mdnsUDPAddr4)
			if src != nil && src.Port != mdnsPort {
				_, _ = conn.WriteToUDP(announcePkt, src)
			}
		}
	}()

	return nil
}

func (a *MDNSAdvertiser) Stop() error {
	a.mu.Lock()
	conn := a.conn
	cancel := a.cancel
	goodbye := a.goodbyePkt
	a.conn = nil
	a.cancel = nil
	a.goodbyePkt = nil
	a.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if conn != nil {
		if len(goodbye) > 0 {
			_, _ = conn.WriteToUDP(goodbye, mdnsUDPAddr4)
		}
		_ = conn.Close()
	}
	a.wg.Wait()
	return nil
}

// MDNSDiscoverer browses _rayflock._tcp.local. using pure Go stdlib RFC 6762/6763 DNS-SD.
type MDNSDiscoverer struct {
	AllowFallback bool
	Interface     *net.Interface
}

// NewMDNSDiscoverer returns an RFC 6762/6763 mDNS discoverer.
func NewMDNSDiscoverer(allowFallback bool) *MDNSDiscoverer {
	return &MDNSDiscoverer{AllowFallback: allowFallback}
}

func (d *MDNSDiscoverer) Discover(ctx context.Context, timeout time.Duration) ([]PeerInfo, error) {
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	browseCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Listen on an ephemeral UDPv4 port to receive unicast replies, plus multicast listener if permitted.
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		if d.AllowFallback {
			return nil, nil
		}
		return nil, fmt.Errorf("mdns open udp socket: %w", err)
	}
	defer conn.Close()

	svc := serviceFQDN()
	query := BuildPTRQuery(svc)
	if _, err := conn.WriteToUDP(query, mdnsUDPAddr4); err != nil {
		if d.AllowFallback {
			return nil, nil
		}
		return nil, fmt.Errorf("mdns send query: %w", err)
	}

	deadline, ok := browseCtx.Deadline()
	if !ok {
		deadline = time.Now().Add(timeout)
	}
	_ = conn.SetReadDeadline(deadline)

	var peers []PeerInfo
	buf := make([]byte, 4096)
	for {
		if browseCtx.Err() != nil {
			break
		}
		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				break
			}
			break
		}
		parsed := ParseServiceResponse(buf[:n], svc, time.Now().UTC())
		peers = append(peers, parsed...)
	}

	return dedupeAndSortPeers(peers), nil
}

// NoopAdvertiser is a zero-side-effect Advertiser for tests and disabled-mDNS runs.
type NoopAdvertiser struct {
	mu      sync.Mutex
	Started bool
	LastAd  Advertisement
}

func (n *NoopAdvertiser) Start(_ context.Context, ad Advertisement) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.Started = true
	n.LastAd = ad
	return nil
}

func (n *NoopAdvertiser) Stop() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.Started = false
	return nil
}

// StaticDiscoverer returns a fixed set of peers (or an injected error) for deterministic testing.
type StaticDiscoverer struct {
	Peers []PeerInfo
	Err   error
}

func (s *StaticDiscoverer) Discover(ctx context.Context, _ time.Duration) ([]PeerInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.Err != nil {
		return nil, s.Err
	}
	out := make([]PeerInfo, len(s.Peers))
	copy(out, s.Peers)
	return out, nil
}

// Tailscale CGNAT IPv4 range (100.64.0.0/10) and Tailscale IPv6 ULA prefix (fd7a:115c:a1e0::/48).
var (
	_, tailscaleIPv4Net, _ = net.ParseCIDR("100.64.0.0/10")
	_, tailscaleIPv6Net, _ = net.ParseCIDR("fd7a:115c:a1e0::/48")
)

// IsTailscaleIP reports whether ip falls within Tailscale's 100.64.0.0/10 or fd7a:115c:a1e0::/48 ranges.
func IsTailscaleIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip4 := ip.To4(); ip4 != nil {
		return tailscaleIPv4Net.Contains(ip4)
	}
	return tailscaleIPv6Net.Contains(ip)
}

// IsTailscaleHost reports whether host is a Tailscale IP or MagicDNS (.ts.net) hostname.
func IsTailscaleHost(host string) bool {
	h := strings.TrimSpace(strings.TrimSuffix(host, "."))
	if h == "" {
		return false
	}
	if ip := net.ParseIP(h); ip != nil {
		return IsTailscaleIP(ip)
	}
	low := strings.ToLower(h)
	return strings.HasSuffix(low, ".ts.net")
}

// ParseManagerAddr parses explicit manager addresses in any of the following forms:
// "host:port", "host", "[ipv6]:port", "https://host:port", or "http://host".
func ParseManagerAddr(raw string, defaultPort int) (host string, port int, err error) {
	if defaultPort <= 0 {
		defaultPort = protocol.DefaultManagerPort
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", 0, fmt.Errorf("%w: empty manager address", protocol.ErrInvalidRequest)
	}

	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil {
			return "", 0, fmt.Errorf("%w: parse manager URL %q: %v", protocol.ErrInvalidRequest, raw, err)
		}
		if u.Hostname() == "" {
			return "", 0, fmt.Errorf("%w: missing host in manager URL %q", protocol.ErrInvalidRequest, raw)
		}
		host = u.Hostname()
		if u.Port() != "" {
			p, err := strconv.Atoi(u.Port())
			if err != nil || p <= 0 || p > 65535 {
				return "", 0, fmt.Errorf("%w: invalid port in %q", protocol.ErrInvalidRequest, raw)
			}
			port = p
		} else {
			port = defaultPort
		}
		return host, port, nil
	}

	// Bare IPv6 address without brackets (e.g. "fd7a:115c:a1e0::1").
	if ip := net.ParseIP(s); ip != nil {
		return ip.String(), defaultPort, nil
	}

	if h, pStr, splitErr := net.SplitHostPort(s); splitErr == nil {
		if strings.TrimSpace(h) == "" {
			return "", 0, fmt.Errorf("%w: empty host in %q", protocol.ErrInvalidRequest, raw)
		}
		p, err := strconv.Atoi(pStr)
		if err != nil || p <= 0 || p > 65535 {
			return "", 0, fmt.Errorf("%w: invalid port %q", protocol.ErrInvalidRequest, pStr)
		}
		return h, p, nil
	}

	// Bare hostname (without port).
	if strings.ContainsAny(s, " /\t\r\n") {
		return "", 0, fmt.Errorf("%w: invalid manager host %q", protocol.ErrInvalidRequest, raw)
	}
	return s, defaultPort, nil
}

// PeerResolver resolves Manager endpoints with strict priority:
//  1. Explicit --manager host:port addresses (always highest priority)
//  2. Tailscale peers (100.64.0.0/10, fd7a:115c:a1e0::/48, or *.ts.net)
//  3. Local mDNS (_rayflock._tcp.local.) / LAN peers
type PeerResolver struct {
	ExplicitManagers []string
	TailscalePeers   []string
	LANPeers         []string
	Discoverer       Discoverer
	DefaultPort      int
	MDNSTimeout      time.Duration
}

// Resolve returns all available Manager peers ordered by priority (Explicit > Tailscale > mDNS > LAN).
func (r *PeerResolver) Resolve(ctx context.Context) ([]PeerInfo, error) {
	defaultPort := r.DefaultPort
	if defaultPort <= 0 {
		defaultPort = protocol.DefaultManagerPort
	}
	now := time.Now().UTC()

	var peers []PeerInfo
	for _, raw := range r.ExplicitManagers {
		host, port, err := ParseManagerAddr(raw, defaultPort)
		if err != nil {
			return nil, err
		}
		peers = append(peers, PeerInfo{
			Host:     host,
			Port:     port,
			Address:  net.JoinHostPort(host, strconv.Itoa(port)),
			Source:   SourceExplicit,
			LastSeen: now,
		})
	}

	for _, raw := range r.TailscalePeers {
		host, port, err := ParseManagerAddr(raw, defaultPort)
		if err != nil {
			return nil, err
		}
		src := SourceTailscale
		if !IsTailscaleHost(host) {
			src = SourceLAN
		}
		peers = append(peers, PeerInfo{
			Host:     host,
			Port:     port,
			Address:  net.JoinHostPort(host, strconv.Itoa(port)),
			Source:   src,
			LastSeen: now,
		})
	}

	for _, raw := range r.LANPeers {
		host, port, err := ParseManagerAddr(raw, defaultPort)
		if err != nil {
			return nil, err
		}
		src := SourceLAN
		if IsTailscaleHost(host) {
			src = SourceTailscale
		}
		peers = append(peers, PeerInfo{
			Host:     host,
			Port:     port,
			Address:  net.JoinHostPort(host, strconv.Itoa(port)),
			Source:   src,
			LastSeen: now,
		})
	}

	var mdnsErr error
	if r.Discoverer != nil {
		timeout := r.MDNSTimeout
		if timeout <= 0 {
			timeout = 2 * time.Second
		}
		discovered, err := r.Discoverer.Discover(ctx, timeout)
		if err != nil {
			mdnsErr = err
		} else {
			for _, p := range discovered {
				if p.Port <= 0 {
					p.Port = defaultPort
				}
				if p.Address == "" && p.Host != "" {
					p.Address = net.JoinHostPort(p.Host, strconv.Itoa(p.Port))
				}
				if p.Source == "" {
					p.Source = SourceMDNS
				}
				if p.Source != SourceExplicit && IsTailscaleHost(p.Host) {
					p.Source = SourceTailscale
				}
				peers = append(peers, p)
			}
		}
	}

	merged := dedupeAndSortPeers(peers)
	if len(merged) == 0 && mdnsErr != nil {
		return nil, mdnsErr
	}
	return merged, nil
}

// ResolvePrimary returns the single highest-priority Manager endpoint.
// When ExplicitManagers is configured, it returns immediately without waiting on mDNS.
func (r *PeerResolver) ResolvePrimary(ctx context.Context) (PeerInfo, error) {
	if len(r.ExplicitManagers) > 0 {
		defaultPort := r.DefaultPort
		if defaultPort <= 0 {
			defaultPort = protocol.DefaultManagerPort
		}
		host, port, err := ParseManagerAddr(r.ExplicitManagers[0], defaultPort)
		if err != nil {
			return PeerInfo{}, err
		}
		return PeerInfo{
			Host:     host,
			Port:     port,
			Address:  net.JoinHostPort(host, strconv.Itoa(port)),
			Source:   SourceExplicit,
			LastSeen: time.Now().UTC(),
		}, nil
	}

	peers, err := r.Resolve(ctx)
	if err != nil {
		return PeerInfo{}, err
	}
	if len(peers) == 0 {
		return PeerInfo{}, fmt.Errorf("%w: no RayFlock managers discovered", protocol.ErrNotFound)
	}
	return peers[0], nil
}

func sourcePriority(src PeerSource) int {
	switch src {
	case SourceExplicit:
		return 0
	case SourceTailscale:
		return 1
	case SourceMDNS:
		return 2
	case SourceLAN:
		return 3
	default:
		return 4
	}
}

func dedupeAndSortPeers(peers []PeerInfo) []PeerInfo {
	if len(peers) == 0 {
		return nil
	}

	type indexedPeer struct {
		peer  PeerInfo
		order int
	}
	byAddr := make(map[string]indexedPeer, len(peers))
	for i, p := range peers {
		key := strings.ToLower(strings.TrimSpace(p.Address))
		if key == "" {
			continue
		}
		existing, ok := byAddr[key]
		if !ok {
			byAddr[key] = indexedPeer{peer: p, order: i}
			continue
		}
		// Keep higher-priority source while enriching missing metadata (ManagerID, TLSFingerprint, Version).
		winner := existing.peer
		loser := p
		order := existing.order
		if sourcePriority(p.Source) < sourcePriority(existing.peer.Source) {
			winner = p
			loser = existing.peer
			order = i
		}
		if winner.ManagerID == "" {
			winner.ManagerID = loser.ManagerID
		}
		if winner.Version == "" {
			winner.Version = loser.Version
		}
		if winner.TLSFingerprint == "" {
			winner.TLSFingerprint = loser.TLSFingerprint
		}
		if winner.Instance == "" {
			winner.Instance = loser.Instance
		}
		if len(winner.TXT) == 0 && len(loser.TXT) > 0 {
			winner.TXT = loser.TXT
		}
		byAddr[key] = indexedPeer{peer: winner, order: order}
	}

	list := make([]indexedPeer, 0, len(byAddr))
	for _, v := range byAddr {
		list = append(list, v)
	}

	sort.SliceStable(list, func(i, j int) bool {
		pi := sourcePriority(list[i].peer.Source)
		pj := sourcePriority(list[j].peer.Source)
		if pi != pj {
			return pi < pj
		}
		// Within explicit peers, preserve user-configured order.
		if list[i].peer.Source == SourceExplicit {
			return list[i].order < list[j].order
		}
		// Within same non-explicit tier, sort deterministically by address.
		return list[i].peer.Address < list[j].peer.Address
	})

	out := make([]PeerInfo, len(list))
	for i, item := range list {
		out[i] = item.peer
	}
	return out
}
