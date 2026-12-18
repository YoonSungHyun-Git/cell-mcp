package config_test

import (
	"strings"
	"testing"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

func exposureCfg(transport config.TransportType, addr, token string) *config.CellConfig {
	cfg := config.Default()
	cfg.Upstream.Transport = transport
	cfg.Upstream.Address = addr
	cfg.Upstream.AuthToken = token
	cfg.ApplyDefaults()
	return cfg
}

func TestValidateExposureRefusesOpenNonLoopbackBind(t *testing.T) {
	for _, addr := range []string{"0.0.0.0:8080", ":8080", "[::]:8080", "192.168.1.5:8080", "gw.example:8080"} {
		for _, tr := range []config.TransportType{config.TransportHTTP, config.TransportSSE} {
			cfg := exposureCfg(tr, addr, "")
			err := cfg.ValidateExposure()
			if err == nil || !strings.Contains(err.Error(), "auth_token") {
				t.Errorf("%s on %q without token: got %v, want refusal", tr, addr, err)
			}
		}
	}

	ok := []*config.CellConfig{
		exposureCfg(config.TransportHTTP, "0.0.0.0:8080", "tok"),
		exposureCfg(config.TransportHTTP, "127.0.0.1:8080", ""),
		exposureCfg(config.TransportHTTP, "localhost:8080", ""),
		exposureCfg(config.TransportSSE, "[::1]:8080", ""),
		exposureCfg(config.TransportStdio, "0.0.0.0:8080", ""),
	}
	insecure := exposureCfg(config.TransportHTTP, "0.0.0.0:8080", "")
	insecure.Upstream.InsecureNoAuth = true
	ok = append(ok, insecure)
	for i, cfg := range ok {
		if err := cfg.ValidateExposure(); err != nil {
			t.Errorf("case %d (%s %q): unexpected error %v", i, cfg.Upstream.Transport, cfg.Upstream.Address, err)
		}
	}
}

func TestValidateExposureRequiresMeshTokenForMDNS(t *testing.T) {
	cfg := exposureCfg(config.TransportHTTP, "127.0.0.1:8080", "")
	cfg.Mesh.Enabled = true
	cfg.Mesh.MDNS.Enabled = true
	if err := cfg.ValidateExposure(); err == nil || !strings.Contains(err.Error(), "mDNS") {
		t.Fatalf("mDNS without token: got %v, want refusal", err)
	}

	cfg.Mesh.InsecureNoAuth = true
	if err := cfg.ValidateExposure(); err != nil {
		t.Fatalf("explicit insecure opt-in: %v", err)
	}

	cfg = exposureCfg(config.TransportHTTP, "127.0.0.1:8080", "admin")
	cfg.Mesh.Enabled = true
	cfg.Mesh.MDNS.Enabled = true
	cfg.ApplyDefaults()
	if err := cfg.ValidateExposure(); err == nil {
		t.Fatal("mDNS must not inherit upstream.auth_token as its mesh token")
	}
	cfg.Mesh.AuthToken = "mesh"
	if err := cfg.ValidateExposure(); err != nil {
		t.Fatalf("mDNS with its own mesh token: %v", err)
	}
}

func TestApplyDefaultsKeepsAdminAndMeshTokensApart(t *testing.T) {
	cfg := exposureCfg(config.TransportHTTP, "127.0.0.1:8080", "admin")
	cfg.Mesh.Enabled = true
	cfg.ApplyDefaults()
	if cfg.Mesh.AuthToken != "" {
		t.Fatalf("mesh.auth_token = %q, want it left empty (not copied from upstream)", cfg.Mesh.AuthToken)
	}

	cfg = exposureCfg(config.TransportHTTP, "127.0.0.1:8080", "")
	cfg.Mesh.Enabled = true
	cfg.Mesh.AuthToken = "mesh"
	cfg.ApplyDefaults()
	if cfg.Upstream.AuthToken != "" {
		t.Fatalf("upstream.auth_token = %q, want it left empty (not copied from mesh)", cfg.Upstream.AuthToken)
	}
}

func TestValidateExposureRejectsPeersWithoutCredentials(t *testing.T) {
	cfg := exposureCfg(config.TransportHTTP, "127.0.0.1:8080", "admin")
	cfg.Mesh.Enabled = true
	cfg.Mesh.Peers = []config.PeerConfig{{Name: "west", URL: "http://10.0.0.2:8080/mcp"}}
	if err := cfg.ValidateExposure(); err == nil || !strings.Contains(err.Error(), "mesh.auth_token") {
		t.Fatalf("peer without credentials: got %v, want an error naming mesh.auth_token", err)
	}
	cfg.Mesh.Peers[0].AuthToken = "peer-token"
	if err := cfg.ValidateExposure(); err != nil {
		t.Fatalf("peer with its own token: %v", err)
	}
}

func TestValidateExposureAllowsNonLoopbackWithMeshTokenOnly(t *testing.T) {
	cfg := exposureCfg(config.TransportHTTP, "0.0.0.0:8080", "")
	cfg.Mesh.Enabled = true
	cfg.Mesh.AuthToken = "mesh"
	if err := cfg.ValidateExposure(); err != nil {
		t.Fatalf("non-loopback with mesh token: %v", err)
	}
}

func TestAutoGatewayDoesNotEnableNetworkDiscovery(t *testing.T) {
	cfg := config.Default()
	cfg.EnableAutoGateway()
	cfg.ApplyDefaults()

	if cfg.Discovery.PortScan.AutoLAN {
		t.Error("-auto must not enable LAN subnet scanning")
	}
	if cfg.Mesh.Enabled || cfg.Mesh.MDNS.Enabled {
		t.Error("-auto must not enable mesh/mDNS peering")
	}
	if !cfg.Discovery.Docker.Enabled || !cfg.Discovery.PortScan.Enabled {
		t.Error("-auto should still enable Docker and localhost port discovery")
	}
	if cfg.Discovery.PortScan.Host != "127.0.0.1" || len(cfg.Discovery.PortScan.CIDRs) != 0 {
		t.Errorf("-auto port scan must target localhost only: host=%q cidrs=%v", cfg.Discovery.PortScan.Host, cfg.Discovery.PortScan.CIDRs)
	}
	if cfg.Upstream.Address != "127.0.0.1:8080" {
		t.Errorf("-auto default bind: %q", cfg.Upstream.Address)
	}
	if err := cfg.ValidateExposure(); err != nil {
		t.Errorf("default -auto config must be valid without a token: %v", err)
	}
}

func TestParseRejectsTokenFromUnsetEnvVar(t *testing.T) {
	t.Setenv("CELL_TEST_SET_TOKEN", "from-env")
	cfg, err := config.Parse([]byte("upstream:\n  auth_token: \"${CELL_TEST_SET_TOKEN}\"\n"))
	if err != nil {
		t.Fatalf("set variable: %v", err)
	}
	if cfg.Upstream.AuthToken != "from-env" {
		t.Fatalf("auth_token = %q, want the expanded value", cfg.Upstream.AuthToken)
	}

	_, err = config.Parse([]byte("upstream:\n  auth_token: \"${CELL_TEST_UNSET_TOKEN_9F2}\"\n"))
	if err == nil || !strings.Contains(err.Error(), "CELL_TEST_UNSET_TOKEN_9F2") {
		t.Fatalf("unset variable: got %v, want an error naming the variable", err)
	}
}

func TestParseIgnoresUnsetMeshTokenWhenMeshIsOff(t *testing.T) {
	if _, err := config.Parse([]byte("mesh:\n  enabled: false\n  auth_token: \"${CELL_TEST_UNSET_MESH_7Q}\"\n")); err != nil {
		t.Fatalf("mesh off: %v", err)
	}
	if _, err := config.Parse([]byte("mesh:\n  enabled: true\n  auth_token: \"${CELL_TEST_UNSET_MESH_7Q}\"\n")); err == nil {
		t.Fatal("mesh on with unset token variable: want an error")
	}
}
