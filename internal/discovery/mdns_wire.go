// SPDX-License-Identifier: Apache-2.0
package discovery

import (
	"encoding/binary"
	"errors"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

const (
	dnsTypeA    uint16 = 1
	dnsTypePTR  uint16 = 12
	dnsTypeTXT  uint16 = 16
	dnsTypeAAAA uint16 = 28
	dnsTypeSRV  uint16 = 33

	dnsClassIN         uint16 = 1
	dnsClassCacheFlush uint16 = 0x8001

	dnsFlagResponse uint16 = 0x8000
	dnsFlagAuth     uint16 = 0x0400

	mdnsMulticastIPv4 = "224.0.0.251"
	mdnsPort          = 5353
)

var (
	errMalformedDNS = errors.New("malformed DNS-SD packet")
	mdnsUDPAddr4    = &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: mdnsPort}
)

func serviceFQDN() string {
	dom := strings.Trim(protocol.MDNSDomain, ".")
	if dom == "" {
		dom = "local"
	}
	return strings.Trim(protocol.MDNSServiceType, ".") + "." + dom + "."
}

func encodeDNSName(name string) []byte {
	trimmed := strings.Trim(name, ".")
	if trimmed == "" {
		return []byte{0}
	}
	labels := strings.Split(trimmed, ".")
	out := make([]byte, 0, len(trimmed)+2)
	for _, lbl := range labels {
		if len(lbl) == 0 {
			continue
		}
		if len(lbl) > 63 {
			lbl = lbl[:63]
		}
		out = append(out, byte(len(lbl)))
		out = append(out, lbl...)
	}
	out = append(out, 0)
	return out
}

func decodeDNSName(msg []byte, offset int) (string, int, error) {
	if offset < 0 || offset >= len(msg) {
		return "", 0, errMalformedDNS
	}
	var (
		labels   []string
		pos      = offset
		endPos   = -1
		jumps    = 0
		maxJumps = 16
	)
	for {
		if pos >= len(msg) {
			return "", 0, errMalformedDNS
		}
		length := int(msg[pos])
		if length == 0 {
			if endPos < 0 {
				endPos = pos + 1
			}
			break
		}
		if length&0xC0 == 0xC0 {
			if pos+1 >= len(msg) {
				return "", 0, errMalformedDNS
			}
			ptr := int(binary.BigEndian.Uint16(msg[pos:pos+2]) & 0x3FFF)
			if ptr >= len(msg) {
				return "", 0, errMalformedDNS
			}
			if endPos < 0 {
				endPos = pos + 2
			}
			pos = ptr
			jumps++
			if jumps > maxJumps {
				return "", 0, errMalformedDNS
			}
			continue
		}
		if length&0xC0 != 0 {
			return "", 0, errMalformedDNS
		}
		pos++
		if pos+length > len(msg) {
			return "", 0, errMalformedDNS
		}
		labels = append(labels, string(msg[pos:pos+length]))
		pos += length
	}
	if len(labels) == 0 {
		return ".", endPos, nil
	}
	return strings.Join(labels, ".") + ".", endPos, nil
}

// BuildPTRQuery constructs an RFC 6762 mDNS PTR query packet for serviceName (e.g. "_rayflock._tcp.local.").
func BuildPTRQuery(serviceName string) []byte {
	qname := encodeDNSName(serviceName)
	buf := make([]byte, 12+len(qname)+4)
	binary.BigEndian.PutUint16(buf[4:6], 1) // QDCOUNT = 1
	copy(buf[12:], qname)
	off := 12 + len(qname)
	binary.BigEndian.PutUint16(buf[off:off+2], dnsTypePTR)
	binary.BigEndian.PutUint16(buf[off+2:off+4], dnsClassIN)
	return buf
}

// isPTRQueryFor reports whether msg is a DNS query asking for PTR (or ANY) on serviceName.
func isPTRQueryFor(msg []byte, serviceName string) bool {
	if len(msg) < 12 {
		return false
	}
	flags := binary.BigEndian.Uint16(msg[2:4])
	if flags&dnsFlagResponse != 0 {
		return false
	}
	qdCount := int(binary.BigEndian.Uint16(msg[4:6]))
	want := strings.ToLower(strings.TrimSuffix(serviceName, ".")) + "."
	pos := 12
	for i := 0; i < qdCount; i++ {
		qname, next, err := decodeDNSName(msg, pos)
		if err != nil || next+4 > len(msg) {
			return false
		}
		qtype := binary.BigEndian.Uint16(msg[next : next+2])
		pos = next + 4
		if strings.ToLower(qname) == want && (qtype == dnsTypePTR || qtype == 255) {
			return true
		}
	}
	return false
}

func appendRR(dst []byte, name string, rrType, rrClass uint16, ttl uint32, rdata []byte) []byte {
	dst = append(dst, encodeDNSName(name)...)
	var hdr [10]byte
	binary.BigEndian.PutUint16(hdr[0:2], rrType)
	binary.BigEndian.PutUint16(hdr[2:4], rrClass)
	binary.BigEndian.PutUint32(hdr[4:8], ttl)
	binary.BigEndian.PutUint16(hdr[8:10], uint16(len(rdata)))
	dst = append(dst, hdr[:]...)
	dst = append(dst, rdata...)
	return dst
}

// BuildServiceResponse encodes an RFC 6762/6763 DNS-SD response announcing a RayFlock Manager.
func BuildServiceResponse(ad Advertisement, hostFQDN string, ipv4s, ipv6s []net.IP, ttl uint32) []byte {
	port := ad.Port
	if port <= 0 {
		port = protocol.DefaultManagerPort
	}
	svc := serviceFQDN()
	inst := strings.TrimSpace(ad.InstanceName)
	if inst == "" {
		if ad.ManagerID != "" {
			inst = "rayflock-" + ad.ManagerID
		} else {
			inst = "rayflock-manager"
		}
	}
	inst = strings.ReplaceAll(inst, ".", "-")
	instFQDN := inst + "." + svc

	hostFQDN = strings.TrimSuffix(strings.TrimSpace(hostFQDN), ".")
	if hostFQDN == "" {
		hostFQDN = "rayflock.local"
	}
	if !strings.HasSuffix(strings.ToLower(hostFQDN), ".local") {
		hostFQDN += ".local"
	}
	hostFQDN += "."

	// PTR record in Answer section.
	ptrRData := encodeDNSName(instFQDN)

	// SRV record in Additional section.
	targetEncoded := encodeDNSName(hostFQDN)
	srvRData := make([]byte, 6+len(targetEncoded))
	binary.BigEndian.PutUint16(srvRData[4:6], uint16(port))
	copy(srvRData[6:], targetEncoded)

	// TXT record in Additional section.
	txtStrings := BuildTXTRecords(ad)
	var txtRData []byte
	for _, s := range txtStrings {
		if len(s) > 255 {
			s = s[:255]
		}
		txtRData = append(txtRData, byte(len(s)))
		txtRData = append(txtRData, s...)
	}
	if len(txtRData) == 0 {
		txtRData = []byte{0}
	}

	var valid4 []net.IP
	for _, ip := range ipv4s {
		if ip4 := ip.To4(); ip4 != nil {
			valid4 = append(valid4, ip4)
		}
	}
	var valid6 []net.IP
	for _, ip := range ipv6s {
		if ip != nil && ip.To4() == nil && len(ip.To16()) == net.IPv6len {
			valid6 = append(valid6, ip.To16())
		}
	}

	arCount := uint16(2 + len(valid4) + len(valid6))

	var pkt []byte
	var hdr [12]byte
	binary.BigEndian.PutUint16(hdr[2:4], dnsFlagResponse|dnsFlagAuth)
	binary.BigEndian.PutUint16(hdr[6:8], 1)       // ANCOUNT = 1 (PTR)
	binary.BigEndian.PutUint16(hdr[10:12], arCount) // ARCOUNT (SRV + TXT + A/AAAA)
	pkt = append(pkt, hdr[:]...)

	pkt = appendRR(pkt, svc, dnsTypePTR, dnsClassIN, ttl, ptrRData)
	pkt = appendRR(pkt, instFQDN, dnsTypeSRV, dnsClassCacheFlush, ttl, srvRData)
	pkt = appendRR(pkt, instFQDN, dnsTypeTXT, dnsClassCacheFlush, ttl, txtRData)
	for _, ip4 := range valid4 {
		pkt = appendRR(pkt, hostFQDN, dnsTypeA, dnsClassCacheFlush, ttl, ip4)
	}
	for _, ip6 := range valid6 {
		pkt = appendRR(pkt, hostFQDN, dnsTypeAAAA, dnsClassCacheFlush, ttl, ip6)
	}
	return pkt
}

// ParseServiceResponse decodes an RFC 6762/6763 DNS-SD response packet into RayFlock PeerInfo records.
func ParseServiceResponse(msg []byte, serviceName string, seen time.Time) []PeerInfo {
	if len(msg) < 12 {
		return nil
	}
	flags := binary.BigEndian.Uint16(msg[2:4])
	if flags&dnsFlagResponse == 0 {
		return nil
	}

	qdCount := int(binary.BigEndian.Uint16(msg[4:6]))
	anCount := int(binary.BigEndian.Uint16(msg[6:8]))
	nsCount := int(binary.BigEndian.Uint16(msg[8:10]))
	arCount := int(binary.BigEndian.Uint16(msg[10:12]))

	pos := 12
	for i := 0; i < qdCount; i++ {
		_, next, err := decodeDNSName(msg, pos)
		if err != nil || next+4 > len(msg) {
			return nil
		}
		pos = next + 4
	}

	type srvRec struct {
		target string
		port   int
		ttl    uint32
	}

	wantSvc := strings.ToLower(strings.TrimSuffix(serviceName, ".")) + "."
	instances := make(map[string]string) // lower(instFQDN) -> original instFQDN
	srvs := make(map[string]srvRec)
	txts := make(map[string][]string)
	hostIPv4 := make(map[string][]net.IP)
	hostIPv6 := make(map[string][]net.IP)

	totalRRs := anCount + nsCount + arCount
	for i := 0; i < totalRRs; i++ {
		name, next, err := decodeDNSName(msg, pos)
		if err != nil || next+10 > len(msg) {
			break
		}
		rrType := binary.BigEndian.Uint16(msg[next : next+2])
		ttl := binary.BigEndian.Uint32(msg[next+4 : next+8])
		rdLen := int(binary.BigEndian.Uint16(msg[next+8 : next+10]))
		rdataStart := next + 10
		rdataEnd := rdataStart + rdLen
		if rdataEnd > len(msg) {
			break
		}
		pos = rdataEnd

		nameLower := strings.ToLower(name)
		switch rrType {
		case dnsTypePTR:
			if nameLower == wantSvc && ttl > 0 {
				target, _, err := decodeDNSName(msg, rdataStart)
				if err == nil && target != "" {
					instances[strings.ToLower(target)] = target
				}
			}
		case dnsTypeSRV:
			if rdLen >= 6 && ttl > 0 {
				port := int(binary.BigEndian.Uint16(msg[rdataStart+4 : rdataStart+6]))
				target, _, err := decodeDNSName(msg, rdataStart+6)
				if err == nil {
					srvs[nameLower] = srvRec{target: target, port: port, ttl: ttl}
				}
			}
		case dnsTypeTXT:
			if ttl > 0 {
				var strs []string
				p := rdataStart
				for p < rdataEnd {
					l := int(msg[p])
					p++
					if p+l > rdataEnd {
						break
					}
					if l > 0 {
						strs = append(strs, string(msg[p:p+l]))
					}
					p += l
				}
				txts[nameLower] = strs
			}
		case dnsTypeA:
			if rdLen == 4 && ttl > 0 {
				ip := make(net.IP, 4)
				copy(ip, msg[rdataStart:rdataEnd])
				hostIPv4[nameLower] = append(hostIPv4[nameLower], ip)
			}
		case dnsTypeAAAA:
			if rdLen == 16 && ttl > 0 {
				ip := make(net.IP, 16)
				copy(ip, msg[rdataStart:rdataEnd])
				hostIPv6[nameLower] = append(hostIPv6[nameLower], ip)
			}
		}
	}

	// If no PTR was present, still accept SRV records under wantSvc.
	if len(instances) == 0 {
		for instKey := range srvs {
			if strings.HasSuffix(instKey, "."+wantSvc) {
				instances[instKey] = instKey
			}
		}
	}

	var peers []PeerInfo
	for instKey, instOrig := range instances {
		srv, hasSRV := srvs[instKey]
		txt := ParseTXTRecords(txts[instKey])

		port := 0
		hostName := ""
		if hasSRV {
			port = srv.port
			hostName = srv.target
		}
		if port <= 0 {
			if pStr, ok := txt[TXTKeyPort]; ok {
				if p, err := strconv.Atoi(pStr); err == nil && p > 0 {
					port = p
				}
			}
		}
		if port <= 0 {
			port = protocol.DefaultManagerPort
		}

		hostKey := strings.ToLower(hostName)
		peer, ok := buildDiscoveredPeer(
			strings.TrimSuffix(instOrig, "."+wantSvc),
			hostName,
			port,
			hostIPv4[hostKey],
			hostIPv6[hostKey],
			txt,
			seen,
		)
		if ok {
			peers = append(peers, peer)
		}
	}
	return dedupeAndSortPeers(peers)
}

func buildDiscoveredPeer(
	instance string,
	hostName string,
	port int,
	ipv4s []net.IP,
	ipv6s []net.IP,
	txt map[string]string,
	seen time.Time,
) (PeerInfo, bool) {
	var allIPs []net.IP
	allIPs = append(allIPs, ipv4s...)
	allIPs = append(allIPs, ipv6s...)

	var (
		bestHost  string
		addresses []string
		isTS      bool
	)

	// Priority: Tailscale IP > non-loopback IPv4 > non-link-local IPv6 > any IP > hostname.
	for _, ip := range allIPs {
		if ip == nil {
			continue
		}
		s := ip.String()
		addresses = append(addresses, net.JoinHostPort(s, strconv.Itoa(port)))
		if IsTailscaleIP(ip) && !isTS {
			bestHost = s
			isTS = true
		}
	}
	if bestHost == "" {
		for _, ip := range ipv4s {
			if ip != nil && !ip.IsLoopback() {
				bestHost = ip.String()
				break
			}
		}
	}
	if bestHost == "" {
		for _, ip := range ipv6s {
			if ip != nil && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() {
				bestHost = ip.String()
				break
			}
		}
	}
	if bestHost == "" && len(allIPs) > 0 && allIPs[0] != nil {
		bestHost = allIPs[0].String()
	}
	if bestHost == "" {
		bestHost = strings.TrimSuffix(strings.TrimSpace(hostName), ".")
	}
	if bestHost == "" {
		return PeerInfo{}, false
	}

	source := SourceMDNS
	if isTS || IsTailscaleHost(bestHost) || IsTailscaleHost(hostName) {
		source = SourceTailscale
	}

	return PeerInfo{
		ManagerID:      txt[TXTKeyManagerID],
		Instance:       instance,
		Host:           bestHost,
		Port:           port,
		Address:        net.JoinHostPort(bestHost, strconv.Itoa(port)),
		Addresses:      addresses,
		Version:        txt[TXTKeyVersion],
		TLSFingerprint: txt[TXTKeyTLSFingerprint],
		Source:         source,
		TXT:            txt,
		LastSeen:       seen,
	}, true
}

func collectLocalIPs(ifaces []net.Interface) (ipv4s []net.IP, ipv6s []net.IP) {
	if len(ifaces) == 0 {
		all, err := net.Interfaces()
		if err != nil {
			return nil, nil
		}
		ifaces = all
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok || ipNet.IP == nil || ipNet.IP.IsLoopback() {
				continue
			}
			if ip4 := ipNet.IP.To4(); ip4 != nil {
				ipv4s = append(ipv4s, ip4)
			} else if !ipNet.IP.IsLinkLocalUnicast() {
				ipv6s = append(ipv6s, ipNet.IP.To16())
			}
		}
	}
	return ipv4s, ipv6s
}
