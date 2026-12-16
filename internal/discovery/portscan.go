package discovery

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

// PortScanProvider probes configured hosts, CIDR subnets, or auto-detected local LAN /24
// segments to automatically absorb running MCP HTTP/SSE servers and sibling Cell-MCP hubs.
type PortScanProvider struct {
	cfg        config.PortScanConfig
	selfCellID string
	selfAddr   string
	logger     *slog.Logger

	// minFastInterval floors the localhost/explicit-host rescan interval (default 500ms;
	// tests lower it so a removal is noticed without waiting half a second).
	minFastInterval time.Duration
}

// NewPortScanProvider creates a localhost & same-network LAN auto-discovery provider.
func NewPortScanProvider(cfg config.PortScanConfig, selfCellID, selfAddr string, logger *slog.Logger) *PortScanProvider {
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.Host == "" && len(cfg.Hosts) == 0 && len(cfg.CIDRs) == 0 && !cfg.AutoLAN {
		cfg.Host = "127.0.0.1"
	}
	if len(cfg.Paths) == 0 {
		cfg.Paths = []string{"/mcp", "/sse"}
	}
	if cfg.ScanInterval <= 0 {
		cfg.ScanInterval = 15 * time.Second
	}
	if cfg.ProbeTimeout <= 0 {
		cfg.ProbeTimeout = 1500 * time.Millisecond
	}
	return &PortScanProvider{
		cfg:        cfg,
		selfCellID: selfCellID,
		selfAddr:   selfAddr,
		logger:     logger.With("provider", "portscan"),

		minFastInterval: 500 * time.Millisecond,
	}
}

func (p *PortScanProvider) Name() string { return "portscan" }

// Trust reports the trust level of servers this provider finds.
func (p *PortScanProvider) Trust() config.TrustLevel { return config.TrustNetwork }

func (p *PortScanProvider) Start(ctx context.Context) (<-chan Event, error) {
	portSpecs := p.cfg.Ports
	if len(portSpecs) == 0 && p.cfg.AutoLAN {
		portSpecs = config.DefaultMCPScanPorts()
	}
	ports, err := ParsePortSpecs(portSpecs)
	if err != nil {
		return nil, fmt.Errorf("parsing port_scan ports: %w", err)
	}
	ch := make(chan Event, 64)
	go p.loop(ctx, ports, ch)
	return ch, nil
}

func (p *PortScanProvider) loop(ctx context.Context, ports []int, out chan<- Event) {
	defer close(out)
	if len(ports) == 0 {
		return
	}

	// Separate fast local/explicit host scans from slower /24 LAN CIDR sweeps so
	// localhost & WSL/Docker ports are discovered within ~3s without waiting for
	// hundreds of LAN IPs to time out.
	var (
		stateMu  sync.Mutex
		localRes = make(map[string]discoveredEndpoint)
		lanRes   = make(map[string]discoveredEndpoint)
		emitted  = make(map[string]config.ServerConfig)
	)

	publish := func() {
		stateMu.Lock()
		merged := make([]discoveredEndpoint, 0, len(localRes)+len(lanRes))
		seenAddr := make(map[string]bool)
		for key, ep := range localRes {
			seenAddr[key] = true
			merged = append(merged, ep)
		}
		for key, ep := range lanRes {
			if !seenAddr[key] {
				merged = append(merged, ep)
			}
		}
		next := buildNamedServerMap(merged)
		events := diffServers(p.Name(), emitted, next)
		emitted = next
		stateMu.Unlock()

		if len(events) > 0 {
			p.logger.Info("network scan produced changes", "events", len(events))
		}
		for _, ev := range events {
			select {
			case <-ctx.Done():
				return
			case out <- ev:
			}
		}
	}

	fastHosts, lanHosts := p.splitTargetHosts()
	fastInterval := minDur(p.cfg.ScanInterval, 3*time.Second)
	if fastInterval < p.minFastInterval {
		fastInterval = p.minFastInterval
	}

	// Run LAN CIDR sweeps in an independent background loop so they never stall localhost scans.
	var wg sync.WaitGroup
	if len(lanHosts) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			lanTicker := time.NewTicker(p.cfg.ScanInterval)
			defer lanTicker.Stop()
			for {
				found := p.probeHosts(ctx, lanHosts, ports)
				stateMu.Lock()
				lanRes = found
				stateMu.Unlock()
				publish()

				select {
				case <-ctx.Done():
					return
				case <-lanTicker.C:
				}
			}
		}()
	}

	// Fast localhost / explicit host loop.
	if len(fastHosts) > 0 {
		fastTicker := time.NewTicker(fastInterval)
		defer fastTicker.Stop()
		for {
			found := p.probeHosts(ctx, fastHosts, ports)
			stateMu.Lock()
			localRes = found
			stateMu.Unlock()
			publish()

			select {
			case <-ctx.Done():
				wg.Wait()
				return
			case <-fastTicker.C:
			}
		}
	}

	wg.Wait()
}

func (p *PortScanProvider) splitTargetHosts() (fastHosts, lanHosts []string) {
	seenFast := make(map[string]struct{})
	addFast := func(h string) {
		h = strings.TrimSpace(h)
		if h == "" {
			return
		}
		if _, dup := seenFast[h]; !dup {
			seenFast[h] = struct{}{}
			fastHosts = append(fastHosts, h)
		}
	}

	if p.cfg.Host != "" {
		addFast(p.cfg.Host)
	}
	for _, h := range p.cfg.Hosts {
		addFast(h)
	}
	if p.cfg.AutoLAN {
		addFast("127.0.0.1")
	}

	cidrs := slices.Clone(p.cfg.CIDRs)
	if p.cfg.AutoLAN {
		cidrs = append(cidrs, LocalLANSubnets()...)
	}
	seenLAN := make(map[string]struct{})
	for _, cidr := range cidrs {
		expanded, err := ExpandCIDRHosts(cidr)
		if err != nil {
			p.logger.Warn("skipping invalid CIDR in port_scan", "cidr", cidr, "err", err)
			continue
		}
		for _, ip := range expanded {
			if _, inFast := seenFast[ip]; inFast {
				continue
			}
			if _, dup := seenLAN[ip]; !dup {
				seenLAN[ip] = struct{}{}
				lanHosts = append(lanHosts, ip)
			}
		}
	}
	return fastHosts, lanHosts
}

func (p *PortScanProvider) probeHosts(ctx context.Context, hosts []string, ports []int) map[string]discoveredEndpoint {
	out := make(map[string]discoveredEndpoint)
	if len(hosts) == 0 {
		return out
	}
	selfPort := extractPort(p.selfAddr)
	selfLocalIPs := localInterfaceIPSet()

	type target struct {
		host string
		port int
	}

	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		sem = make(chan struct{}, 64)
	)

	for _, host := range hosts {
		for _, port := range ports {
			if selfPort > 0 && port == selfPort && (host == "127.0.0.1" || host == "localhost" || selfLocalIPs[host]) {
				continue
			}
			if ctx.Err() != nil {
				break
			}
			wg.Add(1)
			sem <- struct{}{}
			go func(t target) {
				defer wg.Done()
				defer func() { <-sem }()

				res, ok := ProbeEndpoint(ctx, nil, t.host, t.port, p.cfg.Paths, p.selfCellID, p.cfg.ProbeTimeout)
				if !ok {
					return
				}
				key := net.JoinHostPort(t.host, strconv.Itoa(t.port))
				mu.Lock()
				out[key] = discoveredEndpoint{
					host: t.host,
					port: t.port,
					res:  res,
				}
				mu.Unlock()
			}(target{host: host, port: port})
		}
	}
	wg.Wait()
	return out
}

func buildNamedServerMap(found []discoveredEndpoint) map[string]config.ServerConfig {
	// Deterministically name discovered servers using their real MCP serverInfo.name
	// (disambiguating with host/port if multiple instances share the same name).
	slices.SortFunc(found, func(a, b discoveredEndpoint) int {
		if c := strings.Compare(a.host, b.host); c != 0 {
			return c
		}
		return a.port - b.port
	})

	nameCounts := make(map[string]int, len(found))
	baseNames := make([]string, len(found))
	for i, item := range found {
		base := item.res.ServerName
		if base == "" {
			if item.host == "127.0.0.1" || item.host == "localhost" {
				base = fmt.Sprintf("port-%d", item.port)
			} else {
				base = fmt.Sprintf("lan-%s-%d", strings.ReplaceAll(item.host, ".", "-"), item.port)
			}
		}
		base = SanitizeServerName(base)
		baseNames[i] = base
		nameCounts[base]++
	}

	next := make(map[string]config.ServerConfig, len(found))
	for i, item := range found {
		name := baseNames[i]
		if nameCounts[name] > 1 {
			name = SanitizeServerName(fmt.Sprintf("%s-%d", name, item.port))
			if _, dup := next[name]; dup {
				name = SanitizeServerName(fmt.Sprintf("%s-%s-%d", baseNames[i], strings.ReplaceAll(item.host, ".", "-"), item.port))
			}
		}

		tags := []string{"portscan"}
		if item.host != "127.0.0.1" && item.host != "localhost" {
			tags = append(tags, "lan")
		}
		if item.res.IsPeer {
			tags = append(tags, "peer")
		}

		next[name] = config.ServerConfig{
			Name:      name,
			Transport: item.res.Transport,
			URL:       item.res.URL,
			IsPeer:    item.res.IsPeer,
			Tags:      tags,
		}
	}
	return next
}

type discoveredEndpoint struct {
	host string
	port int
	res  ProbeResult
}

func localInterfaceIPSet() map[string]bool {
	set := map[string]bool{"127.0.0.1": true, "::1": true}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return set
	}
	for _, a := range addrs {
		if ipNet, ok := a.(*net.IPNet); ok && ipNet.IP != nil {
			set[ipNet.IP.String()] = true
		}
	}
	return set
}

// ParsePortSpecs expands port specifications like ["8081-8085", "18081"] into deduplicated port numbers.
func ParsePortSpecs(specs []string) ([]int, error) {
	seen := make(map[int]struct{})
	var out []int
	add := func(port int) error {
		if port < 1 || port > 65535 {
			return fmt.Errorf("port %d out of range [1, 65535]", port)
		}
		if _, ok := seen[port]; !ok {
			seen[port] = struct{}{}
			out = append(out, port)
		}
		return nil
	}

	for _, raw := range specs {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if startStr, endStr, isRange := strings.Cut(s, "-"); isRange {
			start, err := strconv.Atoi(strings.TrimSpace(startStr))
			if err != nil {
				return nil, fmt.Errorf("invalid port range %q: %w", raw, err)
			}
			end, err := strconv.Atoi(strings.TrimSpace(endStr))
			if err != nil {
				return nil, fmt.Errorf("invalid port range %q: %w", raw, err)
			}
			if end < start {
				return nil, fmt.Errorf("invalid port range %q: end < start", raw)
			}
			if end-start > 1024 {
				return nil, fmt.Errorf("port range %q exceeds maximum span of 1024 ports", raw)
			}
			for port := start; port <= end; port++ {
				if err := add(port); err != nil {
					return nil, err
				}
			}
			continue
		}

		port, err := strconv.Atoi(s)
		if err != nil {
			return nil, fmt.Errorf("invalid port %q: %w", raw, err)
		}
		if err := add(port); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func extractPort(addr string) int {
	_, portStr, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return 0
	}
	p, err := strconv.Atoi(portStr)
	if err != nil {
		return 0
	}
	return p
}

func minDur(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}
