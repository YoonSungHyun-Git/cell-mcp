package membrane

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

func TestRetryServerEndpoint(t *testing.T) {
	var got string
	build := func(token string) http.Handler {
		h, err := BuildUpstreamHTTPHandler(UpstreamOptions{
			Config: config.UpstreamConfig{Transport: config.TransportHTTP, Endpoint: "/mcp", Address: "127.0.0.1:8080", AuthToken: token},
			CellID: "cell-self",
			Server: mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0"}, nil),
			RetryFunc: func(name string) error {
				got = name
				switch name {
				case "healthy":
					return ErrNotWaiting
				case "missing":
					return errors.New("server \"missing\" not found")
				}
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	send := func(h http.Handler, method, path, auth, ctype string) int {
		req := httptest.NewRequest(method, "http://127.0.0.1:8080"+path, strings.NewReader("{}"))
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		if ctype != "" {
			req.Header.Set("Content-Type", ctype)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	h := build("secret")
	cases := []struct {
		name, method, path, auth, ctype string
		want                            int
	}{
		{"no token", http.MethodPost, "/api/v1/servers/alpha/retry", "", "application/json", http.StatusUnauthorized},
		{"form post", http.MethodPost, "/api/v1/servers/alpha/retry", "secret", "text/plain", http.StatusUnsupportedMediaType},
		{"accepted", http.MethodPost, "/api/v1/servers/alpha/retry", "secret", "application/json", http.StatusAccepted},
		{"not waiting", http.MethodPost, "/api/v1/servers/healthy/retry", "secret", "application/json", http.StatusConflict},
		{"unknown", http.MethodPost, "/api/v1/servers/missing/retry", "secret", "application/json", http.StatusNotFound},
		{"get is not routed", http.MethodGet, "/api/v1/servers/alpha/retry", "secret", "application/json", http.StatusNotFound},
	}
	for _, tc := range cases {
		if code := send(h, tc.method, tc.path, tc.auth, tc.ctype); code != tc.want {
			t.Errorf("%s: status %d, want %d", tc.name, code, tc.want)
		}
	}
	if got != "missing" {
		t.Errorf("last retried name = %q", got)
	}

	// Without a token the control API stays disabled unless explicitly allowed.
	if code := send(build(""), http.MethodPost, "/api/v1/servers/alpha/retry", "", "application/json"); code != http.StatusForbidden {
		t.Errorf("tokenless retry: status %d, want 403", code)
	}
}

func TestRegisterEndpointsReturn503WhenBusy(t *testing.T) {
	h, err := BuildUpstreamHTTPHandler(UpstreamOptions{
		Config: config.UpstreamConfig{Transport: config.TransportHTTP, Endpoint: "/mcp", Address: "127.0.0.1:8080", AuthToken: "secret"},
		CellID: "cell-self",
		Server: mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0"}, nil),
		RegisterFunc: func(config.ServerConfig, time.Duration) error {
			return fmt.Errorf("%w: queue full", ErrUnavailable)
		},
		UnregisterFunc: func(string) error {
			return fmt.Errorf("%w: queue full", ErrUnavailable)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/v1/register", `{"name":"x","url":"http://127.0.0.1:9/mcp"}`},
		{http.MethodDelete, "/api/v1/register/x", ""},
	} {
		req := httptest.NewRequest(tc.method, "http://127.0.0.1:8080"+tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer secret")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
			t.Errorf("%s %s: status %d, Retry-After %q; want 503 with Retry-After", tc.method, tc.path, rec.Code, rec.Header().Get("Retry-After"))
		}
	}
}
