package main

import (
	"reflect"
	"testing"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

func TestApplyFlagsNoFlagsLeavesDefaults(t *testing.T) {
	cfg := config.Default()
	want := *cfg
	applyFlags(cfg, flagValues{})
	if !reflect.DeepEqual(*cfg, want) {
		t.Fatalf("applyFlags with no flags changed config:\n got %+v\nwant %+v", *cfg, want)
	}
}

func TestApplyFlagsAutoPreset(t *testing.T) {
	cfg := config.Default()
	applyFlags(cfg, flagValues{Auto: true})
	if cfg.Upstream.Transport != config.TransportHTTP {
		t.Errorf("transport = %q, want http", cfg.Upstream.Transport)
	}
	if cfg.Upstream.Address != "127.0.0.1:8080" {
		t.Errorf("addr = %q, want 127.0.0.1:8080", cfg.Upstream.Address)
	}
	if cfg.Routing.Mode != config.RoutingModeAuto {
		t.Errorf("routing mode = %q, want auto", cfg.Routing.Mode)
	}
	if !cfg.Discovery.Docker.Enabled || cfg.Discovery.Docker.AutoProbe == nil || !*cfg.Discovery.Docker.AutoProbe {
		t.Errorf("docker discovery not enabled with auto-probe: %+v", cfg.Discovery.Docker)
	}
	if !cfg.Discovery.PortScan.Enabled || cfg.Discovery.PortScan.AutoLAN {
		t.Errorf("port scan = %+v, want enabled without auto-LAN", cfg.Discovery.PortScan)
	}
	if cfg.Mesh.Enabled {
		t.Error("-auto alone must not enable mesh")
	}
}

func TestApplyFlagsExplicitFlagsOverrideAuto(t *testing.T) {
	tests := []struct {
		name  string
		flags flagValues
		check func(t *testing.T, cfg *config.CellConfig)
	}{
		{
			name:  "auto+transport stdio",
			flags: flagValues{Auto: true, Transport: "STDIO"},
			check: func(t *testing.T, cfg *config.CellConfig) {
				if cfg.Upstream.Transport != config.TransportStdio {
					t.Errorf("transport = %q, want stdio", cfg.Upstream.Transport)
				}
			},
		},
		{
			name:  "auto+transport sse",
			flags: flagValues{Auto: true, Transport: "sse"},
			check: func(t *testing.T, cfg *config.CellConfig) {
				if cfg.Upstream.Transport != config.TransportSSE {
					t.Errorf("transport = %q, want sse", cfg.Upstream.Transport)
				}
			},
		},
		{
			name:  "auto+addr",
			flags: flagValues{Auto: true, Addr: "0.0.0.0:9090", Endpoint: "/sse"},
			check: func(t *testing.T, cfg *config.CellConfig) {
				if cfg.Upstream.Address != "0.0.0.0:9090" {
					t.Errorf("addr = %q", cfg.Upstream.Address)
				}
				if cfg.Upstream.Endpoint != "/sse" {
					t.Errorf("endpoint = %q", cfg.Upstream.Endpoint)
				}
				if cfg.Upstream.Transport != config.TransportHTTP {
					t.Errorf("transport = %q, want http from -auto", cfg.Upstream.Transport)
				}
			},
		},
		{
			name:  "auto+routing-mode direct",
			flags: flagValues{Auto: true, RoutingMode: "Direct"},
			check: func(t *testing.T, cfg *config.CellConfig) {
				if cfg.Routing.Mode != config.RoutingModeDirect {
					t.Errorf("routing mode = %q, want direct", cfg.Routing.Mode)
				}
			},
		},
		{
			name:  "auto+routing-mode semantic",
			flags: flagValues{Auto: true, RoutingMode: "semantic"},
			check: func(t *testing.T, cfg *config.CellConfig) {
				if cfg.Routing.Mode != config.RoutingModeSemantic {
					t.Errorf("routing mode = %q, want semantic", cfg.Routing.Mode)
				}
			},
		},
		{
			name:  "auto+mesh flags",
			flags: flagValues{Auto: true, Mesh: true, MeshCluster: "lab", MeshRole: "HUB", MeshToken: "mesh-secret"},
			check: func(t *testing.T, cfg *config.CellConfig) {
				if !cfg.Mesh.Enabled {
					t.Error("mesh not enabled")
				}
				if cfg.Mesh.MDNS.Enabled {
					t.Error("-mesh alone must not enable mDNS")
				}
				if cfg.Mesh.Cluster != "lab" {
					t.Errorf("cluster = %q", cfg.Mesh.Cluster)
				}
				if cfg.Mesh.Role != config.MeshRoleHub {
					t.Errorf("role = %q, want hub", cfg.Mesh.Role)
				}
				if cfg.Mesh.AuthToken != "mesh-secret" {
					t.Errorf("mesh token = %q", cfg.Mesh.AuthToken)
				}
			},
		},
		{
			name:  "auto+auto-lan",
			flags: flagValues{Auto: true, AutoLAN: true},
			check: func(t *testing.T, cfg *config.CellConfig) {
				if !cfg.Discovery.PortScan.Enabled || !cfg.Discovery.PortScan.AutoLAN {
					t.Errorf("port scan = %+v, want enabled with auto-LAN", cfg.Discovery.PortScan)
				}
				if cfg.Discovery.PortScan.Host != "127.0.0.1" {
					t.Errorf("port scan host = %q, want -auto default", cfg.Discovery.PortScan.Host)
				}
			},
		},
		{
			name:  "auto+docker-host",
			flags: flagValues{Auto: true, DockerHost: "tcp://10.0.0.5:2375"},
			check: func(t *testing.T, cfg *config.CellConfig) {
				if !cfg.Discovery.Docker.Enabled || cfg.Discovery.Docker.Host != "tcp://10.0.0.5:2375" {
					t.Errorf("docker = %+v", cfg.Discovery.Docker)
				}
			},
		},
		{
			name:  "auto+thresholds",
			flags: flagValues{Auto: true, MetaThreshold: 7, DPThreshold: 8192},
			check: func(t *testing.T, cfg *config.CellConfig) {
				if cfg.Routing.MetaThreshold != 7 {
					t.Errorf("meta threshold = %d", cfg.Routing.MetaThreshold)
				}
				if cfg.DataPlane.ThresholdBytes != 8192 {
					t.Errorf("dataplane threshold = %d", cfg.DataPlane.ThresholdBytes)
				}
				if cfg.Routing.Mode != config.RoutingModeAuto {
					t.Errorf("routing mode = %q, want auto", cfg.Routing.Mode)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.Default()
			applyFlags(cfg, tt.flags)
			tt.check(t, cfg)
		})
	}
}

func TestApplyFlagsAutoKeepsConfigFileValues(t *testing.T) {
	cfg := config.Default()
	cfg.Upstream.Transport = config.TransportSSE
	cfg.Upstream.Address = "0.0.0.0:7000"
	cfg.Routing.Mode = config.RoutingModeMeta
	applyFlags(cfg, flagValues{Auto: true})
	if cfg.Upstream.Transport != config.TransportSSE {
		t.Errorf("transport = %q, want sse from config", cfg.Upstream.Transport)
	}
	if cfg.Upstream.Address != "0.0.0.0:7000" {
		t.Errorf("addr = %q, want config value", cfg.Upstream.Address)
	}
	if cfg.Routing.Mode != config.RoutingModeMeta {
		t.Errorf("routing mode = %q, want meta from config", cfg.Routing.Mode)
	}
}

func TestApplyFlagsMDNSImpliesMesh(t *testing.T) {
	cfg := config.Default()
	applyFlags(cfg, flagValues{MDNS: true})
	if !cfg.Mesh.Enabled || !cfg.Mesh.MDNS.Enabled {
		t.Fatalf("mesh=%v mdns=%v, want both enabled", cfg.Mesh.Enabled, cfg.Mesh.MDNS.Enabled)
	}
}

func TestApplyFlagsMeshRoleLowercased(t *testing.T) {
	cfg := config.Default()
	applyFlags(cfg, flagValues{MeshRole: "Leaf"})
	if cfg.Mesh.Role != config.MeshRoleLeaf {
		t.Fatalf("role = %q, want leaf", cfg.Mesh.Role)
	}
	if cfg.Mesh.Enabled {
		t.Error("-mesh-role alone must not enable mesh")
	}
}

func TestApplyFlagsAuthToken(t *testing.T) {
	tests := []struct {
		name      string
		fromFile  string
		flag      string
		env       string
		wantToken string
	}{
		{name: "flag wins over env", flag: "flag-tok", env: "env-tok", wantToken: "flag-tok"},
		{name: "flag wins over config file", fromFile: "file-tok", flag: "flag-tok", env: "env-tok", wantToken: "flag-tok"},
		{name: "env used when nothing else", env: "  env-tok \n", wantToken: "env-tok"},
		{name: "config file wins over env", fromFile: "file-tok", env: "env-tok", wantToken: "file-tok"},
		{name: "none", wantToken: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.Upstream.AuthToken = tt.fromFile
			applyFlags(cfg, flagValues{AuthToken: tt.flag, EnvAuthToken: tt.env})
			if cfg.Upstream.AuthToken != tt.wantToken {
				t.Fatalf("auth token = %q, want %q", cfg.Upstream.AuthToken, tt.wantToken)
			}
		})
	}
}

func TestApplyFlagsInsecureNoAuth(t *testing.T) {
	cfg := config.Default()
	applyFlags(cfg, flagValues{InsecureNoAuth: true})
	if !cfg.Upstream.InsecureNoAuth || !cfg.Mesh.InsecureNoAuth {
		t.Fatalf("upstream=%v mesh=%v, want both insecure", cfg.Upstream.InsecureNoAuth, cfg.Mesh.InsecureNoAuth)
	}
	if cfg.Upstream.AllowUnauthenticatedControl {
		t.Error("-insecure-no-auth must not imply -allow-unauthenticated-control")
	}

	cfg = config.Default()
	applyFlags(cfg, flagValues{AllowOpenCtl: true})
	if !cfg.Upstream.AllowUnauthenticatedControl {
		t.Error("allow-unauthenticated-control not set")
	}
	if cfg.Upstream.InsecureNoAuth {
		t.Error("-allow-unauthenticated-control must not imply -insecure-no-auth")
	}
}

func TestApplyFlagsDockerHostEnablesDocker(t *testing.T) {
	cfg := config.Default()
	applyFlags(cfg, flagValues{DockerHost: "wsl://Ubuntu"})
	if !cfg.Discovery.Docker.Enabled || cfg.Discovery.Docker.Host != "wsl://Ubuntu" {
		t.Fatalf("docker = %+v", cfg.Discovery.Docker)
	}
	if cfg.Discovery.Docker.AutoProbe != nil {
		t.Error("-docker-host without -auto must not set auto-probe")
	}

	cfg = config.Default()
	applyFlags(cfg, flagValues{Docker: true})
	if !cfg.Discovery.Docker.Enabled || cfg.Discovery.Docker.Host != "" {
		t.Fatalf("docker = %+v", cfg.Discovery.Docker)
	}
}

func TestApplyFlagsAutoLANWithoutAuto(t *testing.T) {
	cfg := config.Default()
	applyFlags(cfg, flagValues{AutoLAN: true})
	if !cfg.Discovery.PortScan.Enabled || !cfg.Discovery.PortScan.AutoLAN {
		t.Fatalf("port scan = %+v", cfg.Discovery.PortScan)
	}
	if cfg.Discovery.Docker.Enabled {
		t.Error("-auto-lan must not enable docker")
	}
}

func TestApplyFlagsThresholdsIgnoreNonPositive(t *testing.T) {
	cfg := config.Default()
	cfg.DataPlane.ThresholdBytes = 1234
	applyFlags(cfg, flagValues{MetaThreshold: -1, DPThreshold: 0})
	if cfg.Routing.MetaThreshold != 50 {
		t.Errorf("meta threshold = %d, want default 50", cfg.Routing.MetaThreshold)
	}
	if cfg.DataPlane.ThresholdBytes != 1234 {
		t.Errorf("dataplane threshold = %d, want 1234", cfg.DataPlane.ThresholdBytes)
	}
}

func TestApplyFlagsDiscoveryLists(t *testing.T) {
	cfg := config.Default()
	cfg.Discovery.PluginDirs = []string{"/etc/cell/plugins"}
	applyFlags(cfg, flagValues{
		Watch:         true,
		PluginDir:     "./plugins",
		ImportMCPJSON: " a.json, ,b.json ,",
		LogLevel:      "debug",
	})
	if !cfg.Discovery.WatchConfig {
		t.Error("watch not set")
	}
	if want := []string{"/etc/cell/plugins", "./plugins"}; !reflect.DeepEqual(cfg.Discovery.PluginDirs, want) {
		t.Errorf("plugin dirs = %v, want %v", cfg.Discovery.PluginDirs, want)
	}
	if want := []string{"a.json", "b.json"}; !reflect.DeepEqual(cfg.Discovery.ImportMCPJSON, want) {
		t.Errorf("import mcp.json = %v, want %v", cfg.Discovery.ImportMCPJSON, want)
	}
	if cfg.Cell.LogLevel != "debug" {
		t.Errorf("log level = %q", cfg.Cell.LogLevel)
	}
}

// TestApplyFlagsAutoResultValidates ensures typical -auto combinations produce a config
// that passes the same ApplyDefaults/Validate/ValidateExposure steps main() runs.
func TestApplyFlagsAutoResultValidates(t *testing.T) {
	tests := []struct {
		name    string
		flags   flagValues
		wantErr bool
	}{
		{name: "auto", flags: flagValues{Auto: true}},
		{name: "auto stdio", flags: flagValues{Auto: true, Transport: "stdio"}},
		{name: "auto public bind without token", flags: flagValues{Auto: true, Addr: "0.0.0.0:8080"}, wantErr: true},
		{name: "auto public bind with token", flags: flagValues{Auto: true, Addr: "0.0.0.0:8080", AuthToken: "tok"}},
		{name: "auto public bind insecure", flags: flagValues{Auto: true, Addr: "0.0.0.0:8080", InsecureNoAuth: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.Default()
			applyFlags(cfg, tt.flags)
			cfg.ApplyDefaults()
			err := cfg.Validate()
			if err == nil {
				err = cfg.ValidateExposure()
			}
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}
