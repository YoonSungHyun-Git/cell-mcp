package cell_test

import (
	"strings"
	"testing"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/cell"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

func TestNewRefusesUnauthenticatedNetworkExposure(t *testing.T) {
	cfg := config.Default()
	cfg.Upstream = config.UpstreamConfig{Transport: config.TransportHTTP, Address: "0.0.0.0:8080", Endpoint: "/mcp"}
	if _, err := cell.New(cfg, cell.WithLogger(quietLogger())); err == nil || !strings.Contains(err.Error(), "auth_token") {
		t.Fatalf("cell.New on 0.0.0.0 without token: got %v, want refusal", err)
	}

	cfg = config.Default()
	cfg.Mesh.Enabled = true
	cfg.Mesh.MDNS.Enabled = true
	if _, err := cell.New(cfg, cell.WithLogger(quietLogger())); err == nil || !strings.Contains(err.Error(), "mDNS") {
		t.Fatalf("cell.New with tokenless mDNS: got %v, want refusal", err)
	}
}
