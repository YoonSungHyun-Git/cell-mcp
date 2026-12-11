package membrane

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

func TestMetricsHistoryEndpoint(t *testing.T) {
	var gotWindow time.Duration
	h, err := BuildUpstreamHTTPHandler(UpstreamOptions{
		Config: config.UpstreamConfig{
			Transport: config.TransportHTTP,
			Endpoint:  "/mcp",
			Address:   "127.0.0.1:8080",
			AuthToken: "secret",
		},
		CellID: "cell-self",
		Server: mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0"}, nil),
		HistoryFunc: func(window time.Duration) any {
			gotWindow = window
			return map[string]any{"interval_seconds": 10, "points": []any{map[string]any{"calls": 3}}}
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	get := func(path, auth string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080"+path, nil)
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	if rec := get("/api/v1/metrics/history", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing token: %d, want 401", rec.Code)
	}
	if rec := get("/api/v1/metrics/history", "wrong"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d, want 401", rec.Code)
	}
	if rec := get("/api/v1/metrics/history?window=abc", "secret"); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad window: %d, want 400", rec.Code)
	}

	rec := get("/api/v1/metrics/history?window=600", "secret")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET history: %d %s", rec.Code, rec.Body.String())
	}
	if gotWindow != 10*time.Minute {
		t.Fatalf("window = %v, want 10m", gotWindow)
	}
	var body struct {
		Points []map[string]any `json:"points"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || len(body.Points) != 1 {
		t.Fatalf("decode history: %v %s", err, rec.Body.String())
	}

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/metrics/history", nil)
	req.Header.Set("Authorization", "Bearer secret")
	post := httptest.NewRecorder()
	h.ServeHTTP(post, req)
	if post.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST history: %d, want 405", post.Code)
	}
}
