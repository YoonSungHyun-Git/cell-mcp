package discovery

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

// DockerPortMapping represents a published port on a Docker container.
type DockerPortMapping struct {
	IP          string `json:"IP"`
	PrivatePort int    `json:"PrivatePort"`
	PublicPort  int    `json:"PublicPort"`
	Type        string `json:"Type"`
}

// DockerContainer is the lightweight container metadata needed for MCP label discovery.
type DockerContainer struct {
	ID     string              `json:"Id"`
	Names  []string            `json:"Names"`
	Labels map[string]string   `json:"Labels"`
	Ports  []DockerPortMapping `json:"Ports"`
}

// ContainerLister abstracts listing running containers from Docker Engine or tests.
type ContainerLister interface {
	ListRunning(ctx context.Context) ([]DockerContainer, error)
}

// ContainerEventWatcher is optionally implemented by ContainerLister backends
// (such as DockerHTTPLister) to push real-time Docker container lifecycle events.
type ContainerEventWatcher interface {
	WatchEvents(ctx context.Context, onEvent func()) error
}

// DockerProvider scans running Docker containers carrying `{prefix}.enable=true` labels
// and automatically attaches/detaches their MCP HTTP/SSE endpoints.
//
// Supported container labels (default prefix: "cell.mcp"):
//   - cell.mcp.enable=true           (required)
//   - cell.mcp.name=<name>           (defaults to sanitized container name)
//   - cell.mcp.transport=http|sse    (defaults to "http")
//   - cell.mcp.port=<containerPort>  (selects published host port; optional if single port)
//   - cell.mcp.path=/mcp             (defaults to "/mcp" for http, "/sse" for sse)
//   - cell.mcp.host=127.0.0.1        (overrides target host IP)
//   - cell.mcp.auth_token=<token>    (sets Authorization: Bearer <token>)
//   - cell.mcp.is_peer=true          (marks container as a recursive Peer Cell)
type DockerProvider struct {
	cfg        config.DockerScanConfig
	lister     ContainerLister
	selfCellID string
	logger     *slog.Logger
}

// SetSelfCellID configures the local Cell ID so auto-probing never attaches to itself
// when cell-mcp itself runs inside a Docker container.
func (p *DockerProvider) SetSelfCellID(id string) *DockerProvider {
	p.selfCellID = id
	return p
}

// NewDockerProvider constructs a Docker label auto-discovery provider.
// If lister is nil, a default lightweight Docker Engine client is selected automatically.
func NewDockerProvider(cfg config.DockerScanConfig, lister ContainerLister, logger *slog.Logger) *DockerProvider {
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.LabelPrefix == "" {
		cfg.LabelPrefix = "cell.mcp"
	}
	if cfg.DefaultHost == "" {
		cfg.DefaultHost = "127.0.0.1"
	}
	if cfg.ScanInterval <= 0 {
		cfg.ScanInterval = 10 * time.Second
	}
	if lister == nil {
		lister = defaultDockerLister(cfg.Host)
	}
	return &DockerProvider{
		cfg:    cfg,
		lister: lister,
		logger: logger.With("provider", "docker"),
	}
}

func (p *DockerProvider) Name() string { return "docker" }

// Trust reports the trust level of servers this provider finds.
func (p *DockerProvider) Trust() config.TrustLevel { return config.TrustNetwork }

func (p *DockerProvider) Start(ctx context.Context) (<-chan Event, error) {
	ch := make(chan Event, 32)
	go p.loop(ctx, ch)
	return ch, nil
}

func (p *DockerProvider) loop(ctx context.Context, out chan<- Event) {
	defer close(out)

	state := make(map[string]config.ServerConfig)
	p.scanOnce(ctx, &state, out)

	triggerCh := make(chan struct{}, 1)
	if watcher, ok := p.lister.(ContainerEventWatcher); ok {
		go p.watchEventsLoop(ctx, watcher, triggerCh)
	}

	ticker := time.NewTicker(p.cfg.ScanInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-triggerCh:
			p.scanOnce(ctx, &state, out)
		case <-ticker.C:
			p.scanOnce(ctx, &state, out)
		}
	}
}

func (p *DockerProvider) watchEventsLoop(ctx context.Context, watcher ContainerEventWatcher, triggerCh chan<- struct{}) {
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		err := watcher.WatchEvents(ctx, func() {
			select {
			case triggerCh <- struct{}{}:
			default:
			}
		})
		if ctx.Err() != nil {
			return
		}
		p.logger.Debug("docker /events stream disconnected; falling back to periodic polling until reconnect", "err", err)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff *= 2
		if backoff > 15*time.Second {
			backoff = 15 * time.Second
		}
	}
}

func (p *DockerProvider) scanOnce(ctx context.Context, state *map[string]config.ServerConfig, out chan<- Event) {
	scanCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	containers, err := p.lister.ListRunning(scanCtx)
	if err != nil {
		p.logger.Debug("docker scan unavailable", "err", err)
		return
	}

	next := make(map[string]config.ServerConfig)
	for _, ctr := range containers {
		srv, ok := p.containerToServer(ctx, ctr)
		if !ok {
			continue
		}
		if err := config.ValidateServerConfig(srv); err != nil {
			p.logger.Warn("skipping invalid docker mcp container", "container", ctr.ID, "err", err)
			continue
		}
		next[srv.Name] = srv
	}

	events := diffServers(p.Name(), *state, next)
	if len(events) > 0 {
		p.logger.Info("docker container scan produced changes", "events", len(events))
	}
	*state = next

	for _, ev := range events {
		select {
		case <-ctx.Done():
			return
		case out <- ev:
		}
	}
}

func (p *DockerProvider) containerToServer(ctx context.Context, ctr DockerContainer) (config.ServerConfig, bool) {
	prefix := p.cfg.LabelPrefix + "."
	enableVal := strings.ToLower(strings.TrimSpace(ctr.Labels[prefix+"enable"]))

	// Explicit opt-out always wins.
	if enableVal == "false" || enableVal == "0" || enableVal == "no" {
		return config.ServerConfig{}, false
	}

	// Zero-label auto-probe mode: probe published TCP ports of running containers
	// automatically to detect MCP HTTP/SSE servers with zero manual labels required.
	if enableVal != "true" {
		if !p.cfg.ShouldAutoProbe() {
			return config.ServerConfig{}, false
		}
		return p.autoProbeContainer(ctx, ctr)
	}

	transport := config.TransportType(strings.ToLower(strings.TrimSpace(ctr.Labels[prefix+"transport"])))
	if transport == "" {
		transport = config.TransportHTTP
	}

	name := strings.TrimSpace(ctr.Labels[prefix+"name"])
	if name == "" && len(ctr.Names) > 0 {
		name = ctr.Names[0]
	}
	if name == "" && len(ctr.ID) >= 12 {
		name = "docker-" + ctr.ID[:12]
	}
	name = SanitizeServerName(name)

	// Optional stdio bridge inside running container via `docker exec -i <id> <command...>`.
	if transport == config.TransportStdio {
		execCmd := strings.Fields(strings.TrimSpace(ctr.Labels[prefix+"command"]))
		if len(execCmd) == 0 {
			return config.ServerConfig{}, false
		}
		cmdName, args := p.buildDockerExecCommand(ctr.ID, execCmd)
		return config.ServerConfig{
			Name:      name,
			Transport: config.TransportStdio,
			Command:   cmdName,
			Args:      args,
			Tags:      []string{"docker", "stdio"},
		}, true
	}

	if transport != config.TransportHTTP && transport != config.TransportSSE {
		return config.ServerConfig{}, false
	}

	endpointURL := strings.TrimSpace(ctr.Labels[prefix+"url"])
	if endpointURL == "" {
		host := strings.TrimSpace(ctr.Labels[prefix+"host"])
		port, mappedHost := resolveDockerPort(ctr.Ports, ctr.Labels[prefix+"port"])
		if port <= 0 {
			return config.ServerConfig{}, false
		}
		if host == "" {
			if mappedHost != "" && mappedHost != "0.0.0.0" && mappedHost != "::" {
				host = mappedHost
			} else {
				host = p.cfg.DefaultHost
			}
		}
		path := strings.TrimSpace(ctr.Labels[prefix+"path"])
		if path == "" {
			if transport == config.TransportSSE {
				path = "/sse"
			} else {
				path = "/mcp"
			}
		}
		if !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
		endpointURL = fmt.Sprintf("http://%s:%d%s", host, port, path)
	}

	headers := map[string]string{}
	if token := strings.TrimSpace(ctr.Labels[prefix+"auth_token"]); token != "" {
		headers["Authorization"] = "Bearer " + token
	}
	isPeer := strings.EqualFold(strings.TrimSpace(ctr.Labels[prefix+"is_peer"]), "true")

	return config.ServerConfig{
		Name:      name,
		Transport: transport,
		URL:       endpointURL,
		Headers:   headers,
		IsPeer:    isPeer,
		Tags:      []string{"docker"},
	}, true
}

func (p *DockerProvider) autoProbeContainer(ctx context.Context, ctr DockerContainer) (config.ServerConfig, bool) {
	seenPorts := make(map[int]bool)
	for _, pm := range ctr.Ports {
		if pm.PublicPort <= 0 || seenPorts[pm.PublicPort] || IsLikelyInfraPort(pm.PrivatePort) || IsLikelyInfraPort(pm.PublicPort) {
			continue
		}
		seenPorts[pm.PublicPort] = true

		host := p.cfg.DefaultHost
		if pm.IP != "" && pm.IP != "0.0.0.0" && pm.IP != "::" {
			host = pm.IP
		}

		res, ok := ProbeEndpoint(ctx, nil, host, pm.PublicPort, []string{"/mcp", "/sse"}, p.selfCellID, 1200*time.Millisecond)
		if !ok {
			continue
		}

		name := res.ServerName
		if name == "" && len(ctr.Names) > 0 {
			name = ctr.Names[0]
		}
		if name == "" && len(ctr.ID) >= 12 {
			name = "docker-" + ctr.ID[:12]
		}
		return config.ServerConfig{
			Name:      SanitizeServerName(name),
			Transport: res.Transport,
			URL:       res.URL,
			IsPeer:    res.IsPeer,
			Tags:      []string{"docker", "auto-probed"},
		}, true
	}
	return config.ServerConfig{}, false
}

func (p *DockerProvider) buildDockerExecCommand(containerID string, execCmd []string) (string, []string) {
	if strings.HasPrefix(p.cfg.Host, "wsl://") {
		distro := strings.TrimPrefix(p.cfg.Host, "wsl://")
		var args []string
		if distro != "" {
			args = append(args, "-d", distro)
		}
		args = append(args, "docker", "exec", "-i", containerID)
		args = append(args, execCmd...)
		return "wsl", args
	}
	args := append([]string{"exec", "-i", containerID}, execCmd...)
	return "docker", args
}

func resolveDockerPort(ports []DockerPortMapping, desiredLabel string) (publicPort int, hostIP string) {
	desired := 0
	if desiredLabel != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(desiredLabel)); err == nil {
			desired = n
		}
	}
	for _, pm := range ports {
		if pm.PublicPort <= 0 {
			continue
		}
		if desired == 0 || pm.PrivatePort == desired || pm.PublicPort == desired {
			return pm.PublicPort, pm.IP
		}
	}
	// If container exposes no mapped public port but a label explicitly specified a port
	// (e.g. host-network mode or container-to-container mesh), fall back to that port.
	if desired > 0 {
		return desired, ""
	}
	return 0, ""
}

// DockerHTTPLister queries the Docker Engine REST API over a Unix socket or HTTP/TCP endpoint.
type DockerHTTPLister struct {
	client  *http.Client
	baseURL string
}

// NewDockerHTTPLister creates a Docker Engine REST API lister against an HTTP/TCP base URL.
func NewDockerHTTPLister(baseURL string, client *http.Client) *DockerHTTPLister {
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	return &DockerHTTPLister{
		client:  client,
		baseURL: strings.TrimRight(baseURL, "/"),
	}
}

func (l *DockerHTTPLister) ListRunning(ctx context.Context) ([]DockerContainer, error) {
	filters := url.QueryEscape(`{"status":["running"]}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, l.baseURL+"/containers/json?filters="+filters, nil)
	if err != nil {
		return nil, err
	}
	resp, err := l.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("docker API returned status %d", resp.StatusCode)
	}
	var containers []DockerContainer
	if err := json.NewDecoder(resp.Body).Decode(&containers); err != nil {
		return nil, fmt.Errorf("decoding docker containers: %w", err)
	}
	return containers, nil
}

// WatchEvents subscribes to Docker Engine's streaming `/events` endpoint for container
// start/stop/die lifecycle transitions and invokes onEvent on each notification.
func (l *DockerHTTPLister) WatchEvents(ctx context.Context, onEvent func()) error {
	filters := url.QueryEscape(`{"type":["container"],"event":["start","stop","die"]}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, l.baseURL+"/events?filters="+filters, nil)
	if err != nil {
		return err
	}
	streamClient := &http.Client{
		Transport: l.client.Transport,
		Timeout:   0, // Persistent streaming endpoint; bounded by ctx cancellation.
	}
	resp, err := streamClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("docker /events returned status %d", resp.StatusCode)
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 8*1024), 256*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if onEvent != nil {
			onEvent()
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return fmt.Errorf("docker /events stream closed")
}

// DockerCLILister falls back to `docker ps --format json` (or `wsl docker ps` when WSLDistro is set).
type DockerCLILister struct {
	UseWSL    bool
	WSLDistro string
}

func (l DockerCLILister) ListRunning(ctx context.Context) ([]DockerContainer, error) {
	var cmd *exec.Cmd
	if l.UseWSL {
		var args []string
		if l.WSLDistro != "" {
			args = append(args, "-d", l.WSLDistro)
		}
		args = append(args, "docker", "ps", "--no-trunc", "--format", "{{json .}}")
		cmd = exec.CommandContext(ctx, "wsl", args...)
	} else {
		cmd = exec.CommandContext(ctx, "docker", "ps", "--no-trunc", "--format", "{{json .}}")
	}
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}

	var containers []DockerContainer
	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var row struct {
			ID     string `json:"ID"`
			Names  string `json:"Names"`
			Labels string `json:"Labels"`
			Ports  string `json:"Ports"`
		}
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			continue
		}
		containers = append(containers, DockerContainer{
			ID:     row.ID,
			Names:  strings.Split(row.Names, ","),
			Labels: parseDockerCLILabels(row.Labels),
			Ports:  parseDockerCLIPorts(row.Ports),
		})
	}
	return containers, nil
}

func parseDockerCLILabels(raw string) map[string]string {
	labels := make(map[string]string)
	for _, pair := range strings.Split(raw, ",") {
		k, v, ok := strings.Cut(pair, "=")
		if ok {
			labels[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return labels
}

func parseDockerCLIPorts(raw string) []DockerPortMapping {
	var out []DockerPortMapping
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		left, right, ok := strings.Cut(entry, "->")
		if !ok {
			continue
		}
		leftTrim := strings.TrimSpace(left)
		// Normalize legacy Docker IPv6 output ":::8080" into "[::]:8080".
		if strings.HasPrefix(leftTrim, ":::") {
			leftTrim = "[::]:" + strings.TrimPrefix(leftTrim, ":::")
		}
		host, pubStr, err := net.SplitHostPort(leftTrim)
		if err != nil {
			continue
		}
		pubPort, err := strconv.Atoi(pubStr)
		if err != nil {
			continue
		}
		privStr, _, _ := strings.Cut(strings.TrimSpace(right), "/")
		privPort, _ := strconv.Atoi(privStr)
		out = append(out, DockerPortMapping{
			IP:          host,
			PublicPort:  pubPort,
			PrivatePort: privPort,
			Type:        "tcp",
		})
	}
	return out
}

func defaultDockerLister(configuredHost string) ContainerLister {
	host := strings.TrimSpace(configuredHost)
	if host == "" {
		host = strings.TrimSpace(os.Getenv("DOCKER_HOST"))
	}

	if strings.HasPrefix(host, "http://") || strings.HasPrefix(host, "https://") {
		return NewDockerHTTPLister(host, nil)
	}
	if strings.HasPrefix(host, "tcp://") {
		return NewDockerHTTPLister("http://"+strings.TrimPrefix(host, "tcp://"), nil)
	}
	if strings.HasPrefix(host, "wsl://") {
		return DockerCLILister{
			UseWSL:    true,
			WSLDistro: strings.TrimPrefix(host, "wsl://"),
		}
	}
	if strings.HasPrefix(host, "unix://") {
		sock := strings.TrimPrefix(host, "unix://")
		return newUnixDockerLister(sock)
	}

	if runtime.GOOS != "windows" {
		if _, err := os.Stat("/var/run/docker.sock"); err == nil {
			return newUnixDockerLister("/var/run/docker.sock")
		}
	}
	return DockerCLILister{}
}

func newUnixDockerLister(socketPath string) *DockerHTTPLister {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socketPath)
		},
	}
	return NewDockerHTTPLister("http://docker", &http.Client{
		Transport: tr,
		Timeout:   5 * time.Second,
	})
}
