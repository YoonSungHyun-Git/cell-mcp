package membrane

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/mesh"
)

type stubCalls struct {
	registered   int
	unregistered int
	called       int
}

func newTestHandler(t *testing.T, cfg config.UpstreamConfig, calls *stubCalls) http.Handler {
	t.Helper()
	if cfg.Transport == "" {
		cfg.Transport = config.TransportHTTP
	}
	if cfg.Endpoint == "" {
		cfg.Endpoint = "/mcp"
	}
	h, err := BuildUpstreamHTTPHandler(UpstreamOptions{
		Config:     cfg,
		CellID:     "cell-self",
		MaxHops:    3,
		Server:     mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0"}, nil),
		StatusFunc: func() any { return map[string]any{"ok": true} },
		RegisterFunc: func(config.ServerConfig, time.Duration) error {
			calls.registered++
			return nil
		},
		UnregisterFunc: func(string) error {
			calls.unregistered++
			return nil
		},
		SearchToolsFunc: func(context.Context, string, int) any { return map[string]any{"tools": []any{}} },
		CallToolFunc: func(context.Context, string, json.RawMessage) (*mcp.CallToolResult, error) {
			calls.called++
			return &mcp.CallToolResult{}, nil
		},
	})
	if err != nil {
		t.Fatalf("BuildUpstreamHTTPHandler: %v", err)
	}
	return h
}

type reqSpec struct {
	method, path, host, contentType, origin, auth, hops, body string
}

func do(h http.Handler, s reqSpec) int {
	if s.host == "" {
		s.host = "127.0.0.1:8080"
	}
	body := s.body
	if body == "" && s.method == http.MethodPost {
		body = `{"name":"x","url":"http://127.0.0.1:9/mcp"}`
	}
	req := httptest.NewRequest(s.method, "http://"+s.host+s.path, strings.NewReader(body))
	req.Host = s.host
	if s.contentType != "" {
		req.Header.Set("Content-Type", s.contentType)
	}
	if s.origin != "" {
		req.Header.Set("Origin", s.origin)
	}
	if s.auth != "" {
		req.Header.Set("Authorization", s.auth)
	}
	if s.hops != "" {
		req.Header.Set(mesh.HopHeader, s.hops)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

func TestControlAPIDisabledWithoutToken(t *testing.T) {
	calls := &stubCalls{}
	h := newTestHandler(t, config.UpstreamConfig{Address: "127.0.0.1:8080"}, calls)

	for _, s := range []reqSpec{
		{method: http.MethodPost, path: "/api/v1/tools/call", contentType: "application/json"},
		{method: http.MethodPost, path: "/api/v1/register", contentType: "application/json"},
		{method: http.MethodDelete, path: "/api/v1/register/x"},
	} {
		if code := do(h, s); code != http.StatusForbidden {
			t.Errorf("%s %s without token: got %d, want 403", s.method, s.path, code)
		}
	}
	if calls.called+calls.registered+calls.unregistered != 0 {
		t.Fatalf("control callbacks must not run without token: %+v", calls)
	}

	// Read-only endpoints stay available on loopback.
	for _, p := range []string{"/status", "/api/v1/tools", "/healthz", "/"} {
		if code := do(h, reqSpec{method: http.MethodGet, path: p}); code != http.StatusOK {
			t.Errorf("GET %s: got %d, want 200", p, code)
		}
	}
}

func TestControlAPIOptInStillRequiresJSON(t *testing.T) {
	calls := &stubCalls{}
	h := newTestHandler(t, config.UpstreamConfig{Address: "127.0.0.1:8080", AllowUnauthenticatedControl: true}, calls)

	for _, ct := range []string{"", "text/plain", "application/x-www-form-urlencoded", "multipart/form-data; boundary=x"} {
		if code := do(h, reqSpec{method: http.MethodPost, path: "/api/v1/tools/call", contentType: ct}); code != http.StatusUnsupportedMediaType {
			t.Errorf("tools/call Content-Type %q: got %d, want 415", ct, code)
		}
		if code := do(h, reqSpec{method: http.MethodPost, path: "/api/v1/register", contentType: ct}); code != http.StatusUnsupportedMediaType {
			t.Errorf("register Content-Type %q: got %d, want 415", ct, code)
		}
	}
	if calls.called+calls.registered != 0 {
		t.Fatalf("callbacks ran for non-JSON bodies: %+v", calls)
	}

	if code := do(h, reqSpec{method: http.MethodPost, path: "/api/v1/tools/call", contentType: "application/json; charset=utf-8"}); code != http.StatusOK {
		t.Fatalf("tools/call JSON: got %d, want 200", code)
	}
	if code := do(h, reqSpec{method: http.MethodPost, path: "/api/v1/register", contentType: "application/json"}); code != http.StatusAccepted {
		t.Fatalf("register JSON: got %d, want 202", code)
	}
}

func TestBearerAuthRequiredWhenTokenSet(t *testing.T) {
	calls := &stubCalls{}
	h := newTestHandler(t, config.UpstreamConfig{Address: "127.0.0.1:8080", AuthToken: "s3cret"}, calls)

	paths := []reqSpec{
		{method: http.MethodGet, path: "/status"},
		{method: http.MethodGet, path: "/api/v1/tools"},
		{method: http.MethodPost, path: "/api/v1/tools/call", contentType: "application/json"},
		{method: http.MethodPost, path: "/api/v1/register", contentType: "application/json"},
		{method: http.MethodDelete, path: "/api/v1/register/x"},
		{method: http.MethodPost, path: "/mcp", contentType: "application/json", body: `{}`},
		{method: http.MethodGet, path: "/sse"},
	}
	for _, auth := range []string{"", "Bearer wrong", "s3cret", "Basic s3cret", "Bearer s3cret2"} {
		for _, s := range paths {
			s.auth = auth
			if code := do(h, s); code != http.StatusUnauthorized {
				t.Errorf("%s %s auth=%q: got %d, want 401", s.method, s.path, auth, code)
			}
		}
	}
	if calls.called+calls.registered+calls.unregistered != 0 {
		t.Fatalf("callbacks ran without valid auth: %+v", calls)
	}

	ok := reqSpec{method: http.MethodPost, path: "/api/v1/tools/call", contentType: "application/json", auth: "Bearer s3cret"}
	if code := do(h, ok); code != http.StatusOK {
		t.Fatalf("tools/call with valid token: got %d, want 200", code)
	}
}

func TestHostGuardBlocksRebindingOnLoopback(t *testing.T) {
	h := newTestHandler(t, config.UpstreamConfig{Address: "127.0.0.1:8080", AllowUnauthenticatedControl: true}, &stubCalls{})

	for _, host := range []string{"evil.example", "evil.example:8080", "192.168.1.10:8080", "127.0.0.1.nip.io:8080"} {
		for _, s := range []reqSpec{
			{method: http.MethodGet, path: "/"},
			{method: http.MethodGet, path: "/status"},
			{method: http.MethodPost, path: "/mcp", contentType: "application/json", body: `{}`},
			{method: http.MethodPost, path: "/api/v1/tools/call", contentType: "application/json"},
		} {
			s.host = host
			if code := do(h, s); code != http.StatusForbidden {
				t.Errorf("Host %q %s %s: got %d, want 403", host, s.method, s.path, code)
			}
		}
	}
	for _, host := range []string{"127.0.0.1:8080", "localhost:8080", "LOCALHOST", "[::1]:8080"} {
		if code := do(h, reqSpec{method: http.MethodGet, path: "/status", host: host}); code != http.StatusOK {
			t.Errorf("Host %q: got %d, want 200", host, code)
		}
	}
}

func TestHostGuardConfigurable(t *testing.T) {
	h := newTestHandler(t, config.UpstreamConfig{Address: "127.0.0.1:8080", AllowedHosts: []string{"gw.internal"}}, &stubCalls{})
	if code := do(h, reqSpec{method: http.MethodGet, path: "/status", host: "gw.internal:8080"}); code != http.StatusOK {
		t.Fatalf("allowed custom host: got %d", code)
	}
	if code := do(h, reqSpec{method: http.MethodGet, path: "/status", host: "localhost:8080"}); code != http.StatusForbidden {
		t.Fatalf("explicit allowlist must replace loopback defaults: got %d", code)
	}

	// Non-loopback binds rely on bearer auth instead of Host pinning.
	h = newTestHandler(t, config.UpstreamConfig{Address: "0.0.0.0:8080", AuthToken: "t"}, &stubCalls{})
	if code := do(h, reqSpec{method: http.MethodGet, path: "/status", host: "10.0.0.5:8080", auth: "Bearer t"}); code != http.StatusOK {
		t.Fatalf("non-loopback bind with arbitrary host: got %d", code)
	}
}

func TestOriginGuardBlocksCrossSiteRequests(t *testing.T) {
	calls := &stubCalls{}
	h := newTestHandler(t, config.UpstreamConfig{
		Address:                     "127.0.0.1:8080",
		AllowUnauthenticatedControl: true,
		AllowedOrigins:              []string{"https://tools.example"},
	}, calls)

	for _, origin := range []string{"http://evil.example", "null", "http://127.0.0.1:9999", "file://", "chrome-extension://abc"} {
		for _, s := range []reqSpec{
			{method: http.MethodPost, path: "/api/v1/tools/call", contentType: "application/json"},
			{method: http.MethodPost, path: "/api/v1/register", contentType: "application/json"},
			{method: http.MethodPost, path: "/mcp", contentType: "application/json", body: `{}`},
			{method: http.MethodGet, path: "/status"},
		} {
			s.origin = origin
			if code := do(h, s); code != http.StatusForbidden {
				t.Errorf("Origin %q %s %s: got %d, want 403", origin, s.method, s.path, code)
			}
		}
	}
	if calls.called+calls.registered != 0 {
		t.Fatalf("callbacks ran for cross-origin requests: %+v", calls)
	}

	for _, origin := range []string{"http://127.0.0.1:8080", "https://tools.example"} {
		s := reqSpec{method: http.MethodPost, path: "/api/v1/tools/call", contentType: "application/json", origin: origin}
		if code := do(h, s); code != http.StatusOK {
			t.Errorf("Origin %q: got %d, want 200", origin, code)
		}
	}
}

func TestMeshLoopGuard(t *testing.T) {
	h := newTestHandler(t, config.UpstreamConfig{Address: "127.0.0.1:8080"}, &stubCalls{})
	for _, hops := range []string{"cell-a,cell-self", "a,b,c"} {
		s := reqSpec{method: http.MethodPost, path: "/mcp", contentType: "application/json", body: `{}`, hops: hops}
		if code := do(h, s); code != http.StatusLoopDetected {
			t.Errorf("hops %q: got %d, want 508", hops, code)
		}
	}
}
