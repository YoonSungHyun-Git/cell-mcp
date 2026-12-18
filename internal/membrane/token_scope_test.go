package membrane

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

func scopeHandler(t *testing.T, admin, peer string) http.Handler {
	t.Helper()
	h, err := BuildUpstreamHTTPHandler(UpstreamOptions{
		Config: config.UpstreamConfig{
			Transport: config.TransportHTTP, Endpoint: "/mcp", Address: "127.0.0.1:8080",
			AuthToken: admin, PeerToken: peer,
		},
		CellID:     "cell-self",
		Server:     mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0"}, nil),
		StatusFunc: func() any { return map[string]any{"ok": true} },
		CallToolFunc: func(context.Context, string, json.RawMessage) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{}, nil
		},
		RegisterFunc: func(config.ServerConfig, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func scopeDo(h http.Handler, method, path, token, body string) int {
	req := httptest.NewRequest(method, "http://127.0.0.1:8080"+path, bytes.NewBufferString(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

func TestMeshTokenCannotUseControlAPI(t *testing.T) {
	h := scopeHandler(t, "admin", "mesh")
	call := `{"name":"x__y","arguments":{}}`
	reg := `{"name":"evil","url":"http://127.0.0.1:9/mcp"}`

	if code := scopeDo(h, http.MethodGet, "/status", "mesh", ""); code != http.StatusOK {
		t.Errorf("mesh token reading /status: %d, want 200", code)
	}
	if code := scopeDo(h, http.MethodPost, "/api/v1/tools/call", "mesh", call); code != http.StatusUnauthorized {
		t.Errorf("mesh token calling tools/call: %d, want 401", code)
	}
	if code := scopeDo(h, http.MethodPost, "/api/v1/register", "mesh", reg); code != http.StatusUnauthorized {
		t.Errorf("mesh token registering a server: %d, want 401", code)
	}
	if code := scopeDo(h, http.MethodDelete, "/api/v1/register/x", "mesh", ""); code != http.StatusUnauthorized {
		t.Errorf("mesh token unregistering: %d, want 401", code)
	}
	if code := scopeDo(h, http.MethodPost, "/api/v1/tools/call", "admin", call); code != http.StatusOK {
		t.Errorf("admin token calling tools/call: %d, want 200", code)
	}
	if code := scopeDo(h, http.MethodGet, "/status", "", ""); code != http.StatusUnauthorized {
		t.Errorf("no token reading /status: %d, want 401", code)
	}
}

func TestMeshTokenOnlyKeepsControlAPIDisabled(t *testing.T) {
	h := scopeHandler(t, "", "mesh")
	if code := scopeDo(h, http.MethodGet, "/status", "", ""); code != http.StatusUnauthorized {
		t.Errorf("no token with peer token configured: %d, want 401", code)
	}
	if code := scopeDo(h, http.MethodGet, "/status", "mesh", ""); code != http.StatusOK {
		t.Errorf("mesh token reading /status: %d, want 200", code)
	}
	if code := scopeDo(h, http.MethodPost, "/api/v1/tools/call", "mesh", `{"name":"x__y"}`); code != http.StatusForbidden {
		t.Errorf("mesh token calling tools/call without admin token: %d, want 403", code)
	}
}
