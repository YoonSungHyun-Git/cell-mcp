package membrane

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

func TestErrorsEndpointAndToolQuery(t *testing.T) {
	var gotServer, gotTool string
	var gotLimit int
	var gotQuery ToolQuery
	h, err := BuildUpstreamHTTPHandler(UpstreamOptions{
		Config: config.UpstreamConfig{Transport: config.TransportHTTP, Endpoint: "/mcp", Address: "127.0.0.1:8080", AuthToken: "secret"},
		CellID: "cell-self",
		Server: mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0"}, nil),
		ErrorsFunc: func(server, tool string, limit int) any {
			gotServer, gotTool, gotLimit = server, tool, limit
			return map[string]any{"errors": []any{map[string]any{"message": "boom"}}}
		},
		SearchToolsFunc: func(_ context.Context, q ToolQuery) any {
			gotQuery = q
			return map[string]any{"tools": []any{}}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	get := func(method, path, auth string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:8080"+path, nil)
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := get(http.MethodGet, "/api/v1/errors", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("no token: %d", rec.Code)
	}
	if rec := get(http.MethodGet, "/api/v1/errors?limit=x", "secret"); rec.Code != http.StatusBadRequest {
		t.Errorf("bad limit: %d", rec.Code)
	}
	if rec := get(http.MethodPost, "/api/v1/errors", "secret"); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("post: %d", rec.Code)
	}
	rec := get(http.MethodGet, "/api/v1/errors?server=rea&tool=rea__x&limit=7", "secret")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "boom") {
		t.Fatalf("ok case: %d %s", rec.Code, rec.Body.String())
	}
	if gotServer != "rea" || gotTool != "rea__x" || gotLimit != 7 {
		t.Fatalf("filters not passed: %q %q %d", gotServer, gotTool, gotLimit)
	}

	if rec := get(http.MethodGet, "/api/v1/tools?limit=99999&schema=0", "secret"); rec.Code != http.StatusOK {
		t.Fatalf("tools: %d", rec.Code)
	}
	if gotQuery.Limit != 5000 || gotQuery.Schema {
		t.Fatalf("tools query: %+v", gotQuery)
	}
	get(http.MethodGet, "/api/v1/tools?name=rea__x", "secret")
	if gotQuery.Name != "rea__x" || gotQuery.Limit != 50 || !gotQuery.Schema {
		t.Fatalf("tools default query: %+v", gotQuery)
	}
}
