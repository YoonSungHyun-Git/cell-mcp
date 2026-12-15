package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/cell"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

// version is set at release build time with -ldflags "-X main.version=vX.Y.Z".
// When empty, binaryVersion falls back to the module version recorded by `go install`.
var version = ""

// binaryVersion returns the version this binary was built as: the ldflags value, else the
// module version from build info (set by `go install module@vX.Y.Z`), else "dev".
func binaryVersion() string {
	if version != "" {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return "dev"
}

func main() {
	var (
		configPath     = flag.String("config", "", "Path to cell YAML/JSON configuration file")
		autoMode       = flag.Bool("auto", false, "Zero-config local gateway mode (auto-absorbs Docker and localhost MCPs + Web Dashboard; add -auto-lan / -mdns for network discovery)")
		watch          = flag.Bool("watch", false, "Hot-reload configuration file on changes")
		pluginDir      = flag.String("plugin-dir", "", "Additional plugin directory to watch for drop-in MCP manifests/binaries")
		importMCPJSON  = flag.String("import-mcp-json", "", "Comma-separated Claude/Cursor/VSCode mcp.json paths to auto-absorb")
		dockerScan     = flag.Bool("docker", false, "Enable Docker container MCP auto-discovery (with zero-label auto-probe)")
		dockerHost     = flag.String("docker-host", "", "Docker daemon target (unix://..., tcp://..., or wsl://[distro])")
		autoLAN        = flag.Bool("auto-lan", false, "Enable automatic localhost + local IPv4 /24 LAN MCP subnet scan")
		routingMode    = flag.String("routing-mode", "", "Override routing mode (direct, auto, meta, semantic)")
		metaThreshold  = flag.Int("meta-threshold", 0, "Override auto-mode tool compression threshold (default 50)")
		dpThreshold    = flag.Int("dataplane-threshold", 0, "Override Zero-Copy Data Plane spill threshold in bytes (default 4096)")
		meshEnabled    = flag.Bool("mesh", false, "Enable P2P Cell-to-Cell mesh mode")
		mdnsEnabled    = flag.Bool("mdns", false, "Enable zero-config LAN mDNS peer discovery & announcement (implies -mesh)")
		meshCluster    = flag.String("mesh-cluster", "", "Override mesh cluster name (default 'default')")
		meshRole       = flag.String("mesh-role", "", "Override mesh role (peer, hub, leaf)")
		meshToken      = flag.String("mesh-token", "", "Override shared mesh authentication token")
		transport      = flag.String("transport", "", "Override upstream transport (stdio, http, sse)")
		addr           = flag.String("addr", "", "Override upstream HTTP/SSE listen address (e.g. 0.0.0.0:8080)")
		endpoint       = flag.String("endpoint", "", "Override upstream HTTP/SSE path (e.g. /mcp or /sse)")
		logLevel       = flag.String("log-level", "", "Override log level (debug, info, warn, error)")
		authToken      = flag.String("auth-token", "", "Upstream bearer token (falls back to the CELL_AUTH_TOKEN environment variable)")
		insecureNoAuth = flag.Bool("insecure-no-auth", false, "Allow non-loopback HTTP binds and mDNS peering without an auth token (unsafe)")
		allowOpenCtl   = flag.Bool("allow-unauthenticated-control", false, "Allow /api/v1/tools/call and /api/v1/register without auth_token (unsafe; disabled by default)")
		syncWait       = flag.Duration("sync-wait", 3*time.Second, "Initial wait window for downstream organelles to sync before serving")
		showVer        = flag.Bool("version", false, "Print version and exit")
		healthcheck    = flag.Bool("healthcheck", false, "Probe /healthz of a running gateway at -addr (default 127.0.0.1:8080) and exit 0 if healthy; for container HEALTHCHECK")
	)
	flag.Parse()

	if *showVer {
		fmt.Printf("cell-mcp %s\n", binaryVersion())
		return
	}
	if *healthcheck {
		if err := runHealthcheck(*addr, 3*time.Second); err != nil {
			fmt.Fprintf(os.Stderr, "cell-mcp: unhealthy: %v\n", err)
			os.Exit(1)
		}
		return
	}

	var (
		cfg *config.CellConfig
		err error
	)
	if *configPath != "" {
		cfg, err = config.LoadFile(*configPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "cell-mcp: failed to load config: %v\n", err)
			os.Exit(1)
		}
	} else {
		cfg = config.Default()
	}
	// cell.version (reported to clients as serverInfo.version and in mDNS announcements)
	// follows the binary version unless the config file sets it explicitly.
	if cfg.Cell.Version == "" {
		cfg.Cell.Version = binaryVersion()
	}

	// Apply zero-config auto gateway preset first so explicit flags can still override it.
	if *autoMode {
		cfg.EnableAutoGateway()
	}

	// Apply CLI flag overrides.
	if *transport != "" {
		cfg.Upstream.Transport = config.TransportType(strings.ToLower(*transport))
	}
	if *addr != "" {
		cfg.Upstream.Address = *addr
	}
	if *endpoint != "" {
		cfg.Upstream.Endpoint = *endpoint
	}
	if *authToken != "" {
		cfg.Upstream.AuthToken = *authToken
	} else if cfg.Upstream.AuthToken == "" {
		cfg.Upstream.AuthToken = strings.TrimSpace(os.Getenv("CELL_AUTH_TOKEN"))
	}
	if *allowOpenCtl {
		cfg.Upstream.AllowUnauthenticatedControl = true
	}
	if *insecureNoAuth {
		cfg.Upstream.InsecureNoAuth = true
		cfg.Mesh.InsecureNoAuth = true
	}
	if *logLevel != "" {
		cfg.Cell.LogLevel = *logLevel
	}
	if *watch {
		cfg.Discovery.WatchConfig = true
	}
	if *pluginDir != "" {
		cfg.Discovery.PluginDirs = append(cfg.Discovery.PluginDirs, *pluginDir)
	}
	if *importMCPJSON != "" {
		for _, p := range strings.Split(*importMCPJSON, ",") {
			if trimmed := strings.TrimSpace(p); trimmed != "" {
				cfg.Discovery.ImportMCPJSON = append(cfg.Discovery.ImportMCPJSON, trimmed)
			}
		}
	}
	if *dockerScan {
		cfg.Discovery.Docker.Enabled = true
	}
	if *dockerHost != "" {
		cfg.Discovery.Docker.Enabled = true
		cfg.Discovery.Docker.Host = *dockerHost
	}
	if *autoLAN {
		cfg.Discovery.PortScan.Enabled = true
		cfg.Discovery.PortScan.AutoLAN = true
	}
	if *routingMode != "" {
		cfg.Routing.Mode = config.RoutingMode(strings.ToLower(*routingMode))
	}
	if *metaThreshold > 0 {
		cfg.Routing.MetaThreshold = *metaThreshold
	}
	if *dpThreshold > 0 {
		cfg.DataPlane.ThresholdBytes = *dpThreshold
	}
	if *meshEnabled || *mdnsEnabled {
		cfg.Mesh.Enabled = true
	}
	if *mdnsEnabled {
		cfg.Mesh.MDNS.Enabled = true
	}
	if *meshCluster != "" {
		cfg.Mesh.Cluster = *meshCluster
	}
	if *meshRole != "" {
		cfg.Mesh.Role = config.MeshRole(strings.ToLower(*meshRole))
	}
	if *meshToken != "" {
		cfg.Mesh.AuthToken = *meshToken
	}
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		fmt.Fprintf(os.Stderr, "cell-mcp: invalid configuration: %v\n", err)
		os.Exit(1)
	}
	if err := cfg.ValidateExposure(); err != nil {
		fmt.Fprintf(os.Stderr, "cell-mcp: %v\n", err)
		os.Exit(1)
	}

	// Always log to os.Stderr so os.Stdout remains pure JSON-RPC 2.0 in stdio mode.
	logger := newLogger(cfg.Cell.LogLevel)

	opts := []cell.Option{cell.WithLogger(logger)}
	if *configPath != "" {
		opts = append(opts, cell.WithConfigPath(*configPath))
	}

	c, err := cell.New(cfg, opts...)
	if err != nil {
		logger.Error("failed to initialize cell", "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := c.Start(ctx); err != nil {
		logger.Error("failed to start cell", "err", err)
		os.Exit(1)
	}
	defer c.Shutdown()

	if *syncWait > 0 {
		c.WaitInitialSync(ctx, *syncWait)
	}

	if err := c.Serve(ctx); err != nil {
		logger.Error("upstream transport exited with error", "err", err)
		os.Exit(1)
	}
}

func newLogger(levelStr string) *slog.Logger {
	var level slog.Level
	switch strings.ToLower(strings.TrimSpace(levelStr)) {
	case "debug":
		level = slog.LevelDebug
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: level,
	}))
}
