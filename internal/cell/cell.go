package cell

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/dataplane"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/discovery"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/membrane"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/mesh"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/protocol"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/registry"
)

// MeshStatus summarizes the Cell's P2P mesh membership and peering state.
type MeshStatus struct {
	Enabled     bool            `json:"enabled"`
	Cluster     string          `json:"cluster"`
	Role        config.MeshRole `json:"role"`
	MDNSEnabled bool            `json:"mdns_enabled"`
	MaxHops     int             `json:"max_hops"`
	PeerCount   int             `json:"peer_count"`
}

// StatusSnapshot describes the live health and capabilities of a Cell node.
// AccessStatus summarizes who can reach the gateway and which tools policy hides.
// It never includes the auth token itself.
type AccessStatus struct {
	Address                     string   `json:"address"`
	Loopback                    bool     `json:"loopback"`
	TokenRequired               bool     `json:"token_required"`
	AllowUnauthenticatedControl bool     `json:"allow_unauthenticated_control,omitempty"`
	AllowedHosts                []string `json:"allowed_hosts,omitempty"`
	AllowedOrigins              []string `json:"allowed_origins,omitempty"`
	PolicyAllow                 []string `json:"policy_allow,omitempty"`
	PolicyDeny                  []string `json:"policy_deny,omitempty"`
	PolicyReadOnly              bool     `json:"policy_read_only"`
	PolicyMinTrust              string   `json:"policy_min_trust,omitempty"`
	PolicyApprovedServers       []string `json:"policy_approved_servers,omitempty"`
	HiddenByPolicy              int      `json:"hidden_by_policy"`
	MetaThreshold               int      `json:"meta_threshold"`
}

type StatusSnapshot struct {
	CellID               string             `json:"cell_id"`
	CellName             string             `json:"cell_name"`
	Version              string             `json:"version"`
	UptimeSeconds        int64              `json:"uptime_seconds"`
	RoutingMode          config.RoutingMode `json:"routing_mode"`
	EffectiveRoutingMode config.RoutingMode `json:"effective_routing_mode"`
	TotalTools           int                `json:"total_tools"`
	ExposedTools         int                `json:"exposed_tools"`
	ClientTools          int                `json:"client_tools"` // tools/list size seen by MCP clients, gateway tools included
	TotalResources       int                `json:"total_resources"`
	TotalPrompts         int                `json:"total_prompts"`
	DataPlane            dataplane.Stats    `json:"dataplane"`
	Metrics              MetricsSnapshot    `json:"metrics"`
	Mesh                 MeshStatus         `json:"mesh"`
	Access               AccessStatus       `json:"access"`
	Organelles           []OrganelleStatus  `json:"organelles"`
}

// Option customizes Cell construction (useful for tests and Phase 2-4 extensions).
type Option func(*Cell)

// WithLogger sets a structured logger for the Cell and all its organelles.
func WithLogger(logger *slog.Logger) Option {
	return func(c *Cell) {
		if logger != nil {
			c.logger = logger
		}
	}
}

// WithTransportFactory overrides how downstream MCP transports are instantiated.
func WithTransportFactory(factory TransportFactory) Option {
	return func(c *Cell) {
		if factory != nil {
			c.transportFactory = factory
		}
	}
}

// WithDiscoveryProviders registers additional Phase 2/4 auto-discovery providers.
func WithDiscoveryProviders(providers ...discovery.Provider) Option {
	return func(c *Cell) {
		c.providers = append(c.providers, providers...)
	}
}

// WithConfigPath provides the backing configuration file path so WatchConfig
// can activate FileWatchProvider for live config hot-reloading.
func WithConfigPath(path string) Option {
	return func(c *Cell) {
		c.configPath = path
	}
}

// WithMDNSBus injects an in-memory mDNS packet bus for deterministic P2P mesh testing.
func WithMDNSBus(bus *mesh.MemoryBus) Option {
	return func(c *Cell) {
		c.mdnsBus = bus
	}
}

// Cell is the core autonomous MCP hub node. It exposes one unified MCP server upstream
// while dynamically supervising, merging, and isolating many downstream MCP organelles.
type Cell struct {
	cfg              *config.CellConfig
	configPath       string
	logger           *slog.Logger
	server           *mcp.Server
	reg              *registry.Registry
	dataPlane        *dataplane.Store
	sessionOwners    sessionOwners
	metrics          *toolMetrics
	history          *metricsHistory
	events           *eventLog
	errWatch         errorWatch
	policy           *toolPolicy
	embedder         registry.Embedder
	transportFactory TransportFactory
	mdnsBus          *mesh.MemoryBus
	pushProvider     *discovery.PushProvider
	providers        []discovery.Provider
	startedAt        time.Time

	// nameLocks serializes attach and detach per server name (name -> *sync.Mutex), so two
	// discovery sources racing on one name cannot both start an organelle for it.
	nameLocks sync.Map

	mu         sync.RWMutex
	organelles map[string]*Organelle
	announcer  *mesh.Announcer

	// Tool exposure reconciliation state (Phase 3 adaptive/semantic routing).
	exposureMu           sync.Mutex
	exposedTools         map[string]*mcp.Tool
	boundTools           []string
	alwaysMetaRegistered bool
	metaToolsActive      bool
	effectiveRoutingMode config.RoutingMode

	runCtx    context.Context
	runCancel context.CancelFunc
	wg        sync.WaitGroup
}

// New constructs a new Cell node from a validated CellConfig.
func New(cfg *config.CellConfig, opts ...Option) (*Cell, error) {
	if cfg == nil {
		cfg = config.Default()
	}
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if err := cfg.ValidateExposure(); err != nil {
		return nil, err
	}
	if cfg.Cell.Version == "" {
		cfg.Cell.Version = "dev"
	}

	c := &Cell{
		cfg:              cfg,
		logger:           slog.Default(),
		transportFactory: membrane.BuildDownstreamTransport,
		organelles:       make(map[string]*Organelle),
		exposedTools:     make(map[string]*mcp.Tool),
		metrics:          newToolMetrics(),
		history:          newMetricsHistory(defaultHistoryInterval, defaultHistoryCapacity),
		events:           newEventLog(defaultEventCapacity),
		policy:           newToolPolicy(cfg.Policy),
		startedAt:        time.Now(),
	}
	for _, opt := range opts {
		opt(c)
	}
	c.reg = registry.New(registry.NewSemanticRouter(cfg.Routing.Mode, c.embedder))
	c.policy.trustOf = c.serverTrust
	c.dataPlane = dataplane.NewStore(dataplane.StoreConfig{
		Enabled:         cfg.DataPlane.IsEnabled(),
		ThresholdBytes:  cfg.DataPlane.ThresholdBytes,
		MaxMemoryBytes:  int64(cfg.DataPlane.MaxMemoryMB) << 20,
		DiskSpillBytes:  cfg.DataPlane.DiskSpillMB << 20,
		MaxDiskBytes:    int64(cfg.DataPlane.MaxDiskMB) << 20,
		SpillDir:        cfg.DataPlane.SpillDir,
		DefaultTTL:      cfg.DataPlane.TTL,
		ReapInterval:    time.Minute,
		MaxResolveBytes: int64(cfg.DataPlane.MaxResolveMB) << 20,
	})
	c.logger = c.logger.With("cell_id", cfg.Cell.ID, "cell_name", cfg.Cell.Name)

	// Advertise tools/resources/prompts with listChanged=true from startup so upstream
	// clients immediately subscribe to hot-reloaded capability changes.
	c.server = mcp.NewServer(
		&mcp.Implementation{
			Name:    cfg.Cell.Name,
			Version: cfg.Cell.Version,
		},
		&mcp.ServerOptions{
			Logger: c.logger,
			Instructions: fmt.Sprintf(
				"Cell-MCP Hub (%s). Downstream tools are namespaced as {server}__tool_name.",
				cfg.Cell.ID,
			),
			Capabilities: &mcp.ServerCapabilities{
				Tools:     &mcp.ToolCapabilities{ListChanged: true},
				Resources: &mcp.ResourceCapabilities{ListChanged: true},
				Prompts:   &mcp.PromptCapabilities{ListChanged: true},
			},
		},
	)

	if cfg.Cell.ShouldExposeCellTools() {
		c.registerBuiltinTools()
	}
	if cfg.DataPlane.IsEnabled() {
		c.registerDataPlaneTools()
	}
	// Initialize upstream tool surface (registers meta-tools immediately in meta/semantic modes).
	c.reconcileExposedTools()

	// Build default sensory organ providers based on configuration.
	var builtinProviders []discovery.Provider
	if cfg.Discovery.WatchConfig && c.configPath != "" {
		builtinProviders = append(builtinProviders, discovery.NewFileWatchProvider(c.configPath, c.logger))
	} else {
		builtinProviders = append(builtinProviders, discovery.NewStaticProvider(cfg.Servers))
	}
	if len(cfg.Discovery.PluginDirs) > 0 {
		builtinProviders = append(builtinProviders, discovery.NewPluginDirProvider(cfg.Discovery.PluginDirs, c.logger))
	}
	if len(cfg.Discovery.ImportMCPJSON) > 0 {
		builtinProviders = append(builtinProviders, discovery.NewMCPJSONProvider(cfg.Discovery.ImportMCPJSON, c.logger))
	}
	if cfg.Discovery.Docker.Enabled {
		builtinProviders = append(builtinProviders, discovery.NewDockerProvider(cfg.Discovery.Docker, nil, c.logger).SetSelfCellID(cfg.Cell.ID))
	}
	if cfg.Discovery.PortScan.Enabled && (len(cfg.Discovery.PortScan.Ports) > 0 || cfg.Discovery.PortScan.AutoLAN) {
		builtinProviders = append(builtinProviders, discovery.NewPortScanProvider(
			cfg.Discovery.PortScan,
			cfg.Cell.ID,
			cfg.Upstream.Address,
			c.logger,
		))
	}
	// Always attach the active PushProvider so servers on the network can self-register via POST /api/v1/register.
	c.pushProvider = discovery.NewPushProvider(c.logger)
	builtinProviders = append(builtinProviders, c.pushProvider)
	if cfg.Mesh.Enabled && len(cfg.Mesh.Peers) > 0 {
		peerServers := make([]config.ServerConfig, 0, len(cfg.Mesh.Peers))
		for _, peer := range cfg.Mesh.Peers {
			peerServers = append(peerServers, peer.ToServerConfig(cfg.Mesh.AuthToken))
		}
		builtinProviders = append(builtinProviders, discovery.NewStaticProvider(peerServers))
	}
	if cfg.Mesh.Enabled && cfg.Mesh.MDNS.Enabled {
		var mdnsTransport mesh.PacketTransport
		if c.mdnsBus != nil {
			mdnsTransport = c.mdnsBus.Attach()
		}
		builtinProviders = append(builtinProviders, discovery.NewMDNSProvider(
			cfg.Cell.ID,
			cfg.Mesh,
			mdnsTransport,
			c.logger,
		))
	}
	c.providers = append(builtinProviders, c.providers...)

	return c, nil
}

// Server returns the underlying upstream *mcp.Server (handy for custom transports or tests).
func (c *Cell) Server() *mcp.Server { return c.server }

// Registry returns the Cell's metabolic capability registry.
func (c *Cell) Registry() *registry.Registry { return c.reg }

// Start begins all discovery providers and downstream organelle supervisors.
// It is non-blocking; call Serve(ctx) to serve the upstream transport, and Shutdown() to stop.
func (c *Cell) Start(ctx context.Context) error {
	c.mu.Lock()
	if c.runCancel != nil {
		c.mu.Unlock()
		return fmt.Errorf("cell %s already started", c.cfg.Cell.ID)
	}
	c.runCtx, c.runCancel = context.WithCancel(ctx)
	runCtx := c.runCtx
	providers := slices.Clone(c.providers)
	c.mu.Unlock()

	for _, p := range providers {
		evCh, err := p.Start(runCtx)
		if err != nil {
			c.Shutdown()
			return fmt.Errorf("starting discovery provider %q: %w", p.Name(), err)
		}
		trust := config.TrustForSource(p.Name())
		if tp, ok := p.(discovery.Trusted); ok {
			trust = tp.Trust()
		}
		c.wg.Add(1)
		go func(trust config.TrustLevel, ch <-chan discovery.Event) {
			defer c.wg.Done()
			for {
				select {
				case <-runCtx.Done():
					return
				case ev, ok := <-ch:
					if !ok {
						return
					}
					// The provider's level always wins over anything carried in the event.
					ev.Server.Trust = trust
					c.handleDiscoveryEvent(ev)
				}
			}
		}(trust, evCh)
	}

	c.wg.Add(1)
	go c.runHistorySampler(runCtx)

	c.logger.Info("cell core started",
		"providers", len(providers),
		"configured_servers", len(c.cfg.Servers),
	)
	return nil
}

// WaitInitialSync waits up to timeout for all currently enabled configured organelles to
// reach StateHealthy (or until ctx is cancelled). Failures do not abort startup because
// homeostasis continues healing unhealthy organelles in the background.
func (c *Cell) WaitInitialSync(ctx context.Context, timeout time.Duration) {
	expected := 0
	for _, s := range c.cfg.Servers {
		if s.IsEnabled() {
			expected++
		}
	}
	if expected == 0 {
		return
	}

	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	for {
		healthy := 0
		c.mu.RLock()
		for _, org := range c.organelles {
			if org.Status().State == StateHealthy {
				healthy++
			}
		}
		c.mu.RUnlock()
		if healthy >= expected {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-deadline.C:
			c.logger.Info("proceeding with upstream startup while remaining organelles heal in background",
				"healthy", healthy,
				"expected", expected,
			)
			return
		case <-ticker.C:
		}
	}
}

// AnnouncePeer starts the mDNS beacon announcer advertising this Cell at boundAddr
// (e.g. "127.0.0.1:8080"). Safe to call when running behind a custom HTTP listener/httptest.
func (c *Cell) AnnouncePeer(ctx context.Context, boundAddr string) error {
	if !c.cfg.Mesh.Enabled || !c.cfg.Mesh.MDNS.Enabled {
		return nil
	}
	if c.cfg.Upstream.Transport == config.TransportStdio {
		return nil
	}

	host, port, err := mesh.ResolveHostPort(boundAddr, c.cfg.Mesh.MDNS.AdvertiseHost)
	if err != nil {
		return fmt.Errorf("resolving mDNS announce address %q: %w", boundAddr, err)
	}

	var tr mesh.PacketTransport
	if c.mdnsBus != nil {
		tr = c.mdnsBus.Attach()
	} else {
		tr, err = mesh.OpenUDPMulticast(c.cfg.Mesh.MDNS.MulticastAddr)
		if err != nil {
			c.logger.Warn("mDNS announcer unavailable on UDP multicast", "err", err)
			return nil
		}
	}

	ann := mesh.PeerAnnouncement{
		CellID:    c.cfg.Cell.ID,
		CellName:  c.cfg.Cell.Name,
		Cluster:   c.cfg.Mesh.Cluster,
		Role:      string(c.cfg.Mesh.Role),
		Transport: string(c.cfg.Upstream.Transport),
		Host:      host,
		Port:      port,
		Endpoint:  c.cfg.Upstream.Endpoint,
		Version:   c.cfg.Cell.Version,
	}

	announcer := mesh.NewAnnouncer(ann, c.cfg.Mesh.AuthToken, c.cfg.Mesh.MDNS.AnnounceInterval, tr, c.logger)
	if err := announcer.Start(ctx); err != nil {
		return err
	}

	c.mu.Lock()
	old := c.announcer
	c.announcer = announcer
	c.mu.Unlock()
	if old != nil {
		old.Stop()
	}
	return nil
}

// RegisterServer dynamically registers (or refreshes heartbeat TTL for) an MCP server via the PushProvider.
func (c *Cell) RegisterServer(srv config.ServerConfig, ttl time.Duration) error {
	if c.pushProvider == nil {
		return fmt.Errorf("push registration provider not initialized")
	}
	// Reject synchronously so API callers see the conflict instead of a silent no-op.
	if org := c.getOrganelle(srv.Name); org != nil && org.source != c.pushProvider.Name() {
		return fmt.Errorf("%w: server name %q is already provided by source %q", membrane.ErrConflict, srv.Name, org.source)
	}
	if err := c.pushProvider.Register(srv, ttl); err != nil {
		if errors.Is(err, discovery.ErrBusy) {
			return fmt.Errorf("%w: %v", membrane.ErrUnavailable, err)
		}
		return err
	}
	return nil
}

// UnregisterServer detaches a server previously registered via API (or any attached server by name).
func (c *Cell) UnregisterServer(name string) error {
	if c.pushProvider != nil {
		err := c.pushProvider.Unregister(name)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, discovery.ErrBusy):
			return fmt.Errorf("%w: %v", membrane.ErrUnavailable, err)
		}
	}
	return c.DetachServer(name)
}

// RetryServer skips the remaining reconnect backoff of a server that is waiting to
// reconnect, or restarts a server that stopped after health.restart.max_retries.
// It returns ErrNotWaiting when the server is connected or connecting.
func (c *Cell) RetryServer(name string) error {
	org := c.getOrganelle(name)
	if org == nil {
		return fmt.Errorf("server %q not found", name)
	}
	if org.Exhausted() {
		// The supervisor gave up after max_retries: start a fresh organelle with the same
		// config and source, which gets a full set of retries again.
		c.logger.Info("restarting downstream server stopped after max retries", "server", name)
		return c.attachServerWithSource(org.cfg, org.source)
	}
	if !org.RetryNow() {
		return membrane.ErrNotWaiting
	}
	return nil
}

func toolTitle(t *mcp.Tool) string {
	if t.Annotations != nil && t.Annotations.Title != "" {
		return t.Annotations.Title
	}
	return t.Title
}

// SearchToolsSnapshot returns a JSON-serializable tool search result for the gateway UI/REST API.
// An exact Name returns only that tool; an empty Query lists every tool by name.
func (c *Cell) SearchToolsSnapshot(ctx context.Context, q membrane.ToolQuery) any {
	var ranked []registry.ScoredTool
	switch {
	case q.Name != "":
		if entry, ok := c.reg.LookupTool(q.Name); ok {
			ranked = []registry.ScoredTool{{Entry: entry}}
		}
	case strings.TrimSpace(q.Query) == "":
		for i, e := range c.reg.AllTools() { // sorted by name
			if q.Limit > 0 && i >= q.Limit {
				break
			}
			ranked = append(ranked, registry.ScoredTool{Entry: e})
		}
	default:
		ranked = c.reg.RankTools(ctx, q.Query, "", q.Limit)
	}
	type item struct {
		Name        string  `json:"name"`
		Server      string  `json:"server"`
		Description string  `json:"description"`
		Score       float64 `json:"score"`
		InputSchema any     `json:"input_schema,omitempty"`
		ReadOnly    bool    `json:"read_only"`
		Title       string  `json:"title,omitempty"`
	}
	out := make([]item, 0, len(ranked))
	for _, r := range ranked {
		if !c.policy.Allowed(r.Entry.QualifiedName, r.Entry.Tool) {
			continue
		}
		out = append(out, item{
			Name:        r.Entry.QualifiedName,
			Server:      r.Entry.ServerName,
			Description: r.Entry.Tool.Description,
			Score:       r.Score,
			InputSchema: schemaIf(q.Schema, r.Entry.Tool.InputSchema),
			ReadOnly:    r.Entry.Tool.Annotations != nil && r.Entry.Tool.Annotations.ReadOnlyHint,
			Title:       toolTitle(r.Entry.Tool),
		})
	}
	return map[string]any{"tools": out}
}

func schemaIf(want bool, schema any) any {
	if !want {
		return nil
	}
	return schema
}

// RecentErrors lists recent failed tool calls, newest first.
func (c *Cell) RecentErrors(server, tool string, limit int) any {
	return c.metrics.RecentErrors(server, tool, limit)
}

// InvokeTool executes any merged downstream tool by its qualified name through the Cell's homeostasis layer.
func (c *Cell) InvokeTool(ctx context.Context, qualifiedName string, args json.RawMessage) (*mcp.CallToolResult, error) {
	return c.routeToolCall(ctx, qualifiedName, &mcp.CallToolRequest{
		Params: &mcp.CallToolParamsRaw{
			Name:      qualifiedName,
			Arguments: args,
		},
	})
}

// UpstreamOptions builds the full membrane.UpstreamOptions wired to this Cell's control plane.
func (c *Cell) UpstreamOptions(ctx context.Context) membrane.UpstreamOptions {
	upCfg := c.cfg.Upstream
	if c.cfg.Mesh.Enabled {
		upCfg.PeerToken = c.cfg.Mesh.AuthToken
	}
	return membrane.UpstreamOptions{
		Config:          upCfg,
		CellID:          c.cfg.Cell.ID,
		MaxHops:         c.cfg.Mesh.MaxHops,
		Server:          c.server,
		StatusFunc:      func() any { return c.Status() },
		HistoryFunc:     func(window time.Duration) any { return c.MetricsHistory(window) },
		RegisterFunc:    c.RegisterServer,
		UnregisterFunc:  c.UnregisterServer,
		RetryFunc:       c.RetryServer,
		EventsFunc:      func(window time.Duration, limit int) any { return c.Activity(window, limit) },
		SearchToolsFunc: c.SearchToolsSnapshot,
		ErrorsFunc:      c.RecentErrors,
		CallToolFunc:    c.InvokeTool,
		OnListen: func(boundAddr string) {
			if err := c.AnnouncePeer(ctx, boundAddr); err != nil {
				c.logger.Warn("failed to start mDNS announcer", "addr", boundAddr, "err", err)
			}
		},
		Logger: c.logger,
	}
}

// Serve runs the upstream Cell Membrane transport until ctx is cancelled.
func (c *Cell) Serve(ctx context.Context) error {
	return membrane.ServeUpstream(ctx, c.UpstreamOptions(ctx))
}

// Shutdown gracefully stops mDNS announcements, discovery providers, and downstream organelles.
func (c *Cell) Shutdown() {
	c.mu.Lock()
	cancel := c.runCancel
	c.runCancel = nil
	ann := c.announcer
	c.announcer = nil
	orgs := make([]*Organelle, 0, len(c.organelles))
	for _, org := range c.organelles {
		orgs = append(orgs, org)
	}
	c.organelles = make(map[string]*Organelle)
	c.mu.Unlock()

	if ann != nil {
		ann.Stop()
	}
	if cancel != nil {
		cancel()
	}

	var stopWG sync.WaitGroup
	for _, org := range orgs {
		stopWG.Add(1)
		go func(o *Organelle) {
			defer stopWG.Done()
			o.Stop()
		}(org)
	}
	stopWG.Wait()
	c.wg.Wait()
	if c.dataPlane != nil {
		c.dataPlane.Close()
	}
	c.logger.Info("cell shutdown complete")
}

// AttachServer dynamically attaches and starts a new downstream MCP organelle at runtime.
func (c *Cell) AttachServer(srvCfg config.ServerConfig) error {
	return c.attachServerWithSource(srvCfg, "manual")
}

// serverTrust reports the trust level of an attached downstream server.
func (c *Cell) serverTrust(name string) (config.TrustLevel, bool) {
	org := c.getOrganelle(name)
	if org == nil {
		return "", false
	}
	return org.trust(), true
}

// lockServerName takes the per-name attach/detach lock and returns its unlock function.
func (c *Cell) lockServerName(name string) func() {
	v, _ := c.nameLocks.LoadOrStore(name, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func (c *Cell) attachServerWithSource(srvCfg config.ServerConfig, source string) error {
	if err := config.ValidateServerConfig(srvCfg); err != nil {
		return err
	}
	if !srvCfg.IsEnabled() {
		return nil
	}
	if srvCfg.Trust == "" {
		srvCfg.Trust = config.TrustForSource(source)
	}
	defer c.lockServerName(srvCfg.Name)()

	c.mu.Lock()
	runCtx := c.runCtx
	if runCtx == nil {
		c.mu.Unlock()
		return fmt.Errorf("cell is not started")
	}
	if existing, ok := c.organelles[srvCfg.Name]; ok {
		// Skip restarting a healthy/active organelle if its effective config did not change.
		// An organelle that gave up after max_retries is replaced, so rediscovery revives it.
		if existing.cfg.Equal(srvCfg) && !existing.Exhausted() {
			c.mu.Unlock()
			return nil
		}
		// A source may only replace a same-named server it owns, or one from a less trusted source.
		if existing.source != source && srvCfg.Trust.Rank() <= existing.trust().Rank() {
			owner := existing.source
			c.mu.Unlock()
			c.logger.Warn("rejected downstream server name conflict",
				"server", srvCfg.Name,
				"source", source,
				"existing_source", owner,
			)
			return fmt.Errorf("%w: server name %q is already provided by source %q", membrane.ErrConflict, srvCfg.Name, owner)
		}
		c.mu.Unlock()
		existing.Stop()
		c.mu.Lock()
	}

	// Deduplicate remote URLs across multiple discovery providers (e.g. Docker + PortScan)
	// so the same network MCP server is not connected twice under different names.
	if srvCfg.URL != "" {
		normURL := normalizeEndpointURL(srvCfg.URL)
		for otherName, other := range c.organelles {
			if otherName != srvCfg.Name && other.cfg.URL != "" && normalizeEndpointURL(other.cfg.URL) == normURL {
				c.logger.Debug("skipping duplicate remote endpoint already owned by another organelle",
					"server", srvCfg.Name,
					"existing", otherName,
					"source", source,
					"url", srvCfg.URL,
				)
				c.mu.Unlock()
				return nil
			}
		}
	}

	org := newOrganelle(
		srvCfg,
		source,
		c.cfg.Health,
		c.cfg.Cell.ID,
		c.cfg.Cell.Name,
		c.cfg.Cell.Version,
		c.logger,
		c.transportFactory,
		organelleCallbacks{
			onSync:       c.onOrganelleSync,
			onDisconnect: c.onOrganelleDisconnect,
			onEvent: func(server, kind, text string) {
				c.recordEvent(kind, server, text)
			},
		},
	)
	c.organelles[srvCfg.Name] = org
	c.mu.Unlock()

	org.Start(runCtx)
	c.logger.Info("attached downstream organelle", "server", srvCfg.Name, "source", source, "transport", srvCfg.Transport)
	return nil
}

// DetachServer dynamically stops a downstream organelle and removes all its merged capabilities,
// broadcasting notifications/*/list_changed to upstream clients.
func (c *Cell) DetachServer(name string) error {
	return c.detachServerWithSource(name, "")
}

func (c *Cell) detachServerWithSource(name, expectedSource string) error {
	defer c.lockServerName(name)()
	c.mu.Lock()
	org, ok := c.organelles[name]
	if ok && expectedSource != "" && org.source != expectedSource {
		// Owned by another discovery provider; ignore cross-provider removal.
		c.mu.Unlock()
		return nil
	}
	if ok {
		delete(c.organelles, name)
	}
	c.mu.Unlock()

	if !ok {
		return nil
	}
	org.Stop()
	c.onOrganelleDisconnect(name)
	// A detached server is gone for good: drop its per-tool metrics so long-running
	// gateways do not fill the tracked-tool limit with servers that no longer exist.
	c.metrics.RemoveServer(name)
	c.logger.Info("detached downstream organelle", "server", name, "source", org.source)
	if expectedSource == "" {
		c.recordEvent(EventKindServer, name, "detached through the API")
	}
	return nil
}

// Status returns a full snapshot of the Cell and all its organelles.
func (c *Cell) Status() StatusSnapshot {
	c.mu.RLock()
	orgs := make([]OrganelleStatus, 0, len(c.organelles))
	for _, org := range c.organelles {
		st := org.Status()
		if st.Source == "register-api" && c.pushProvider != nil {
			if exp, ok := c.pushProvider.ExpiresAt(st.Name); ok {
				st.LeaseEndsAt = &exp
			}
		}
		orgs = append(orgs, st)
	}
	c.mu.RUnlock()

	slices.SortFunc(orgs, func(a, b OrganelleStatus) int {
		return strings.Compare(a.Name, b.Name)
	})

	peerCount := 0
	for _, org := range orgs {
		if org.IsPeer {
			peerCount++
		}
	}

	tools, resources, prompts := c.reg.Counts()
	return StatusSnapshot{
		CellID:               c.cfg.Cell.ID,
		CellName:             c.cfg.Cell.Name,
		Version:              c.cfg.Cell.Version,
		UptimeSeconds:        int64(time.Since(c.startedAt).Seconds()),
		RoutingMode:          c.cfg.Routing.Mode,
		EffectiveRoutingMode: c.effectiveRoutingModeSnapshot(),
		TotalTools:           tools,
		ExposedTools:         c.exposedToolsCountSnapshot(),
		ClientTools:          c.clientToolCountSnapshot(),
		TotalResources:       resources,
		TotalPrompts:         prompts,
		DataPlane:            c.dataPlane.Stats(),
		Metrics:              c.metrics.Snapshot(),
		Mesh: MeshStatus{
			Enabled:     c.cfg.Mesh.Enabled,
			Cluster:     c.cfg.Mesh.Cluster,
			Role:        c.cfg.Mesh.Role,
			MDNSEnabled: c.cfg.Mesh.MDNS.Enabled,
			MaxHops:     c.cfg.Mesh.MaxHops,
			PeerCount:   peerCount,
		},
		Access:     c.accessStatus(),
		Organelles: orgs,
	}
}

func (c *Cell) accessStatus() AccessStatus {
	up := c.cfg.Upstream
	hidden := 0
	for _, e := range c.reg.AllTools() {
		if !c.policy.Allowed(e.QualifiedName, e.Tool) {
			hidden++
		}
	}
	return AccessStatus{
		Address:                     up.Address,
		Loopback:                    membrane.IsLoopbackListenAddr(up.Address),
		TokenRequired:               up.AuthToken != "",
		AllowUnauthenticatedControl: up.AllowUnauthenticatedControl,
		AllowedHosts:                slices.Clone(up.AllowedHosts),
		AllowedOrigins:              slices.Clone(up.AllowedOrigins),
		PolicyAllow:                 slices.Clone(c.cfg.Policy.Allow),
		PolicyDeny:                  slices.Clone(c.cfg.Policy.Deny),
		PolicyReadOnly:              c.cfg.Policy.ReadOnly,
		PolicyMinTrust:              string(c.cfg.Policy.MinTrust),
		PolicyApprovedServers:       slices.Clone(c.cfg.Policy.ApprovedServers),
		HiddenByPolicy:              hidden,
		MetaThreshold:               c.cfg.Routing.MetaThreshold,
	}
}

func (c *Cell) handleDiscoveryEvent(ev discovery.Event) {
	c.logger.Debug("processing discovery event",
		"type", ev.Type,
		"source", ev.Source,
		"server", ev.Server.Name,
	)
	switch ev.Type {
	case discovery.EventAdded, discovery.EventUpdated:
		before := c.getOrganelle(ev.Server.Name)
		if err := c.attachServerWithSource(ev.Server, ev.Source); err != nil {
			c.logger.Error("failed to attach discovered server",
				"server", ev.Server.Name,
				"source", ev.Source,
				"err", err,
			)
			c.recordEvent(discoveryEventKind(ev.Source), ev.Server.Name, "not added: "+err.Error())
			return
		}
		if after := c.getOrganelle(ev.Server.Name); after != nil && after != before {
			c.recordEvent(discoveryEventKind(ev.Source), ev.Server.Name, c.discoveryEventText(ev))
		}
	case discovery.EventRemoved:
		if c.getOrganelle(ev.Server.Name) != nil {
			_ = c.detachServerWithSource(ev.Server.Name, ev.Source)
			if c.getOrganelle(ev.Server.Name) == nil {
				c.recordEvent(discoveryEventKind(ev.Source), ev.Server.Name, discoveryRemovedText(ev.Source))
			}
		}
	}
}

func discoveryEventKind(source string) string {
	switch source {
	case "register-api":
		return EventKindRegistered
	case "mdns":
		return EventKindPeer
	case "static", "filewatch":
		return EventKindConfig
	}
	return EventKindDiscovery
}

func (c *Cell) discoveryEventText(ev discovery.Event) string {
	verb := "added"
	if ev.Type == discovery.EventUpdated {
		verb = "updated"
	}
	switch ev.Source {
	case "register-api":
		text := verb + " through the register API"
		if exp, ok := c.pushProvider.ExpiresAt(ev.Server.Name); ok {
			text += fmt.Sprintf(", lease %s", time.Until(exp).Round(time.Second))
		}
		return text
	case "mdns":
		if c.cfg.Mesh.Cluster != "" {
			return verb + " over mDNS in cluster " + c.cfg.Mesh.Cluster
		}
		return verb + " over mDNS"
	case "static":
		return verb + " from the config file"
	case "filewatch":
		return verb + " after the config file changed"
	}
	return verb + " by " + ev.Source + " discovery"
}

func discoveryRemovedText(source string) string {
	switch source {
	case "register-api":
		return "removed: unregistered or lease expired"
	case "mdns":
		return "removed: no longer announced over mDNS"
	case "filewatch":
		return "removed after the config file changed"
	}
	return "removed by " + source + " discovery"
}

func (c *Cell) onOrganelleSync(serverName string, tools []*mcp.Tool, resources []*mcp.Resource, prompts []*mcp.Prompt) {
	var tags []string
	if org := c.getOrganelle(serverName); org != nil {
		tags = org.cfg.Tags
	}
	tools = c.filterValidTools(serverName, tools)
	c.reg.ReplaceServerToolsWithTags(serverName, tags, tools)
	c.reconcileExposedTools()

	if err := c.policy.CheckResource(serverName); err != nil {
		if len(resources) > 0 {
			c.logger.Info("not exposing downstream resources", "server", serverName, "count", len(resources), "reason", err.Error())
		}
		resources = nil
	}
	resDelta := c.reg.ReplaceServerResources(serverName, resources)
	if len(resDelta.Removed) > 0 {
		c.server.RemoveResources(resDelta.Removed...)
	}
	for _, entry := range resDelta.Upsert {
		e := entry
		c.server.AddResource(e.Resource, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			return c.routeResourceRead(ctx, e.QualifiedURI, req)
		})
	}

	prompts = c.filterAllowedPrompts(serverName, prompts)
	promptDelta := c.reg.ReplaceServerPrompts(serverName, prompts)
	if len(promptDelta.Removed) > 0 {
		c.server.RemovePrompts(promptDelta.Removed...)
	}
	for _, entry := range promptDelta.Upsert {
		e := entry
		c.server.AddPrompt(e.Prompt, func(ctx context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			return c.routePromptGet(ctx, e.QualifiedName, req)
		})
	}
}

// filterAllowedPrompts drops prompts that policy hides (server below min_trust, or a
// deny rule matching the qualified prompt name).
func (c *Cell) filterAllowedPrompts(serverName string, prompts []*mcp.Prompt) []*mcp.Prompt {
	out := prompts[:0:0]
	hidden := 0
	for _, p := range prompts {
		if p == nil {
			continue
		}
		if c.policy.CheckPrompt(serverName, protocol.QualifyPrompt(serverName, p.Name)) != nil {
			hidden++
			continue
		}
		out = append(out, p)
	}
	if hidden > 0 {
		c.logger.Info("not exposing downstream prompts blocked by policy", "server", serverName, "count", hidden)
	}
	return out
}

// validToolNameRe bounds downstream tool names to a conservative character set
// (MCP tool-name guidance plus ':' and '/'), so names that are later embedded in
// qualified names, logs and the dashboard cannot carry quotes, markup or whitespace.
var validToolNameRe = regexp.MustCompile(`^[A-Za-z0-9_.:/-]{1,128}$`)

// filterValidTools drops downstream tools whose names fall outside validToolNameRe.
func (c *Cell) filterValidTools(serverName string, tools []*mcp.Tool) []*mcp.Tool {
	out := tools[:0:0]
	for _, t := range tools {
		if t == nil || !validToolNameRe.MatchString(t.Name) {
			name := ""
			if t != nil {
				name = t.Name
			}
			c.logger.Warn("ignoring downstream tool with invalid name", "server", serverName, "tool", fmt.Sprintf("%q", name))
			continue
		}
		out = append(out, t)
	}
	return out
}

func (c *Cell) onOrganelleDisconnect(serverName string) {
	_, remResources, remPrompts := c.reg.RemoveServer(serverName)
	c.reconcileExposedTools()
	if len(remResources) > 0 {
		c.server.RemoveResources(remResources...)
	}
	if len(remPrompts) > 0 {
		c.server.RemovePrompts(remPrompts...)
	}
}

func (c *Cell) routeToolCall(ctx context.Context, qualifiedName string, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	start := time.Now()
	ctx = c.withDataOwner(ctx, req)

	entry, ok := c.reg.LookupTool(qualifiedName)
	if !ok {
		err := fmt.Errorf("tool %q is currently unavailable", qualifiedName)
		c.metrics.Record(unknownToolMetricKey, time.Since(start), err.Error())
		return toolErrorResult(err), nil
	}
	if err := c.policy.Check(qualifiedName, entry.Tool); err != nil {
		c.metrics.Record(qualifiedName, time.Since(start), err.Error())
		return toolErrorResult(err), nil
	}
	org := c.getOrganelle(entry.ServerName)
	if org == nil {
		err := fmt.Errorf("downstream server %q is no longer attached", entry.ServerName)
		c.metrics.Record(qualifiedName, time.Since(start), err.Error())
		return toolErrorResult(err), nil
	}

	var rawArgs json.RawMessage
	if req != nil && req.Params != nil {
		rawArgs = req.Params.Arguments
	}

	// Zero-Copy Data Plane: dereference any `cell-ref://` handles directly before calling downstream.
	resolvedArgs, err := c.resolveToolArgs(ctx, rawArgs, entry.Tool.InputSchema)
	if err != nil {
		c.metrics.Record(qualifiedName, time.Since(start), err.Error())
		return toolErrorResult(err), nil
	}

	res, err := org.CallTool(ctx, entry.OriginalName, resolvedArgs)
	if err != nil {
		// Return an MCP tool-level error so a single failing downstream server never breaks
		// the upstream client's JSON-RPC session.
		c.metrics.Record(qualifiedName, time.Since(start), err.Error())
		return toolErrorResult(err), nil
	}
	if res != nil && res.IsError {
		errText := strings.TrimSpace(extractPrimaryText(res))
		if errText == "" {
			errText = "downstream tool returned error"
		}
		c.metrics.Record(qualifiedName, time.Since(start), errText)
	} else {
		c.metrics.Record(qualifiedName, time.Since(start), "")
	}

	// Zero-Copy Data Plane: spill bulky outputs (>= threshold) into compact Handle Cards.
	return c.maybeSpillToolResult(ctx, qualifiedName, res), nil
}

func (c *Cell) routeResourceRead(ctx context.Context, qualifiedURI string, _ *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	entry, ok := c.reg.LookupResource(qualifiedURI)
	if !ok || c.policy.CheckResource(entry.ServerName) != nil {
		return nil, mcp.ResourceNotFoundError(qualifiedURI)
	}
	org := c.getOrganelle(entry.ServerName)
	if org == nil {
		return nil, mcp.ResourceNotFoundError(qualifiedURI)
	}

	res, err := org.ReadResource(ctx, entry.OriginalURI)
	if err != nil {
		return nil, err
	}
	// Rewrite returned content URIs back to cell-scoped URIs for consistency.
	if res != nil {
		out := &mcp.ReadResourceResult{
			Meta:     res.Meta,
			Contents: make([]*mcp.ResourceContents, len(res.Contents)),
		}
		for i, rc := range res.Contents {
			if rc == nil {
				continue
			}
			copied := *rc
			if copied.URI != "" {
				copied.URI = protocol.QualifyResourceURI(entry.ServerName, copied.URI)
			}
			out.Contents[i] = &copied
		}
		return out, nil
	}
	return res, nil
}

func (c *Cell) routePromptGet(ctx context.Context, qualifiedName string, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
	entry, ok := c.reg.LookupPrompt(qualifiedName)
	if !ok {
		return nil, fmt.Errorf("prompt %q is currently unavailable", qualifiedName)
	}
	if err := c.policy.CheckPrompt(entry.ServerName, qualifiedName); err != nil {
		return nil, err
	}
	org := c.getOrganelle(entry.ServerName)
	if org == nil {
		return nil, fmt.Errorf("downstream server %q is no longer attached", entry.ServerName)
	}

	var args map[string]string
	if req != nil && req.Params != nil {
		args = req.Params.Arguments
	}
	return org.GetPrompt(ctx, entry.OriginalName, args)
}

func (c *Cell) getOrganelle(name string) *Organelle {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.organelles[name]
}

func (c *Cell) registerBuiltinTools() {
	c.server.AddTool(
		&mcp.Tool{
			Name:        "cell__status",
			Description: "Inspect the Cell-MCP hub health, connected organelles, circuit breakers, and merged capability counts.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		},
		func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			raw, err := json.MarshalIndent(c.Status(), "", "  ")
			if err != nil {
				return toolErrorResult(err), nil
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}},
			}, nil
		},
	)
}

func toolErrorResult(err error) *mcp.CallToolResult {
	var res mcp.CallToolResult
	res.SetError(err)
	return &res
}

func normalizeEndpointURL(raw string) string {
	s := strings.TrimSpace(strings.ToLower(raw))
	s = strings.TrimRight(s, "/")
	s = strings.ReplaceAll(s, "://localhost:", "://127.0.0.1:")
	return s
}
