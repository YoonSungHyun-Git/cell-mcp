package config

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/protocol"
)

// TransportType identifies an MCP transport protocol.
type TransportType string

const (
	TransportStdio TransportType = "stdio"
	TransportHTTP  TransportType = "http" // Streamable HTTP (MCP 2025-03-26+)
	TransportSSE   TransportType = "sse"  // Legacy HTTP+SSE (MCP 2024-11-05)
)

// RoutingMode controls how merged tools are exposed to upstream clients.
//   - direct:   expose all downstream tools directly in tools/list
//   - auto:     direct while total tools <= meta_threshold; automatically compresses into meta mode above threshold
//   - meta:     expose compact meta-tools (search_tools, execute_tool) instead of all raw tool schemas
//   - semantic: expose meta-tools + bind_tools for intent-driven dynamic top-K tool binding
type RoutingMode string

const (
	RoutingModeDirect   RoutingMode = "direct"
	RoutingModeAuto     RoutingMode = "auto"
	RoutingModeMeta     RoutingMode = "meta"
	RoutingModeSemantic RoutingMode = "semantic"
)

// CellConfig is the root configuration for a single Cell-MCP node.
type CellConfig struct {
	Cell      CellIdentityConfig `yaml:"cell" json:"cell"`
	Upstream  UpstreamConfig     `yaml:"upstream" json:"upstream"`
	Health    HealthConfig       `yaml:"health" json:"health"`
	Routing   RoutingConfig      `yaml:"routing" json:"routing"`
	Policy    PolicyConfig       `yaml:"policy" json:"policy"`
	DataPlane DataPlaneConfig    `yaml:"dataplane" json:"dataplane"`
	Discovery DiscoveryConfig    `yaml:"discovery" json:"discovery"`
	Mesh      MeshConfig         `yaml:"mesh" json:"mesh"`
	Servers   []ServerConfig     `yaml:"servers" json:"servers"`
}

// PolicyConfig controls tool-level access control (glob allow/deny lists and read-only mode).
type PolicyConfig struct {
	Allow    []string `yaml:"allow,omitempty" json:"allow,omitempty"`         // Optional allowlist globs (empty = allow all except deny)
	Deny     []string `yaml:"deny,omitempty" json:"deny,omitempty"`           // Denylist globs (always takes precedence over allow, e.g. "*__delete_*")
	ReadOnly bool     `yaml:"read_only,omitempty" json:"read_only,omitempty"` // Restrict execution to tools explicitly annotated with readOnlyHint=true
	// MinTrust hides and blocks tools of servers discovered with a lower trust level
	// (operator > local > network > registered). Empty allows every level.
	MinTrust TrustLevel `yaml:"min_trust,omitempty" json:"min_trust,omitempty"`
	// ApprovedServers lists server names exempt from MinTrust, e.g. a network server the
	// operator has reviewed.
	ApprovedServers []string `yaml:"approved_servers,omitempty" json:"approved_servers,omitempty"`
}

// TrustLevel says how much the gateway trusts a downstream server, based on how it was found.
type TrustLevel string

const (
	// TrustOperator: servers in the gateway's own config file or added by the operator.
	TrustOperator TrustLevel = "operator"
	// TrustLocal: servers read from local files the user controls (mcp.json, plugin dir).
	TrustLocal TrustLevel = "local"
	// TrustNetwork: servers found on the network (Docker, port scan, mDNS peers).
	TrustNetwork TrustLevel = "network"
	// TrustRegistered: servers that registered themselves through the register API.
	TrustRegistered TrustLevel = "registered"
)

// Rank orders trust levels; higher is more trusted. Unknown levels rank lowest.
func (t TrustLevel) Rank() int {
	switch t {
	case TrustOperator:
		return 3
	case TrustLocal:
		return 2
	case TrustNetwork:
		return 1
	default:
		return 0
	}
}

// Valid reports whether t is one of the defined trust levels.
func (t TrustLevel) Valid() bool {
	switch t {
	case TrustOperator, TrustLocal, TrustNetwork, TrustRegistered:
		return true
	}
	return false
}

// TrustForSource maps a discovery source name to its trust level. Providers report their
// own level; this is the fallback for sources that do not (and for tests).
func TrustForSource(source string) TrustLevel {
	switch source {
	case "static", "filewatch", "manual":
		return TrustOperator
	case "mcp-json", "plugindir":
		return TrustLocal
	case "docker", "portscan", "mdns":
		return TrustNetwork
	default:
		return TrustRegistered
	}
}

// DataPlaneConfig configures the Zero-Copy MCP Data Plane (handle-based direct tool-to-tool IPC).
type DataPlaneConfig struct {
	Enabled        *bool         `yaml:"enabled,omitempty" json:"enabled,omitempty"`                 // Defaults to true
	ThresholdBytes int           `yaml:"threshold_bytes,omitempty" json:"threshold_bytes,omitempty"` // Outputs >= threshold spill to cell-ref:// handles (default 4096)
	MaxMemoryMB    int           `yaml:"max_memory_mb,omitempty" json:"max_memory_mb,omitempty"`     // LRU memory budget in MiB (default 256)
	DiskSpillMB    int           `yaml:"disk_spill_mb,omitempty" json:"disk_spill_mb,omitempty"`     // Single blobs >= DiskSpillMB spill to temp files instead of RAM (default 10)
	MaxDiskMB      int           `yaml:"max_disk_mb,omitempty" json:"max_disk_mb,omitempty"`         // LRU disk spill budget in MiB (default 1024)
	SpillDir       string        `yaml:"spill_dir,omitempty" json:"spill_dir,omitempty"`             // Optional directory for disk-spilled blobs
	TTL            time.Duration `yaml:"ttl,omitempty" json:"ttl,omitempty"`                         // Handle expiration TTL (default 30m)
	MaxResolveMB   int           `yaml:"max_resolve_mb,omitempty" json:"max_resolve_mb,omitempty"`   // Max MiB of handle data resolved into one tool call's arguments (default 64)
	MaxPipeSteps   int           `yaml:"max_pipe_steps,omitempty" json:"max_pipe_steps,omitempty"`   // Max steps in one cell__ref_pipe call (default 16)

	// SpillStructured also spills results of tools that declare an outputSchema. Off by default:
	// a spilled result carries no structuredContent, which clients that validate structured
	// output against the tool's outputSchema reject, so such results pass through unchanged.
	SpillStructured bool `yaml:"spill_structured,omitempty" json:"spill_structured,omitempty"`
	// SpillImages replaces large ImageContent with cell-ref:// handle cards. Off by default so
	// multimodal clients receive images as ImageContent.
	SpillImages bool `yaml:"spill_images,omitempty" json:"spill_images,omitempty"`
	// ImageThresholdBytes is the image data size in bytes at which images spill when SpillImages is on
	// (0 = use ThresholdBytes).
	ImageThresholdBytes int `yaml:"image_threshold_bytes,omitempty" json:"image_threshold_bytes,omitempty"`
}

// validate checks the data plane limits against each other. Zero values mean "use the
// default" and are skipped, since ApplyDefaults fills them in.
func (d DataPlaneConfig) validate() error {
	if d.DiskSpillMB > 0 && d.MaxDiskMB > 0 && d.DiskSpillMB > d.MaxDiskMB {
		return fmt.Errorf("dataplane.disk_spill_mb (%d) must not exceed dataplane.max_disk_mb (%d): every disk-spilled payload would be rejected",
			d.DiskSpillMB, d.MaxDiskMB)
	}
	if d.ThresholdBytes > 0 && d.DiskSpillMB > 0 && int64(d.ThresholdBytes) >= int64(d.DiskSpillMB)<<20 {
		return fmt.Errorf("dataplane.threshold_bytes (%d) must be smaller than dataplane.disk_spill_mb (%d MiB)",
			d.ThresholdBytes, d.DiskSpillMB)
	}
	if d.ImageThresholdBytes < 0 {
		return fmt.Errorf("dataplane.image_threshold_bytes (%d) must not be negative (0 uses dataplane.threshold_bytes)",
			d.ImageThresholdBytes)
	}
	if d.ThresholdBytes > 0 && d.MaxMemoryMB > 0 && int64(d.ThresholdBytes) > int64(d.MaxMemoryMB)<<20 {
		return fmt.Errorf("dataplane.threshold_bytes (%d) must not exceed dataplane.max_memory_mb (%d MiB)",
			d.ThresholdBytes, d.MaxMemoryMB)
	}
	return nil
}

// IsEnabled returns whether Zero-Copy Data Plane interception is active (defaults to true).
func (d DataPlaneConfig) IsEnabled() bool {
	if d.Enabled == nil {
		return true
	}
	return *d.Enabled
}

// MeshRole controls how a Cell participates in P2P mDNS swarm peering.
type MeshRole string

const (
	MeshRolePeer MeshRole = "peer" // Announces itself and absorbs leaf/higher-ID peers cleanly
	MeshRoleHub  MeshRole = "hub"  // Absorbs leaf and peer cells into a hierarchical hub
	MeshRoleLeaf MeshRole = "leaf" // Announces itself to the mesh without absorbing other mDNS peers
)

// MeshConfig configures Phase 4 P2P Cell-to-Cell swarming, authentication, and mDNS.
type MeshConfig struct {
	Enabled   bool     `yaml:"enabled" json:"enabled"`
	Cluster   string   `yaml:"cluster" json:"cluster"`
	Role      MeshRole `yaml:"role" json:"role"`
	AuthToken string   `yaml:"auth_token,omitempty" json:"auth_token,omitempty"`
	// InsecureNoAuth allows mDNS discovery without auth_token, accepting any LAN announcement.
	InsecureNoAuth bool         `yaml:"insecure_no_auth,omitempty" json:"insecure_no_auth,omitempty"`
	MaxHops        int          `yaml:"max_hops" json:"max_hops"`
	MDNS           MDNSConfig   `yaml:"mdns" json:"mdns"`
	Peers          []PeerConfig `yaml:"peers,omitempty" json:"peers,omitempty"`
}

// MDNSConfig configures zero-config LAN peer discovery and announcement over UDP multicast.
type MDNSConfig struct {
	Enabled          bool          `yaml:"enabled" json:"enabled"`
	MulticastAddr    string        `yaml:"multicast_addr,omitempty" json:"multicast_addr,omitempty"`
	AdvertiseHost    string        `yaml:"advertise_host,omitempty" json:"advertise_host,omitempty"`
	AnnounceInterval time.Duration `yaml:"announce_interval,omitempty" json:"announce_interval,omitempty"`
	PeerTTL          time.Duration `yaml:"peer_ttl,omitempty" json:"peer_ttl,omitempty"`
}

// PeerConfig declares an explicit remote peer Cell (e.g., across subnets or cloud VPCs).
type PeerConfig struct {
	Name      string            `yaml:"name" json:"name"`
	URL       string            `yaml:"url" json:"url"`
	Transport TransportType     `yaml:"transport,omitempty" json:"transport,omitempty"`
	AuthToken string            `yaml:"auth_token,omitempty" json:"auth_token,omitempty"`
	Headers   map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	Tags      []string          `yaml:"tags,omitempty" json:"tags,omitempty"`
}

// ToServerConfig converts a PeerConfig into a downstream ServerConfig with IsPeer=true.
func (p PeerConfig) ToServerConfig(meshToken string) ServerConfig {
	tr := p.Transport
	if tr == "" {
		tr = TransportHTTP
	}
	headers := make(map[string]string, len(p.Headers)+1)
	for k, v := range p.Headers {
		headers[k] = v
	}
	tok := p.AuthToken
	if tok == "" {
		tok = meshToken
	}
	if tok != "" && headers["Authorization"] == "" {
		headers["Authorization"] = "Bearer " + tok
	}
	tags := append([]string{"mesh", "peer"}, p.Tags...)
	return ServerConfig{
		Name:      p.Name,
		Transport: tr,
		URL:       p.URL,
		Headers:   headers,
		Tags:      tags,
		IsPeer:    true,
	}
}

// CellIdentityConfig identifies this cell node within a mesh.
type CellIdentityConfig struct {
	ID              string `yaml:"id" json:"id"`
	Name            string `yaml:"name" json:"name"`
	Version         string `yaml:"version" json:"version"`
	LogLevel        string `yaml:"log_level" json:"log_level"`
	ExposeCellTools *bool  `yaml:"expose_cell_tools" json:"expose_cell_tools"`
}

// ShouldExposeCellTools returns whether built-in cell introspection tools (e.g. cell__status)
// are exposed on the upstream MCP endpoint. Defaults to true.
func (c CellIdentityConfig) ShouldExposeCellTools() bool {
	if c.ExposeCellTools == nil {
		return true
	}
	return *c.ExposeCellTools
}

// UpstreamConfig defines how the Cell exposes its unified MCP endpoint to clients.
type UpstreamConfig struct {
	Transport TransportType `yaml:"transport" json:"transport"`
	Address   string        `yaml:"address" json:"address"`
	Endpoint  string        `yaml:"endpoint" json:"endpoint"`
	AuthToken string        `yaml:"auth_token" json:"auth_token"`
	// PeerToken is the mesh token (mesh.auth_token) accepted from peer Cells when mesh
	// is enabled. It grants the MCP endpoint and read-only API, never the control API.
	// It is filled in at runtime and never read from or written to config files.
	PeerToken string `yaml:"-" json:"-"`

	// AllowedHosts restricts accepted HTTP Host header names (port ignored) to block DNS rebinding.
	// Empty means: loopback names only when bound to a loopback address, no restriction otherwise.
	// A single "*" disables the check.
	AllowedHosts []string `yaml:"allowed_hosts,omitempty" json:"allowed_hosts,omitempty"`
	// AllowedOrigins lists extra browser origins (scheme://host[:port]) allowed besides same-origin.
	// A single "*" disables the check.
	AllowedOrigins []string `yaml:"allowed_origins,omitempty" json:"allowed_origins,omitempty"`
	// AllowUnauthenticatedControl re-enables POST /api/v1/tools/call and /api/v1/register
	// when auth_token is empty. They are disabled by default without a token.
	AllowUnauthenticatedControl bool `yaml:"allow_unauthenticated_control,omitempty" json:"allow_unauthenticated_control,omitempty"`
	// InsecureNoAuth allows binding HTTP/SSE to a non-loopback address without auth_token.
	// Startup is refused in that case unless this is true.
	InsecureNoAuth bool `yaml:"insecure_no_auth,omitempty" json:"insecure_no_auth,omitempty"`
}

// HealthConfig controls homeostasis: health checks, circuit breaking, and self-healing restarts.
type HealthConfig struct {
	CheckInterval  time.Duration        `yaml:"check_interval" json:"check_interval"`
	ConnectTimeout time.Duration        `yaml:"connect_timeout" json:"connect_timeout"`
	CallTimeout    time.Duration        `yaml:"call_timeout" json:"call_timeout"`
	CircuitBreaker CircuitBreakerConfig `yaml:"circuit_breaker" json:"circuit_breaker"`
	Restart        RestartConfig        `yaml:"restart" json:"restart"`
}

// CircuitBreakerConfig configures per-organelle fault isolation.
type CircuitBreakerConfig struct {
	FailureThreshold int           `yaml:"failure_threshold" json:"failure_threshold"`
	RecoveryTimeout  time.Duration `yaml:"recovery_timeout" json:"recovery_timeout"`
}

// RestartConfig configures exponential backoff for self-healing reconnect/restart loops.
type RestartConfig struct {
	InitialBackoff time.Duration `yaml:"initial_backoff" json:"initial_backoff"`
	MaxBackoff     time.Duration `yaml:"max_backoff" json:"max_backoff"`
	MaxRetries     int           `yaml:"max_retries" json:"max_retries"` // 0 means unlimited
}

// RoutingConfig configures how tools are exposed, compressed, and semantically filtered.
type RoutingConfig struct {
	Mode          RoutingMode `yaml:"mode" json:"mode"`
	MetaThreshold int         `yaml:"meta_threshold" json:"meta_threshold"`
	TopK          int         `yaml:"top_k" json:"top_k"`
	AlwaysExpose  []string    `yaml:"always_expose,omitempty" json:"always_expose,omitempty"`
}

// DiscoveryConfig holds auto-discovery settings for files, plugins, Docker, LAN/ports, and mDNS.
type DiscoveryConfig struct {
	WatchConfig   bool             `yaml:"watch_config" json:"watch_config"`
	PluginDirs    []string         `yaml:"plugin_dirs" json:"plugin_dirs"`
	ImportMCPJSON []string         `yaml:"import_mcp_json,omitempty" json:"import_mcp_json,omitempty"`
	ScanInterval  time.Duration    `yaml:"scan_interval" json:"scan_interval"`
	Docker        DockerScanConfig `yaml:"docker" json:"docker"`
	PortScan      PortScanConfig   `yaml:"port_scan" json:"port_scan"`
	MDNSEnabled   bool             `yaml:"mdns_enabled" json:"mdns_enabled"`
}

// DockerScanConfig configures Docker container auto-discovery (label-based & zero-label auto-probing).
type DockerScanConfig struct {
	Enabled      bool          `yaml:"enabled" json:"enabled"`
	AutoProbe    *bool         `yaml:"auto_probe,omitempty" json:"auto_probe,omitempty"` // Probe unlabeled containers with published TCP ports (default true)
	Host         string        `yaml:"host,omitempty" json:"host,omitempty"`             // unix:///var/run/docker.sock, http://..., tcp://..., or wsl://[distro]
	LabelPrefix  string        `yaml:"label_prefix,omitempty" json:"label_prefix,omitempty"`
	DefaultHost  string        `yaml:"default_host,omitempty" json:"default_host,omitempty"`
	ScanInterval time.Duration `yaml:"scan_interval,omitempty" json:"scan_interval,omitempty"`
}

// ShouldAutoProbe reports whether unlabeled running Docker containers should be probed for MCP endpoints.
func (d DockerScanConfig) ShouldAutoProbe() bool {
	if d.AutoProbe == nil {
		return true
	}
	return *d.AutoProbe
}

// PortScanConfig configures localhost & LAN subnet auto-discovery for MCP servers and peer Cells.
type PortScanConfig struct {
	Enabled      bool          `yaml:"enabled" json:"enabled"`
	AutoLAN      bool          `yaml:"auto_lan,omitempty" json:"auto_lan,omitempty"` // Automatically scan local IPv4 /24 LAN subnets + 127.0.0.1
	Host         string        `yaml:"host,omitempty" json:"host,omitempty"`         // Primary target host (default 127.0.0.1)
	Hosts        []string      `yaml:"hosts,omitempty" json:"hosts,omitempty"`       // Additional target IPs/hostnames
	CIDRs        []string      `yaml:"cidrs,omitempty" json:"cidrs,omitempty"`       // Additional IPv4 CIDR ranges (e.g. "192.168.1.0/24")
	Ports        []string      `yaml:"ports,omitempty" json:"ports,omitempty"`       // e.g. ["3000-3005", "8000", "8080-8090", "18080-18085"]
	Paths        []string      `yaml:"paths,omitempty" json:"paths,omitempty"`       // default ["/mcp", "/sse"]
	ScanInterval time.Duration `yaml:"scan_interval,omitempty" json:"scan_interval,omitempty"`
	ProbeTimeout time.Duration `yaml:"probe_timeout,omitempty" json:"probe_timeout,omitempty"`
}

// ServerConfig describes a single downstream MCP server or peer Cell node.
type ServerConfig struct {
	Name      string            `yaml:"name" json:"name"`
	Transport TransportType     `yaml:"transport" json:"transport"`
	Enabled   *bool             `yaml:"enabled" json:"enabled"`
	Command   string            `yaml:"command,omitempty" json:"command,omitempty"`
	Args      []string          `yaml:"args,omitempty" json:"args,omitempty"`
	Env       map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	WorkDir   string            `yaml:"work_dir,omitempty" json:"work_dir,omitempty"`
	URL       string            `yaml:"url,omitempty" json:"url,omitempty"`
	Headers   map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	Timeout   time.Duration     `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	Tags      []string          `yaml:"tags,omitempty" json:"tags,omitempty"`
	IsPeer    bool              `yaml:"is_peer,omitempty" json:"is_peer,omitempty"`
	// Trust is set by the gateway from the discovery source. It cannot be set in a config
	// file or a register API request.
	Trust TrustLevel `yaml:"-" json:"-"`
}

// IsEnabled returns whether this downstream server should be started (defaults to true).
func (s ServerConfig) IsEnabled() bool {
	if s.Enabled == nil {
		return true
	}
	return *s.Enabled
}

// Equal reports whether two ServerConfigs are functionally identical,
// allowing discovery providers to skip restarting unchanged organelles.
func (s ServerConfig) Equal(other ServerConfig) bool {
	if s.Name != other.Name ||
		s.Transport != other.Transport ||
		s.IsEnabled() != other.IsEnabled() ||
		s.Command != other.Command ||
		s.WorkDir != other.WorkDir ||
		s.URL != other.URL ||
		s.Timeout != other.Timeout ||
		s.IsPeer != other.IsPeer {
		return false
	}
	if len(s.Args) != len(other.Args) {
		return false
	}
	for i := range s.Args {
		if s.Args[i] != other.Args[i] {
			return false
		}
	}
	if !stringMapEqual(s.Env, other.Env) || !stringMapEqual(s.Headers, other.Headers) {
		return false
	}
	return true
}

func stringMapEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

// Default returns a CellConfig populated with production-ready defaults.
func Default() *CellConfig {
	return &CellConfig{
		Cell: CellIdentityConfig{
			ID:       generateCellID(),
			Name:     "cell-mcp",
			Version:  "", // cmd/cell-mcp fills in the binary version; cell.New falls back to "dev"
			LogLevel: "info",
		},
		Upstream: UpstreamConfig{
			Transport: TransportStdio,
			Address:   "127.0.0.1:8080",
			Endpoint:  "/mcp",
		},
		Health: HealthConfig{
			CheckInterval:  15 * time.Second,
			ConnectTimeout: 15 * time.Second,
			CallTimeout:    30 * time.Second,
			CircuitBreaker: CircuitBreakerConfig{
				FailureThreshold: 3,
				RecoveryTimeout:  30 * time.Second,
			},
			Restart: RestartConfig{
				InitialBackoff: 1 * time.Second,
				MaxBackoff:     60 * time.Second,
				MaxRetries:     0,
			},
		},
		Routing: RoutingConfig{
			Mode:          RoutingModeDirect,
			MetaThreshold: 50,
			TopK:          10,
		},
	}
}

// LoadFile reads a YAML or JSON configuration file, applies defaults, expands
// ${ENV_VAR} placeholders in environment/header/token fields, and validates it.
func LoadFile(path string) (*CellConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config %q: %w", path, err)
	}
	return Parse(data)
}

// Parse unmarshals YAML/JSON bytes into a validated CellConfig.
func Parse(data []byte) (*CellConfig, error) {
	cfg := Default()
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parsing config: %w", err)
	}
	cfg.ApplyDefaults()
	if err := cfg.ExpandEnv(); err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// ApplyDefaults fills any zero-valued fields with sensible defaults.
func (c *CellConfig) ApplyDefaults() {
	def := Default()
	if c.Cell.ID == "" {
		c.Cell.ID = def.Cell.ID
	}
	if c.Cell.Name == "" {
		c.Cell.Name = def.Cell.Name
	}
	if c.Cell.Version == "" {
		c.Cell.Version = def.Cell.Version
	}
	if c.Cell.LogLevel == "" {
		c.Cell.LogLevel = def.Cell.LogLevel
	}

	if c.Upstream.Transport == "" {
		c.Upstream.Transport = def.Upstream.Transport
	}
	if c.Upstream.Address == "" {
		c.Upstream.Address = def.Upstream.Address
	}
	if c.Upstream.Endpoint == "" {
		if c.Upstream.Transport == TransportSSE {
			c.Upstream.Endpoint = "/sse"
		} else {
			c.Upstream.Endpoint = "/mcp"
		}
	}

	if c.Health.CheckInterval <= 0 {
		c.Health.CheckInterval = def.Health.CheckInterval
	}
	if c.Health.ConnectTimeout <= 0 {
		c.Health.ConnectTimeout = def.Health.ConnectTimeout
	}
	if c.Health.CallTimeout <= 0 {
		c.Health.CallTimeout = def.Health.CallTimeout
	}
	if c.Health.CircuitBreaker.FailureThreshold <= 0 {
		c.Health.CircuitBreaker.FailureThreshold = def.Health.CircuitBreaker.FailureThreshold
	}
	if c.Health.CircuitBreaker.RecoveryTimeout <= 0 {
		c.Health.CircuitBreaker.RecoveryTimeout = def.Health.CircuitBreaker.RecoveryTimeout
	}
	if c.Health.Restart.InitialBackoff <= 0 {
		c.Health.Restart.InitialBackoff = def.Health.Restart.InitialBackoff
	}
	if c.Health.Restart.MaxBackoff <= 0 {
		c.Health.Restart.MaxBackoff = def.Health.Restart.MaxBackoff
	}
	if c.Routing.Mode == "" {
		c.Routing.Mode = def.Routing.Mode
	}
	if c.Routing.MetaThreshold <= 0 {
		c.Routing.MetaThreshold = def.Routing.MetaThreshold
	}
	if c.Routing.TopK <= 0 {
		c.Routing.TopK = def.Routing.TopK
	}
	if c.DataPlane.ThresholdBytes <= 0 {
		c.DataPlane.ThresholdBytes = 4096
	}
	if c.DataPlane.MaxMemoryMB <= 0 {
		c.DataPlane.MaxMemoryMB = 256
	}
	if c.DataPlane.DiskSpillMB <= 0 {
		c.DataPlane.DiskSpillMB = 10
	}
	if c.DataPlane.MaxDiskMB <= 0 {
		c.DataPlane.MaxDiskMB = 1024
	}
	if c.DataPlane.TTL <= 0 {
		c.DataPlane.TTL = 30 * time.Minute
	}
	if c.DataPlane.MaxResolveMB <= 0 {
		c.DataPlane.MaxResolveMB = 64
	}
	if c.DataPlane.MaxPipeSteps <= 0 {
		c.DataPlane.MaxPipeSteps = 16
	}
	if c.Discovery.ScanInterval <= 0 {
		c.Discovery.ScanInterval = 10 * time.Second
	}
	if c.Discovery.Docker.LabelPrefix == "" {
		c.Discovery.Docker.LabelPrefix = "cell.mcp"
	}
	if c.Discovery.Docker.DefaultHost == "" {
		c.Discovery.Docker.DefaultHost = "127.0.0.1"
	}
	if c.Discovery.Docker.ScanInterval <= 0 {
		c.Discovery.Docker.ScanInterval = c.Discovery.ScanInterval
	}
	if c.Discovery.PortScan.Host == "" {
		c.Discovery.PortScan.Host = "127.0.0.1"
	}
	if len(c.Discovery.PortScan.Paths) == 0 {
		c.Discovery.PortScan.Paths = []string{"/mcp", "/sse"}
	}
	if c.Discovery.PortScan.ScanInterval <= 0 {
		c.Discovery.PortScan.ScanInterval = c.Discovery.ScanInterval
	}
	if c.Discovery.PortScan.ProbeTimeout <= 0 {
		c.Discovery.PortScan.ProbeTimeout = 1500 * time.Millisecond
	}

	// Phase 4 Mesh defaults & legacy discovery.mdns_enabled compatibility.
	if c.Discovery.MDNSEnabled {
		c.Mesh.Enabled = true
		c.Mesh.MDNS.Enabled = true
	}
	if c.Mesh.Cluster == "" {
		c.Mesh.Cluster = "default"
	}
	if c.Mesh.Role == "" {
		c.Mesh.Role = MeshRolePeer
	}
	if c.Mesh.MaxHops <= 0 {
		c.Mesh.MaxHops = 5
	}
	if c.Mesh.MDNS.MulticastAddr == "" {
		c.Mesh.MDNS.MulticastAddr = "224.0.0.251:5353"
	}
	if c.Mesh.MDNS.AnnounceInterval <= 0 {
		c.Mesh.MDNS.AnnounceInterval = 5 * time.Second
	}
	if c.Mesh.MDNS.PeerTTL <= 0 {
		c.Mesh.MDNS.PeerTTL = c.Mesh.MDNS.AnnounceInterval * 3
	}
	// upstream.auth_token and mesh.auth_token are deliberately not copied into each
	// other: the mesh token is sent to every peer, so it must not double as the
	// operator token that controls this Cell.
}

// EnableAutoGateway configures a zero-config local auto-absorption MCP gateway:
// dual Streamable HTTP + SSE upstream (bound to 127.0.0.1:8080 by default),
// adaptive tool routing, Docker auto-probe and localhost MCP port scanning.
// LAN subnet scanning (-auto-lan) and mDNS peering (-mdns) are separate opt-ins because
// they absorb tools from other machines on the network.
func (c *CellConfig) EnableAutoGateway() {
	if c.Upstream.Transport == "" || c.Upstream.Transport == TransportStdio {
		c.Upstream.Transport = TransportHTTP
	}
	if c.Upstream.Address == "" {
		c.Upstream.Address = "127.0.0.1:8080"
	}
	if c.Routing.Mode == "" || c.Routing.Mode == RoutingModeDirect {
		c.Routing.Mode = RoutingModeAuto
	}
	c.Discovery.Docker.Enabled = true
	autoProbe := true
	if c.Discovery.Docker.AutoProbe == nil {
		c.Discovery.Docker.AutoProbe = &autoProbe
	}
	c.Discovery.PortScan.Enabled = true
	if c.Discovery.PortScan.Host == "" && len(c.Discovery.PortScan.Hosts) == 0 {
		c.Discovery.PortScan.Host = "127.0.0.1"
	}
	if len(c.Discovery.PortScan.Ports) == 0 {
		c.Discovery.PortScan.Ports = DefaultMCPScanPorts()
	}
}

// DefaultMCPScanPorts returns common local & LAN ports where HTTP/SSE MCP servers listen.
func DefaultMCPScanPorts() []string {
	return []string{"3000-3005", "8000-8005", "8080-8090", "9000-9005", "18080-18085"}
}

// ExpandEnv expands ${VAR} references in secrets, URLs, and child env maps.
//
// Token fields are strict: a token that references an unset environment variable is an
// error instead of silently expanding to "", because an empty upstream.auth_token turns
// authentication off.
func (c *CellConfig) ExpandEnv() error {
	var missing []string
	// Mesh tokens only matter when mesh is on; an example config that references
	// ${CELL_MESH_TOKEN} must still load with mesh disabled.
	meshMissing := &missing
	if !c.Mesh.Enabled {
		meshMissing = new([]string)
	}
	c.Upstream.AuthToken = expandSecret("upstream.auth_token", c.Upstream.AuthToken, &missing)
	c.Mesh.AuthToken = expandSecret("mesh.auth_token", c.Mesh.AuthToken, meshMissing)
	c.Mesh.MDNS.AdvertiseHost = os.ExpandEnv(c.Mesh.MDNS.AdvertiseHost)
	for i := range c.Mesh.Peers {
		peer := &c.Mesh.Peers[i]
		peer.URL = os.ExpandEnv(peer.URL)
		peer.AuthToken = expandSecret(fmt.Sprintf("mesh.peers[%d].auth_token", i), peer.AuthToken, meshMissing)
		for k, v := range peer.Headers {
			peer.Headers[k] = os.ExpandEnv(v)
		}
	}
	c.Discovery.Docker.Host = os.ExpandEnv(c.Discovery.Docker.Host)
	for i, dir := range c.Discovery.PluginDirs {
		c.Discovery.PluginDirs[i] = os.ExpandEnv(dir)
	}
	for i, p := range c.Discovery.ImportMCPJSON {
		c.Discovery.ImportMCPJSON[i] = os.ExpandEnv(p)
	}
	for i := range c.Servers {
		srv := &c.Servers[i]
		srv.URL = os.ExpandEnv(srv.URL)
		srv.Command = os.ExpandEnv(srv.Command)
		srv.WorkDir = os.ExpandEnv(srv.WorkDir)
		for k, v := range srv.Env {
			srv.Env[k] = os.ExpandEnv(v)
		}
		for k, v := range srv.Headers {
			srv.Headers[k] = os.ExpandEnv(v)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("environment variable not set for %s: export it, or remove the reference to run without that token", strings.Join(missing, ", "))
	}
	return nil
}

// expandSecret expands ${VAR} / $VAR references in a token field and records every
// referenced variable that is unset (an empty value that is set counts as set).
func expandSecret(field, value string, missing *[]string) string {
	return os.Expand(value, func(name string) string {
		v, ok := os.LookupEnv(name)
		if !ok {
			*missing = append(*missing, fmt.Sprintf("%s (${%s})", field, name))
		}
		return v
	})
}

// Validate checks all configuration invariants.
func (c *CellConfig) Validate() error {
	switch c.Upstream.Transport {
	case TransportStdio, TransportHTTP, TransportSSE:
	default:
		return fmt.Errorf("unsupported upstream transport %q (expected stdio, http, or sse)", c.Upstream.Transport)
	}
	if c.Upstream.Transport != TransportStdio && strings.TrimSpace(c.Upstream.Address) == "" {
		return fmt.Errorf("upstream address is required for transport %q", c.Upstream.Transport)
	}
	switch c.Routing.Mode {
	case RoutingModeDirect, RoutingModeAuto, RoutingModeMeta, RoutingModeSemantic:
	default:
		return fmt.Errorf("unsupported routing mode %q (expected direct, auto, meta, or semantic)", c.Routing.Mode)
	}
	switch c.Mesh.Role {
	case MeshRolePeer, MeshRoleHub, MeshRoleLeaf:
	default:
		return fmt.Errorf("unsupported mesh role %q (expected peer, hub, or leaf)", c.Mesh.Role)
	}
	if err := c.DataPlane.validate(); err != nil {
		return err
	}
	if c.Policy.MinTrust != "" && !c.Policy.MinTrust.Valid() {
		return fmt.Errorf("unsupported policy.min_trust %q (expected operator, local, network, or registered)", c.Policy.MinTrust)
	}
	if err := ValidateToolPatterns("policy.allow", c.Policy.Allow); err != nil {
		return err
	}
	if err := ValidateToolPatterns("policy.deny", c.Policy.Deny); err != nil {
		return err
	}
	if err := ValidateToolPatterns("routing.always_expose", c.Routing.AlwaysExpose); err != nil {
		return err
	}

	seen := make(map[string]struct{}, len(c.Servers)+len(c.Mesh.Peers))
	for i, srv := range c.Servers {
		if err := ValidateServerConfig(srv); err != nil {
			return fmt.Errorf("servers[%d] (%q): %w", i, srv.Name, err)
		}
		if _, dup := seen[srv.Name]; dup {
			return fmt.Errorf("duplicate downstream server name %q", srv.Name)
		}
		seen[srv.Name] = struct{}{}
	}
	for i, peer := range c.Mesh.Peers {
		srv := peer.ToServerConfig(c.Mesh.AuthToken)
		if err := ValidateServerConfig(srv); err != nil {
			return fmt.Errorf("mesh.peers[%d] (%q): %w", i, peer.Name, err)
		}
		if _, dup := seen[srv.Name]; dup {
			return fmt.Errorf("duplicate mesh peer / server name %q", srv.Name)
		}
		seen[srv.Name] = struct{}{}
	}
	return nil
}

// ValidateExposure enforces safe network exposure defaults. It runs after CLI overrides
// (so -auth-token and CELL_AUTH_TOKEN are taken into account):
//   - HTTP/SSE on a non-loopback address requires upstream.auth_token
//     (opt out with upstream.insecure_no_auth / -insecure-no-auth).
//   - mDNS peer discovery requires mesh.auth_token
//     (opt out with mesh.insecure_no_auth / -insecure-no-auth).
func (c *CellConfig) ValidateExposure() error {
	peerAuth := c.Mesh.Enabled && c.Mesh.AuthToken != ""
	if c.Upstream.Transport != TransportStdio && c.Upstream.AuthToken == "" && !peerAuth &&
		!c.Upstream.InsecureNoAuth && !IsLoopbackAddress(c.Upstream.Address) {
		return fmt.Errorf("refusing to serve %s on non-loopback address %q without upstream.auth_token: set auth_token (or -auth-token / CELL_AUTH_TOKEN), bind to 127.0.0.1, or pass -insecure-no-auth",
			c.Upstream.Transport, c.Upstream.Address)
	}
	if c.Mesh.Enabled && c.Mesh.MDNS.Enabled && c.Mesh.AuthToken == "" && !c.Mesh.InsecureNoAuth {
		return fmt.Errorf("mDNS peer discovery requires mesh.auth_token (or -mesh-token); pass -insecure-no-auth to accept unauthenticated LAN peers")
	}
	if c.Mesh.Enabled && c.Mesh.AuthToken == "" && c.Upstream.AuthToken != "" && !c.Mesh.InsecureNoAuth {
		for _, peer := range c.Mesh.Peers {
			if peer.AuthToken == "" && peer.Headers["Authorization"] == "" {
				return fmt.Errorf("mesh peer %q has no credentials: upstream.auth_token is no longer shared with peers, so set mesh.auth_token (or -mesh-token) to the token your peers accept", peer.Name)
			}
		}
	}
	return nil
}

// IsLoopbackAddress reports whether a listen address (host:port) binds only to loopback.
func IsLoopbackAddress(addr string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		host = strings.TrimSpace(addr)
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ValidateServerConfig checks a single downstream server definition.
func ValidateServerConfig(srv ServerConfig) error {
	if err := protocol.ValidateServerName(srv.Name); err != nil {
		return err
	}
	switch srv.Transport {
	case TransportStdio:
		if strings.TrimSpace(srv.Command) == "" {
			return fmt.Errorf("stdio server %q requires command", srv.Name)
		}
	case TransportHTTP, TransportSSE:
		if strings.TrimSpace(srv.URL) == "" {
			return fmt.Errorf("%s server %q requires url", srv.Transport, srv.Name)
		}
	default:
		return fmt.Errorf("unsupported server transport %q (expected stdio, http, or sse)", srv.Transport)
	}
	return nil
}

func generateCellID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "cell-local"
	}
	return "cell-" + hex.EncodeToString(b[:])
}
