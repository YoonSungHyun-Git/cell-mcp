package main

import (
	"strings"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

// flagValues holds the parsed command-line flag values that override the loaded
// configuration. EnvAuthToken carries the CELL_AUTH_TOKEN environment variable so
// applyFlags stays a pure function of its inputs.
type flagValues struct {
	Auto           bool
	Watch          bool
	PluginDir      string
	ImportMCPJSON  string
	Docker         bool
	DockerHost     string
	AutoLAN        bool
	RoutingMode    string
	MetaThreshold  int
	DPThreshold    int
	Mesh           bool
	MDNS           bool
	MeshCluster    string
	MeshRole       string
	MeshToken      string
	Transport      string
	Addr           string
	Endpoint       string
	LogLevel       string
	AuthToken      string
	EnvAuthToken   string
	InsecureNoAuth bool
	AllowOpenCtl   bool
}

// applyFlags applies CLI flag overrides to cfg. The -auto preset is applied first so
// explicit flags can still override it. It does not call ApplyDefaults or Validate.
func applyFlags(cfg *config.CellConfig, f flagValues) {
	// Apply zero-config auto gateway preset first so explicit flags can still override it.
	if f.Auto {
		cfg.EnableAutoGateway()
	}

	if f.Transport != "" {
		cfg.Upstream.Transport = config.TransportType(strings.ToLower(f.Transport))
	}
	if f.Addr != "" {
		cfg.Upstream.Address = f.Addr
	}
	if f.Endpoint != "" {
		cfg.Upstream.Endpoint = f.Endpoint
	}
	if f.AuthToken != "" {
		cfg.Upstream.AuthToken = f.AuthToken
	} else if cfg.Upstream.AuthToken == "" {
		cfg.Upstream.AuthToken = strings.TrimSpace(f.EnvAuthToken)
	}
	if f.AllowOpenCtl {
		cfg.Upstream.AllowUnauthenticatedControl = true
	}
	if f.InsecureNoAuth {
		cfg.Upstream.InsecureNoAuth = true
		cfg.Mesh.InsecureNoAuth = true
	}
	if f.LogLevel != "" {
		cfg.Cell.LogLevel = f.LogLevel
	}
	if f.Watch {
		cfg.Discovery.WatchConfig = true
	}
	if f.PluginDir != "" {
		cfg.Discovery.PluginDirs = append(cfg.Discovery.PluginDirs, f.PluginDir)
	}
	if f.ImportMCPJSON != "" {
		for _, p := range strings.Split(f.ImportMCPJSON, ",") {
			if trimmed := strings.TrimSpace(p); trimmed != "" {
				cfg.Discovery.ImportMCPJSON = append(cfg.Discovery.ImportMCPJSON, trimmed)
			}
		}
	}
	if f.Docker {
		cfg.Discovery.Docker.Enabled = true
	}
	if f.DockerHost != "" {
		cfg.Discovery.Docker.Enabled = true
		cfg.Discovery.Docker.Host = f.DockerHost
	}
	if f.AutoLAN {
		cfg.Discovery.PortScan.Enabled = true
		cfg.Discovery.PortScan.AutoLAN = true
	}
	if f.RoutingMode != "" {
		cfg.Routing.Mode = config.RoutingMode(strings.ToLower(f.RoutingMode))
	}
	if f.MetaThreshold > 0 {
		cfg.Routing.MetaThreshold = f.MetaThreshold
	}
	if f.DPThreshold > 0 {
		cfg.DataPlane.ThresholdBytes = f.DPThreshold
	}
	if f.Mesh || f.MDNS {
		cfg.Mesh.Enabled = true
	}
	if f.MDNS {
		cfg.Mesh.MDNS.Enabled = true
	}
	if f.MeshCluster != "" {
		cfg.Mesh.Cluster = f.MeshCluster
	}
	if f.MeshRole != "" {
		cfg.Mesh.Role = config.MeshRole(strings.ToLower(f.MeshRole))
	}
	if f.MeshToken != "" {
		cfg.Mesh.AuthToken = f.MeshToken
	}
}
