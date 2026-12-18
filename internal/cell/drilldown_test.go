package cell

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/membrane"
)

func TestRecentErrorsKeepsNewestFirstWithFilters(t *testing.T) {
	m := newToolMetrics()
	m.Record("a__x", time.Millisecond, "")
	m.Record("a__x", 2*time.Millisecond, "first")
	m.Record("b__y", 3*time.Millisecond, "second")
	m.Record("a__z", 4*time.Millisecond, "third")

	all := m.RecentErrors("", "", 0).Errors
	if len(all) != 3 || all[0].Message != "third" || all[2].Message != "first" {
		t.Fatalf("want newest first, got %+v", all)
	}
	if all[0].Server != "a" || all[0].Tool != "a__z" || all[0].LatencyMs != 4 {
		t.Fatalf("record fields: %+v", all[0])
	}
	if got := m.RecentErrors("a", "", 0).Errors; len(got) != 2 {
		t.Fatalf("server filter: %+v", got)
	}
	if got := m.RecentErrors("", "b__y", 0).Errors; len(got) != 1 || got[0].Message != "second" {
		t.Fatalf("tool filter: %+v", got)
	}
	if got := m.RecentErrors("", "", 1).Errors; len(got) != 1 || got[0].Message != "third" {
		t.Fatalf("limit: %+v", got)
	}

	m.RemoveServer("a")
	if got := m.RecentErrors("", "", 0).Errors; len(got) != 1 || got[0].Server != "b" {
		t.Fatalf("detached server's errors must go: %+v", got)
	}
}

func TestRecentErrorsIsBounded(t *testing.T) {
	m := newToolMetrics()
	for i := 0; i < maxRecentErrors+25; i++ {
		m.Record("s__t", time.Millisecond, fmt.Sprintf("e%d", i))
	}
	got := m.RecentErrors("", "", 0)
	if len(got.Errors) != maxRecentErrors || got.Capacity != maxRecentErrors {
		t.Fatalf("kept %d, capacity %d", len(got.Errors), got.Capacity)
	}
	if want := fmt.Sprintf("e%d", maxRecentErrors+24); got.Errors[0].Message != want {
		t.Fatalf("newest = %q, want %q", got.Errors[0].Message, want)
	}
}

// The detail keeps far more than last_error, and neither cut splits a UTF-8 character.
func TestErrorTextIsClippedOnCharacterBoundaries(t *testing.T) {
	m := newToolMetrics()
	long := strings.Repeat("가", maxErrorDetailBytes) // 3 bytes each
	m.Record("s__t", time.Millisecond, long)

	rec := m.RecentErrors("", "", 0).Errors[0]
	if !rec.Truncated || len(rec.Message) > maxErrorDetailBytes || !strings.HasPrefix(long, rec.Message) {
		t.Fatalf("detail: truncated=%v len=%d", rec.Truncated, len(rec.Message))
	}
	last := m.Snapshot().Tools[0].LastError
	if !strings.HasSuffix(last, "...") || !strings.HasPrefix(long, strings.TrimSuffix(last, "...")) {
		t.Fatalf("last_error must be a clean prefix: %q", last)
	}
	if len(rec.Message) <= len(last) {
		t.Fatal("the drill-down must keep more text than last_error")
	}
}

func TestSafeEndpointHidesSecrets(t *testing.T) {
	cases := []struct {
		cfg  config.ServerConfig
		want string
	}{
		{config.ServerConfig{Transport: config.TransportHTTP, URL: "https://user:pw@host:8443/mcp?token=abc#x"}, "https://host:8443/mcp"},
		{config.ServerConfig{Transport: config.TransportSSE, URL: "http://10.0.0.5:9000/sse"}, "http://10.0.0.5:9000/sse"},
		{config.ServerConfig{Transport: config.TransportStdio, Command: `C:\tools\npx.cmd`, Args: []string{"--token", "secret"}}, "npx.cmd"},
		{config.ServerConfig{Transport: config.TransportHTTP, URL: "::bad"}, ""},
	}
	for _, tc := range cases {
		got := safeEndpoint(tc.cfg)
		if got != tc.want {
			t.Errorf("safeEndpoint(%+v) = %q, want %q", tc.cfg, got, tc.want)
		}
		if strings.Contains(got, "secret") || strings.Contains(got, "pw") || strings.Contains(got, "token") {
			t.Errorf("leaked a secret: %q", got)
		}
	}
}

// manyToolsFactory serves more tools than the old 50-tool page and one tool that fails.
func manyToolsFactory(n int) TransportFactory {
	return func(cfg config.ServerConfig, _ string, _ *slog.Logger) (mcp.Transport, error) {
		srv := mcp.NewServer(&mcp.Implementation{Name: "many-impl", Version: "9.9.9"}, nil)
		ok := func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{}, nil
		}
		for i := 0; i < n; i++ {
			srv.AddTool(&mcp.Tool{Name: fmt.Sprintf("t%03d", i), InputSchema: map[string]any{"type": "object"}}, ok)
		}
		srv.AddTool(&mcp.Tool{Name: "fail", InputSchema: map[string]any{"type": "object"}},
			func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				body := `{"error":{"code":"target_unavailable","message":"No app is open.","detail":"` + strings.Repeat("x", 600) + `"}}`
				return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: body}}}, nil
			})
		serverT, clientT := mcp.NewInMemoryTransports()
		if _, err := srv.Connect(context.Background(), serverT, nil); err != nil {
			return nil, err
		}
		return clientT, nil
	}
}

func TestDashboardDrillDownData(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cfg := config.Default()
	cfg.Servers = []config.ServerConfig{{Name: "many", Transport: config.TransportStdio, Command: "noop", Args: []string{"--key", "secret"}}}
	c, err := New(cfg, WithLogger(slog.New(slog.DiscardHandler)), WithTransportFactory(manyToolsFactory(80)))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer c.Shutdown()
	org := waitOrganelle(t, c, "many")
	st := org.Status()
	for deadline := time.Now().Add(10 * time.Second); st.ToolCount < 81 && time.Now().Before(deadline); st = org.Status() {
		time.Sleep(10 * time.Millisecond)
	}
	if st.ServerName != "many-impl" || st.ServerVersion != "9.9.9" || st.Endpoint != "noop" {
		t.Fatalf("server info: name=%q version=%q endpoint=%q", st.ServerName, st.ServerVersion, st.Endpoint)
	}

	type toolsPayload struct {
		Tools []struct {
			Name        string `json:"name"`
			InputSchema any    `json:"input_schema"`
		} `json:"tools"`
	}
	decode := func(v any) toolsPayload {
		raw, _ := json.Marshal(v)
		var p toolsPayload
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	// The organelle reports its tool count before the Cell's registry has absorbed the
	// sync, so wait for the snapshot itself rather than racing it.
	all := decode(c.SearchToolsSnapshot(ctx, membrane.ToolQuery{Limit: 5000}))
	for deadline := time.Now().Add(10 * time.Second); len(all.Tools) < 81 && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
		all = decode(c.SearchToolsSnapshot(ctx, membrane.ToolQuery{Limit: 5000}))
	}
	if len(all.Tools) != 81 {
		t.Fatalf("empty query must list every tool, got %d", len(all.Tools))
	}
	if all.Tools[0].InputSchema != nil {
		t.Fatal("schemas must be left out unless asked for")
	}
	one := decode(c.SearchToolsSnapshot(ctx, membrane.ToolQuery{Name: "many__fail", Schema: true}))
	if len(one.Tools) != 1 || one.Tools[0].Name != "many__fail" || one.Tools[0].InputSchema == nil {
		t.Fatalf("exact name lookup: %+v", one.Tools)
	}
	if none := decode(c.SearchToolsSnapshot(ctx, membrane.ToolQuery{Name: "many__nope"})); len(none.Tools) != 0 {
		t.Fatalf("unknown name: %+v", none.Tools)
	}

	if _, err := c.InvokeTool(ctx, "many__fail", json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	errs := c.metrics.RecentErrors("many", "", 0).Errors
	if len(errs) != 1 || errs[0].Tool != "many__fail" || !strings.Contains(errs[0].Message, "target_unavailable") {
		t.Fatalf("recent errors: %+v", errs)
	}
	if len(errs[0].Message) <= maxLastErrorBytes || !json.Valid([]byte(errs[0].Message)) {
		t.Fatalf("the drill-down must keep the whole JSON error (%d bytes)", len(errs[0].Message))
	}
}
