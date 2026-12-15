package cell_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/cell"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

// bigOutputServer has one tool that returns size bytes of text.
func bigOutputServer(size int) *httptest.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "big", Version: "1.0"}, nil)
	srv.AddTool(&mcp.Tool{Name: "dump", InputSchema: map[string]any{"type": "object"}},
		func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: strings.Repeat("r", size)}}}, nil
		})
	return httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
}

func resultText(res *mcp.CallToolResult) string {
	if res == nil || len(res.Content) == 0 {
		return ""
	}
	if tc, ok := res.Content[0].(*mcp.TextContent); ok {
		return tc.Text
	}
	return ""
}

func TestOversizedResultIsRefusedInsteadOfPassedThrough(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	big := bigOutputServer(2 << 20) // 2 MiB, above a 1 MiB memory budget
	defer big.Close()

	cfg := config.Default()
	cfg.DataPlane.MaxMemoryMB = 1
	cfg.DataPlane.DiskSpillMB = 10 // keep the result in the memory tier
	cfg.Servers = []config.ServerConfig{{Name: "big", Transport: config.TransportHTTP, URL: big.URL}}
	c, err := cell.New(cfg, cell.WithLogger(quietLogger()))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer c.Shutdown()
	c.WaitInitialSync(ctx, 5*time.Second)
	cs := connectClient(t, ctx, c, "test")

	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "big__dump", Arguments: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	text := resultText(res)
	if !res.IsError || !strings.Contains(text, "storage limit") || len(text) > 4096 {
		t.Fatalf("want a short error result, got isError=%v len=%d: %.200s", res.IsError, len(text), text)
	}
	if st := c.Status().DataPlane; st.UsedBytes > st.MaxBytes {
		t.Fatalf("data plane over budget: %+v", st)
	}
}

func TestRefPipeRejectsTooManySteps(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cfg := config.Default()
	cfg.DataPlane.MaxPipeSteps = 3
	c, err := cell.New(cfg, cell.WithLogger(quietLogger()))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer c.Shutdown()
	cs := connectClient(t, ctx, c, "test")

	steps := make([]map[string]any, 4)
	for i := range steps {
		steps[i] = map[string]any{"tool": "none__noop", "arguments": map[string]any{}}
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "cell__ref_pipe", Arguments: map[string]any{"steps": steps}})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || !strings.Contains(resultText(res), "at most 3 steps") {
		t.Fatalf("4 steps with max_pipe_steps=3: isError=%v text=%q", res.IsError, resultText(res))
	}
}
