package mesh

import (
	"encoding/binary"
	"fmt"
	"net"
	"strconv"
	"strings"
)

// DefaultMDNSService is the DNS-SD service type advertised by Cell-MCP mesh nodes.
const DefaultMDNSService = "_cell-mcp._tcp.local."

// DefaultMulticastAddr is the standard RFC 6762 IPv4 mDNS multicast address.
const DefaultMulticastAddr = "224.0.0.251:5353"

const (
	dnsTypeA   uint16 = 1
	dnsTypePTR uint16 = 12
	dnsTypeTXT uint16 = 16
	dnsTypeSRV uint16 = 33

	dnsClassIN uint16 = 1
)

// PeerAnnouncement represents a Cell-MCP node advertised over mDNS/DNS-SD.
type PeerAnnouncement struct {
	CellID    string
	CellName  string
	Cluster   string
	Role      string
	Transport string
	Host      string
	Port      int
	Endpoint  string
	Version   string
	AuthProof string
	TTL       uint32
	// Timestamp is the Unix time (seconds) at which the announcement was signed.
	Timestamp int64
}

// ApplyDefaults fills the fields a receiver would otherwise default, so the signed
// values match exactly what DecodeMDNSAnnouncement reconstructs.
func (ann *PeerAnnouncement) ApplyDefaults() {
	if ann.Transport == "" {
		ann.Transport = "http"
	}
	if ann.Endpoint == "" {
		if ann.Transport == "sse" {
			ann.Endpoint = "/sse"
		} else {
			ann.Endpoint = "/mcp"
		}
	}
	if ann.Cluster == "" {
		ann.Cluster = "default"
	}
}

// EncodeMDNSAnnouncement encodes a PeerAnnouncement into a valid RFC 6762 mDNS response
// packet containing PTR, SRV, TXT, and (when IPv4 is available) A records.
// Setting TTL=0 produces a standard mDNS "goodbye" packet notifying peers of shutdown.
func EncodeMDNSAnnouncement(ann PeerAnnouncement) ([]byte, error) {
	if ann.CellID == "" || ann.Port <= 0 || ann.Port > 65535 {
		return nil, fmt.Errorf("invalid peer announcement: cell_id=%q port=%d", ann.CellID, ann.Port)
	}

	instanceName := sanitizeDNSLabel(ann.CellID) + "." + DefaultMDNSService
	targetHost := sanitizeDNSLabel(ann.CellID) + ".local."

	var ip4 net.IP
	if parsed := net.ParseIP(ann.Host); parsed != nil {
		ip4 = parsed.To4()
	}

	anCount := uint16(3) // PTR + SRV + TXT
	if ip4 != nil {
		anCount = 4 // + A
	}

	var buf []byte
	// 12-byte DNS Header: ID=0, Flags=0x8400 (Response + Authoritative), QDCOUNT=0, ANCOUNT, NSCOUNT=0, ARCOUNT=0.
	hdr := make([]byte, 12)
	binary.BigEndian.PutUint16(hdr[2:4], 0x8400)
	binary.BigEndian.PutUint16(hdr[6:8], anCount)
	buf = append(buf, hdr...)

	// 1. PTR record: _cell-mcp._tcp.local. -> <instance>._cell-mcp._tcp.local.
	ptrData, err := encodeDNSName(instanceName)
	if err != nil {
		return nil, err
	}
	buf, err = appendDNSRecord(buf, DefaultMDNSService, dnsTypePTR, dnsClassIN, ann.TTL, ptrData)
	if err != nil {
		return nil, err
	}

	// 2. SRV record: <instance> -> priority=0, weight=0, port, targetHost
	targetBytes, err := encodeDNSName(targetHost)
	if err != nil {
		return nil, err
	}
	srvData := make([]byte, 6, 6+len(targetBytes))
	binary.BigEndian.PutUint16(srvData[0:2], 0)
	binary.BigEndian.PutUint16(srvData[2:4], 0)
	binary.BigEndian.PutUint16(srvData[4:6], uint16(ann.Port))
	srvData = append(srvData, targetBytes...)
	buf, err = appendDNSRecord(buf, instanceName, dnsTypeSRV, dnsClassIN, ann.TTL, srvData)
	if err != nil {
		return nil, err
	}

	// 3. TXT record: key=value metadata pairs
	txtPairs := []string{
		"id=" + ann.CellID,
		"name=" + ann.CellName,
		"cluster=" + ann.Cluster,
		"role=" + ann.Role,
		"transport=" + ann.Transport,
		"endpoint=" + ann.Endpoint,
		"host=" + ann.Host,
		"ver=" + ann.Version,
	}
	if ann.Timestamp > 0 {
		txtPairs = append(txtPairs, "ts="+strconv.FormatInt(ann.Timestamp, 10))
	}
	if ann.AuthProof != "" {
		txtPairs = append(txtPairs, "auth="+ann.AuthProof)
	}
	var txtData []byte
	for _, kv := range txtPairs {
		if len(kv) > 255 {
			kv = kv[:255]
		}
		txtData = append(txtData, byte(len(kv)))
		txtData = append(txtData, kv...)
	}
	buf, err = appendDNSRecord(buf, instanceName, dnsTypeTXT, dnsClassIN, ann.TTL, txtData)
	if err != nil {
		return nil, err
	}

	// 4. Optional A record: <cellID>.local. -> IPv4
	if ip4 != nil {
		buf, err = appendDNSRecord(buf, targetHost, dnsTypeA, dnsClassIN, ann.TTL, ip4)
		if err != nil {
			return nil, err
		}
	}

	return buf, nil
}

// EncodeMDNSQuery encodes an RFC 6762 PTR query for `_cell-mcp._tcp.local.`.
func EncodeMDNSQuery() ([]byte, error) {
	var buf []byte
	hdr := make([]byte, 12)
	binary.BigEndian.PutUint16(hdr[4:6], 1) // QDCOUNT = 1
	buf = append(buf, hdr...)

	qname, err := encodeDNSName(DefaultMDNSService)
	if err != nil {
		return nil, err
	}
	buf = append(buf, qname...)
	tail := make([]byte, 4)
	binary.BigEndian.PutUint16(tail[0:2], dnsTypePTR)
	binary.BigEndian.PutUint16(tail[2:4], dnsClassIN)
	buf = append(buf, tail...)
	return buf, nil
}

// IsMDNSQuery reports whether pkt is a DNS-SD query asking for `_cell-mcp._tcp.local.`.
func IsMDNSQuery(pkt []byte) bool {
	if len(pkt) < 12 {
		return false
	}
	flags := binary.BigEndian.Uint16(pkt[2:4])
	if flags&0x8000 != 0 {
		return false // Response, not query.
	}
	qdCount := int(binary.BigEndian.Uint16(pkt[4:6]))
	offset := 12
	for i := 0; i < qdCount; i++ {
		name, next, err := decodeDNSName(pkt, offset)
		if err != nil || next+4 > len(pkt) {
			return false
		}
		qtype := binary.BigEndian.Uint16(pkt[next : next+2])
		offset = next + 4
		if strings.EqualFold(name, DefaultMDNSService) && (qtype == dnsTypePTR || qtype == 255) {
			return true
		}
	}
	return false
}

// DecodeMDNSAnnouncement parses a raw mDNS response packet into a PeerAnnouncement if it
// advertises a `_cell-mcp._tcp.local.` service instance.
func DecodeMDNSAnnouncement(pkt []byte, fallbackIP string) (PeerAnnouncement, bool) {
	if len(pkt) < 12 {
		return PeerAnnouncement{}, false
	}
	flags := binary.BigEndian.Uint16(pkt[2:4])
	if flags&0x8000 == 0 {
		return PeerAnnouncement{}, false // Not a response.
	}

	qdCount := int(binary.BigEndian.Uint16(pkt[4:6]))
	anCount := int(binary.BigEndian.Uint16(pkt[6:8]))
	nsCount := int(binary.BigEndian.Uint16(pkt[8:10]))
	arCount := int(binary.BigEndian.Uint16(pkt[10:12]))

	offset := 12
	for i := 0; i < qdCount; i++ {
		_, next, err := decodeDNSName(pkt, offset)
		if err != nil || next+4 > len(pkt) {
			return PeerAnnouncement{}, false
		}
		offset = next + 4
	}

	var (
		hasService bool
		ann        PeerAnnouncement
		aRecordIP  string
		ttlSet     bool
	)

	totalRR := anCount + nsCount + arCount
	for i := 0; i < totalRR; i++ {
		rrName, next, err := decodeDNSName(pkt, offset)
		if err != nil || next+10 > len(pkt) {
			break
		}
		rrType := binary.BigEndian.Uint16(pkt[next : next+2])
		ttl := binary.BigEndian.Uint32(pkt[next+4 : next+8])
		rdLen := int(binary.BigEndian.Uint16(pkt[next+8 : next+10]))
		rdStart := next + 10
		rdEnd := rdStart + rdLen
		if rdEnd > len(pkt) {
			break
		}
		offset = rdEnd

		switch rrType {
		case dnsTypePTR:
			if strings.EqualFold(rrName, DefaultMDNSService) {
				hasService = true
				if !ttlSet {
					ann.TTL = ttl
					ttlSet = true
				}
			}
		case dnsTypeSRV:
			if strings.HasSuffix(strings.ToLower(rrName), strings.ToLower(DefaultMDNSService)) && rdLen >= 6 {
				hasService = true
				ann.Port = int(binary.BigEndian.Uint16(pkt[rdStart+4 : rdStart+6]))
				ann.TTL = ttl
				ttlSet = true
			}
		case dnsTypeTXT:
			if strings.HasSuffix(strings.ToLower(rrName), strings.ToLower(DefaultMDNSService)) {
				hasService = true
				kv := decodeTXTRecord(pkt[rdStart:rdEnd])
				if v := kv["id"]; v != "" {
					ann.CellID = v
				}
				if v := kv["name"]; v != "" {
					ann.CellName = v
				}
				if v := kv["cluster"]; v != "" {
					ann.Cluster = v
				}
				if v := kv["role"]; v != "" {
					ann.Role = v
				}
				if v := kv["transport"]; v != "" {
					ann.Transport = v
				}
				if v := kv["endpoint"]; v != "" {
					ann.Endpoint = v
				}
				if v := kv["host"]; v != "" {
					ann.Host = v
				}
				if v := kv["ver"]; v != "" {
					ann.Version = v
				}
				if v := kv["auth"]; v != "" {
					ann.AuthProof = v
				}
				if v := kv["ts"]; v != "" {
					if ts, err := strconv.ParseInt(v, 10, 64); err == nil {
						ann.Timestamp = ts
					}
				}
				if !ttlSet {
					ann.TTL = ttl
					ttlSet = true
				}
			}
		case dnsTypeA:
			if rdLen == 4 {
				aRecordIP = net.IP(pkt[rdStart:rdEnd]).String()
			}
		}
	}

	if !hasService || ann.CellID == "" || ann.Port <= 0 {
		return PeerAnnouncement{}, false
	}
	if ann.Host == "" {
		if aRecordIP != "" {
			ann.Host = aRecordIP
		} else {
			ann.Host = fallbackIP
		}
	}
	if ann.Host == "" {
		ann.Host = "127.0.0.1"
	}
	ann.ApplyDefaults()
	return ann, true
}

func appendDNSRecord(buf []byte, name string, rrType, rrClass uint16, ttl uint32, rdata []byte) ([]byte, error) {
	encodedName, err := encodeDNSName(name)
	if err != nil {
		return nil, err
	}
	buf = append(buf, encodedName...)
	meta := make([]byte, 10)
	binary.BigEndian.PutUint16(meta[0:2], rrType)
	binary.BigEndian.PutUint16(meta[2:4], rrClass)
	binary.BigEndian.PutUint32(meta[4:8], ttl)
	binary.BigEndian.PutUint16(meta[8:10], uint16(len(rdata)))
	buf = append(buf, meta...)
	buf = append(buf, rdata...)
	return buf, nil
}

func encodeDNSName(name string) ([]byte, error) {
	trimmed := strings.TrimSuffix(name, ".")
	if trimmed == "" {
		return []byte{0}, nil
	}
	labels := strings.Split(trimmed, ".")
	var out []byte
	for _, lbl := range labels {
		if len(lbl) == 0 || len(lbl) > 63 {
			return nil, fmt.Errorf("invalid DNS label %q in %q", lbl, name)
		}
		out = append(out, byte(len(lbl)))
		out = append(out, lbl...)
	}
	out = append(out, 0)
	return out, nil
}

func decodeDNSName(pkt []byte, offset int) (string, int, error) {
	var (
		labels  []string
		jumped  bool
		nextOff int
		seen    = 0
	)
	for {
		if offset >= len(pkt) {
			return "", 0, fmt.Errorf("truncated DNS name")
		}
		if seen > 64 {
			return "", 0, fmt.Errorf("DNS compression pointer loop")
		}
		seen++

		length := int(pkt[offset])
		if length == 0 {
			if !jumped {
				nextOff = offset + 1
			}
			break
		}
		if length&0xC0 == 0xC0 {
			if offset+1 >= len(pkt) {
				return "", 0, fmt.Errorf("truncated DNS pointer")
			}
			ptr := int(binary.BigEndian.Uint16(pkt[offset:offset+2]) & 0x3FFF)
			if !jumped {
				nextOff = offset + 2
				jumped = true
			}
			offset = ptr
			continue
		}
		offset++
		if offset+length > len(pkt) {
			return "", 0, fmt.Errorf("truncated DNS label")
		}
		labels = append(labels, string(pkt[offset:offset+length]))
		offset += length
	}
	return strings.Join(labels, ".") + ".", nextOff, nil
}

func decodeTXTRecord(data []byte) map[string]string {
	out := make(map[string]string)
	i := 0
	for i < len(data) {
		l := int(data[i])
		i++
		if i+l > len(data) {
			break
		}
		entry := string(data[i : i+l])
		i += l
		if k, v, ok := strings.Cut(entry, "="); ok {
			out[strings.ToLower(strings.TrimSpace(k))] = v
		}
	}
	return out
}

func sanitizeDNSLabel(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "cell"
	}
	if len(out) > 63 {
		out = out[:63]
	}
	return out
}

// ResolveHostPort extracts a routable host IP and port from an upstream listen address.
func ResolveHostPort(listenAddr, advertiseHost string) (string, int, error) {
	host, portStr, err := net.SplitHostPort(strings.TrimSpace(listenAddr))
	if err != nil {
		return "", 0, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 {
		return "", 0, fmt.Errorf("invalid port %q", portStr)
	}
	if advertiseHost != "" {
		return advertiseHost, port, nil
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		if ip := firstNonLoopbackIPv4(); ip != "" {
			return ip, port, nil
		}
		return "127.0.0.1", port, nil
	}
	return host, port, nil
}

func firstNonLoopbackIPv4() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		ipNet, ok := a.(*net.IPNet)
		if !ok || ipNet.IP == nil || ipNet.IP.IsLoopback() {
			continue
		}
		if v4 := ipNet.IP.To4(); v4 != nil {
			return v4.String()
		}
	}
	return ""
}
