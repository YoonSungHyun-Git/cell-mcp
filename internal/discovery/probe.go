package discovery

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

// ProbeResult describes a live MCP endpoint discovered by protocol fingerprinting.
type ProbeResult struct {
	Transport  config.TransportType
	URL        string
	ServerName string // Real MCP serverInfo.name or peer cell_id when available
	IsPeer     bool
	CellID     string
}

// wellKnownNonMCPPorts lists standard database/infra ports skipped during auto-probing
// so we never send HTTP requests to Postgres, MySQL, Redis, SSH, etc.
var wellKnownNonMCPPorts = map[int]bool{
	22:    true, // SSH
	25:    true, // SMTP
	53:    true, // DNS
	110:   true, // POP3
	143:   true, // IMAP
	445:   true, // SMB
	1433:  true, // MSSQL
	3306:  true, // MySQL
	5432:  true, // PostgreSQL
	5672:  true, // RabbitMQ
	6379:  true, // Redis
	9092:  true, // Kafka
	9200:  true, // Elasticsearch
	11211: true, // Memcached
	27017: true, // MongoDB
}

// IsLikelyInfraPort reports whether port belongs to a well-known non-MCP database/infra protocol.
func IsLikelyInfraPort(port int) bool {
	return wellKnownNonMCPPorts[port]
}

// ProbeEndpoint checks whether host:port serves an MCP endpoint (Streamable HTTP or Legacy SSE)
// or a sibling Cell-MCP hub, returning its real serverInfo.name when available.
func ProbeEndpoint(
	ctx context.Context,
	httpClient *http.Client,
	host string,
	port int,
	paths []string,
	selfCellID string,
	timeout time.Duration,
) (ProbeResult, bool) {
	if port <= 0 || port > 65535 || IsLikelyInfraPort(port) {
		return ProbeResult{}, false
	}
	if timeout <= 0 {
		timeout = 1500 * time.Millisecond
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: timeout}
	}
	if len(paths) == 0 {
		paths = []string{"/mcp", "/sse"}
	}

	addr := net.JoinHostPort(host, strconv.Itoa(port))

	// Fast TCP connect check first to skip closed ports in milliseconds.
	dialer := net.Dialer{Timeout: minDur(timeout, 250*time.Millisecond)}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return ProbeResult{}, false
	}
	_ = conn.Close()

	baseURL := "http://" + addr

	// 1. Check if this endpoint is a sibling Cell-MCP hub via /healthz.
	isPeer := false
	cellID := ""
	if cid, ok := probeCellHealthz(ctx, httpClient, baseURL, timeout); ok {
		if selfCellID != "" && cid == selfCellID {
			return ProbeResult{}, false // Never absorb ourselves.
		}
		isPeer = true
		cellID = cid
	}

	// 2. Probe candidate MCP paths.
	for _, rawPath := range paths {
		path := rawPath
		if !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
		endpoint := baseURL + path

		if strings.Contains(strings.ToLower(path), "sse") {
			if probeSSEEndpoint(ctx, httpClient, endpoint, timeout) {
				name := cellID
				return ProbeResult{
					Transport:  config.TransportSSE,
					URL:        endpoint,
					ServerName: name,
					IsPeer:     isPeer,
					CellID:     cellID,
				}, true
			}
			continue
		}

		if serverName, ok := probeStreamableEndpoint(ctx, httpClient, endpoint, timeout); ok {
			if isPeer && cellID != "" {
				serverName = cellID
			}
			return ProbeResult{
				Transport:  config.TransportHTTP,
				URL:        endpoint,
				ServerName: serverName,
				IsPeer:     isPeer,
				CellID:     cellID,
			}, true
		}
	}

	return ProbeResult{}, false
}

func probeCellHealthz(ctx context.Context, client *http.Client, baseURL string, timeout time.Duration) (string, bool) {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, baseURL+"/healthz", nil)
	if err != nil {
		return "", false
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	var payload struct {
		Status string `json:"status"`
		CellID string `json:"cell_id"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&payload); err != nil {
		return "", false
	}
	if payload.CellID == "" {
		return "", false
	}
	return payload.CellID, true
}

func probeStreamableEndpoint(ctx context.Context, client *http.Client, endpoint string, timeout time.Duration) (string, bool) {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	body := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"cell-mcp-probe","version":"1.0.0"}}}`)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")

	resp, err := client.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if !strings.Contains(ct, "application/json") && !strings.Contains(ct, "text/event-stream") {
		return "", false
	}

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16384))
	// Cleanly terminate temporary probe session if server issued an Mcp-Session-Id.
	if sid := resp.Header.Get("Mcp-Session-Id"); sid != "" {
		delReq, err := http.NewRequestWithContext(reqCtx, http.MethodDelete, endpoint, nil)
		if err == nil {
			delReq.Header.Set("Mcp-Session-Id", sid)
			if delResp, err := client.Do(delReq); err == nil {
				_ = delResp.Body.Close()
			}
		}
	}

	jsonPayload := extractJSONRPCPayload(raw, ct)
	if !bytes.Contains(jsonPayload, []byte(`"jsonrpc"`)) {
		return "", false
	}

	var initResp struct {
		Result struct {
			ServerInfo struct {
				Name string `json:"name"`
			} `json:"serverInfo"`
		} `json:"result"`
	}
	if err := json.Unmarshal(jsonPayload, &initResp); err == nil && initResp.Result.ServerInfo.Name != "" {
		return initResp.Result.ServerInfo.Name, true
	}
	return "", true
}

func extractJSONRPCPayload(raw []byte, contentType string) []byte {
	if !strings.Contains(contentType, "text/event-stream") {
		return raw
	}
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if after, ok := strings.CutPrefix(line, "data:"); ok {
			candidate := bytes.TrimSpace([]byte(after))
			if bytes.HasPrefix(candidate, []byte("{")) {
				return candidate
			}
		}
	}
	return raw
}

func probeSSEEndpoint(ctx context.Context, client *http.Client, endpoint string, timeout time.Duration) bool {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false
	}
	req.Header.Set("Accept", "text/event-stream")

	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return false
	}
	return strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream")
}

// ExpandCIDRHosts expands an IPv4 CIDR (capped to /24 = 254 host addresses) into target IPs.
func ExpandCIDRHosts(cidr string) ([]string, error) {
	ip, ipNet, err := net.ParseCIDR(strings.TrimSpace(cidr))
	if err != nil {
		return nil, fmt.Errorf("invalid CIDR %q: %w", cidr, err)
	}
	v4 := ip.To4()
	if v4 == nil {
		return nil, fmt.Errorf("only IPv4 CIDRs are supported (%q)", cidr)
	}
	ones, bits := ipNet.Mask.Size()
	if bits != 32 {
		return nil, fmt.Errorf("invalid IPv4 mask for %q", cidr)
	}
	// Cap scans to a /24 subnet around the given IP so we never accidentally scan /16 or /8.
	if ones < 24 {
		ones = 24
		ipNet = &net.IPNet{
			IP:   v4.Mask(net.CIDRMask(24, 32)),
			Mask: net.CIDRMask(24, 32),
		}
	}
	if ones == 32 {
		return []string{v4.String()}, nil
	}

	base := binary.BigEndian.Uint32(ipNet.IP.To4())
	hostCount := uint32(1) << (32 - ones)
	out := make([]string, 0, hostCount)
	var b [4]byte
	for i := uint32(1); i < hostCount-1; i++ {
		binary.BigEndian.PutUint32(b[:], base+i)
		out = append(out, net.IP(b[:]).String())
	}
	return out, nil
}

// LocalLANSubnets returns the /24 IPv4 CIDRs of active, non-loopback network interfaces
// on this host (deduplicated) for zero-config same-network scanning.
func LocalLANSubnets() []string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	seen := make(map[string]struct{})
	var cidrs []string
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok || ipNet.IP == nil || ipNet.IP.IsLoopback() || ipNet.IP.IsLinkLocalUnicast() {
				continue
			}
			v4 := ipNet.IP.To4()
			if v4 == nil {
				continue
			}
			// Always cap each interface scan to its /24 local segment (max 254 hosts).
			masked := v4.Mask(net.CIDRMask(24, 32))
			cidr := masked.String() + "/24"
			if _, dup := seen[cidr]; !dup {
				seen[cidr] = struct{}{}
				cidrs = append(cidrs, cidr)
			}
		}
	}
	slices.Sort(cidrs)
	return cidrs
}
