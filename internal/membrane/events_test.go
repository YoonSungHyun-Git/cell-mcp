package membrane

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

func TestEventsEndpoint(t *testing.T) {
	var gotWindow time.Duration
	var gotLimit int
	h, err := BuildUpstreamHTTPHandler(UpstreamOptions{
		Config: config.UpstreamConfig{Transport: config.TransportHTTP, Endpoint: "/mcp", Address: "127.0.0.1:8080", AuthToken: "secret"},
		CellID: "cell-self",
		Server: mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0"}, nil),
		EventsFunc: func(window time.Duration, limit int) any {
			gotWindow, gotLimit = window, limit
			return map[string]any{"events": []any{map[string]any{"kind": "Breaker"}}}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	get := func(method, path, auth, origin string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:8080"+path, nil)
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := get(http.MethodGet, "/api/v1/events", "", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("no token: %d", rec.Code)
	}
	if rec := get(http.MethodGet, "/api/v1/events", "secret", "http://evil.example"); rec.Code != http.StatusForbidden {
		t.Errorf("foreign origin: %d", rec.Code)
	}
	if rec := get(http.MethodGet, "/api/v1/events?window=abc", "secret", ""); rec.Code != http.StatusBadRequest {
		t.Errorf("bad window: %d", rec.Code)
	}
	if rec := get(http.MethodGet, "/api/v1/events?limit=-1", "secret", ""); rec.Code != http.StatusBadRequest {
		t.Errorf("bad limit: %d", rec.Code)
	}
	if rec := get(http.MethodPost, "/api/v1/events", "secret", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("post: %d", rec.Code)
	}
	rec := get(http.MethodGet, "/api/v1/events?window=3600&limit=20", "secret", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Breaker") {
		t.Fatalf("ok case: %d %s", rec.Code, rec.Body.String())
	}
	if gotWindow != time.Hour || gotLimit != 20 {
		t.Errorf("window=%v limit=%d", gotWindow, gotLimit)
	}
}
