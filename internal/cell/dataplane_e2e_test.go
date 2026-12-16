package cell_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/cell"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

type salesRow struct {
	ID      int    `json:"id"`
	Region  string `json:"region"`
	Product string `json:"product"`
	Revenue int    `json:"revenue"`
}

func newWarehouseAndAnalyticsServers(t *testing.T, rowCount int) (*httptest.Server, *httptest.Server, string, int) {
	t.Helper()

	rows := make([]salesRow, rowCount)
	expectedKRRevenue := 0
	for i := 0; i < rowCount; i++ {
		region := "US"
		if i%3 == 0 {
			region = "KR"
			expectedKRRevenue += (i + 1) * 10
		}
		rows[i] = salesRow{
			ID:      i + 1,
			Region:  region,
			Product: fmt.Sprintf("sku-%04d", i+1),
			Revenue: (i + 1) * 10,
		}
	}
	rawJSON, err := json.Marshal(rows)
	if err != nil {
		t.Fatalf("marshal sales rows: %v", err)
	}
	fullSHA := sha256.Sum256(rawJSON)
	fullSHAHex := hex.EncodeToString(fullSHA[:])

	// Downstream Server A: Data Warehouse exporting a ~100KB+ JSON dataset.
	warehouseSrv := mcp.NewServer(&mcp.Implementation{Name: "warehouse", Version: "1.0"}, nil)
	warehouseSrv.AddTool(&mcp.Tool{
		Name:        "export_sales",
		Description: "Export full sales ledger as JSON array",
		InputSchema: map[string]any{"type": "object"},
	}, func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: string(rawJSON)}},
		}, nil
	})
	httpWarehouse := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return warehouseSrv }, nil))

	// Downstream Server B: Analytics engine with:
	//  1. summarize_rows(rows: array) -> expects native JSON array (tests schema-aware zero-copy!)
	//  2. verify_raw(body: string)    -> expects raw string (tests bit-for-bit SHA-256 zero hallucination!)
	analyticsSrv := mcp.NewServer(&mcp.Implementation{Name: "analytics", Version: "1.0"}, nil)

	type summarizeIn struct {
		Rows []salesRow `json:"rows"`
	}
	mcp.AddTool(analyticsSrv, &mcp.Tool{
		Name:        "summarize_rows",
		Description: "Compute exact row count and total revenue from structured sales rows",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in summarizeIn) (*mcp.CallToolResult, any, error) {
		sum := 0
		for _, r := range in.Rows {
			sum += r.Revenue
		}
		out := fmt.Sprintf(`{"count":%d,"total_revenue":%d}`, len(in.Rows), sum)
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: out}},
		}, nil, nil
	})

	type verifyIn struct {
		Body string `json:"body"`
	}
	mcp.AddTool(analyticsSrv, &mcp.Tool{
		Name:        "verify_raw",
		Description: "Compute SHA-256 of raw string payload",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in verifyIn) (*mcp.CallToolResult, any, error) {
		h := sha256.Sum256([]byte(in.Body))
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: hex.EncodeToString(h[:])}},
		}, nil, nil
	})

	httpAnalytics := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return analyticsSrv }, nil))
	return httpWarehouse, httpAnalytics, fullSHAHex, expectedKRRevenue
}

func TestCellZeroCopyToolToToolDataPlane(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// 1,500 rows (~95KB JSON payload) >> 4KB spill threshold!
	httpWarehouse, httpAnalytics, expectedFullSHA, expectedKRRevenue := newWarehouseAndAnalyticsServers(t, 1500)
	defer httpWarehouse.Close()
	defer httpAnalytics.Close()

	cfg := config.Default()
	cfg.DataPlane.ThresholdBytes = 4096
	cfg.Servers = []config.ServerConfig{
		{Name: "warehouse", Transport: config.TransportHTTP, URL: httpWarehouse.URL},
		{Name: "analytics", Transport: config.TransportHTTP, URL: httpAnalytics.URL},
	}

	c, err := cell.New(cfg, cell.WithLogger(quietLogger()))
	if err != nil {
		t.Fatalf("cell.New: %v", err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatalf("cell.Start: %v", err)
	}
	defer c.Shutdown()
	c.WaitInitialSync(ctx, 5*time.Second)

	serverT, clientT := mcp.NewInMemoryTransports()
	serverSession, err := c.Server().Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer serverSession.Close()

	upClient := mcp.NewClient(&mcp.Implementation{Name: "llm-agent", Version: "1.0"}, nil)
	clientSession, err := upClient.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer clientSession.Close()

	// 1. LLM calls warehouse__export_sales -> receives compact Handle Card (<1.5KB instead of ~95KB!).
	exportRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{Name: "warehouse__export_sales"})
	if err != nil || exportRes.IsError {
		t.Fatalf("warehouse__export_sales failed: res=%+v err=%v", exportRes, err)
	}
	cardText := exportRes.Content[0].(*mcp.TextContent).Text
	if len(cardText) > 2048 {
		t.Fatalf("expected compact Handle Card < 2KB, got %d bytes", len(cardText))
	}

	var card struct {
		IsHandle  bool   `json:"_cell_zero_copy_handle"`
		Ref       string `json:"ref"`
		SizeBytes int    `json:"size_bytes"`
		ItemCount int    `json:"item_count"`
	}
	if err := json.Unmarshal([]byte(cardText), &card); err != nil {
		t.Fatalf("unmarshal handle card: %v\ncard=%s", err, cardText)
	}
	if !card.IsHandle || card.Ref == "" || card.ItemCount != 1500 || card.SizeBytes < 80000 {
		t.Fatalf("unexpected handle card: %+v", card)
	}

	// 2. Bit-for-bit integrity test: pass handle directly to analytics__verify_raw (string param).
	shaRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "analytics__verify_raw",
		Arguments: map[string]any{"body": card.Ref},
	})
	if err != nil || shaRes.IsError {
		t.Fatalf("analytics__verify_raw failed: res=%+v err=%v", shaRes, err)
	}
	if gotSHA := shaRes.Content[0].(*mcp.TextContent).Text; gotSHA != expectedFullSHA {
		t.Fatalf("SHA-256 mismatch! got=%s want=%s", gotSHA, expectedFullSHA)
	}

	// 3. Zero-token in-gateway transform: filter region=="KR" inside Cell-MCP (0 LLM tokens!).
	trRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "cell__ref_transform",
		Arguments: map[string]any{
			"ref":          card.Ref,
			"filter_field": "region",
			"filter_op":    "eq",
			"filter_value": "KR",
		},
	})
	if err != nil || trRes.IsError {
		t.Fatalf("cell__ref_transform failed: res=%+v err=%v", trRes, err)
	}
	var trCard struct {
		Ref         string `json:"ref"`
		InputCount  int    `json:"input_count"`
		OutputCount int    `json:"output_count"`
	}
	if err := json.Unmarshal([]byte(trRes.Content[0].(*mcp.TextContent).Text), &trCard); err != nil {
		t.Fatalf("unmarshal transform card: %v", err)
	}
	if trCard.InputCount != 1500 || trCard.OutputCount != 500 || trCard.Ref == "" {
		t.Fatalf("unexpected transform result: %+v", trCard)
	}

	// 4. Schema-aware Zero-Copy Transfer: pass filtered handle to analytics__summarize_rows (expects native JSON array!).
	sumRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "analytics__summarize_rows",
		Arguments: map[string]any{"rows": trCard.Ref},
	})
	if err != nil || sumRes.IsError {
		t.Fatalf("analytics__summarize_rows failed: res=%+v err=%v", sumRes, err)
	}
	var summary struct {
		Count        int `json:"count"`
		TotalRevenue int `json:"total_revenue"`
	}
	if err := json.Unmarshal([]byte(sumRes.Content[0].(*mcp.TextContent).Text), &summary); err != nil {
		t.Fatalf("unmarshal summary: %v", err)
	}
	if summary.Count != 500 || summary.TotalRevenue != expectedKRRevenue {
		t.Fatalf("exact zero-copy aggregation mismatch: got=%+v want count=500 rev=%d", summary, expectedKRRevenue)
	}

	// 5. Verify live Data Plane telemetry recorded substantial token savings!
	dpStats := c.Status().DataPlane
	if dpStats.TotalZeroCopyTransfers < 2 || dpStats.EstimatedTokensSaved < 40000 {
		t.Fatalf("expected >=2 zero-copy transfers and >=40,000 tokens saved, got %+v", dpStats)
	}
}

func TestCellZeroCopyPipeChaining(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	httpWarehouse, httpAnalytics, _, _ := newWarehouseAndAnalyticsServers(t, 600)
	defer httpWarehouse.Close()
	defer httpAnalytics.Close()

	cfg := config.Default()
	cfg.Servers = []config.ServerConfig{
		{Name: "warehouse", Transport: config.TransportHTTP, URL: httpWarehouse.URL},
		{Name: "analytics", Transport: config.TransportHTTP, URL: httpAnalytics.URL},
	}

	c, err := cell.New(cfg, cell.WithLogger(quietLogger()))
	if err != nil {
		t.Fatalf("cell.New: %v", err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatalf("cell.Start: %v", err)
	}
	defer c.Shutdown()
	c.WaitInitialSync(ctx, 5*time.Second)

	serverT, clientT := mcp.NewInMemoryTransports()
	serverSession, err := c.Server().Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer serverSession.Close()

	upClient := mcp.NewClient(&mcp.Implementation{Name: "pipe-agent", Version: "1.0"}, nil)
	clientSession, err := upClient.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer clientSession.Close()

	// Execute Warehouse -> Analytics directly inside Cell-MCP in ONE round-trip using "$prev"!
	pipeRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "cell__ref_pipe",
		Arguments: map[string]any{
			"steps": []map[string]any{
				{"tool": "warehouse__export_sales", "arguments": map[string]any{}},
				{"tool": "analytics__summarize_rows", "arguments": map[string]any{"rows": "$prev"}},
			},
		},
	})
	if err != nil || pipeRes.IsError {
		t.Fatalf("cell__ref_pipe failed: res=%+v err=%v", pipeRes, err)
	}

	var summary struct {
		Count        int `json:"count"`
		TotalRevenue int `json:"total_revenue"`
	}
	if err := json.Unmarshal([]byte(pipeRes.Content[0].(*mcp.TextContent).Text), &summary); err != nil {
		t.Fatalf("unmarshal pipe output: %v", err)
	}
	// Sum of 10*(1+2+...+600) = 10 * 600 * 601 / 2 = 1,803,000
	if summary.Count != 600 || summary.TotalRevenue != 1803000 {
		t.Fatalf("unexpected pipe result: %+v", summary)
	}
}

func TestCellZeroCopyImageContentAndSafePipePlaceholders(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Synthetic 6KB image payload (> 1KB threshold).
	rawImg := bytes.Repeat([]byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}, 768)
	expectedB64 := base64.StdEncoding.EncodeToString(rawImg)

	mediaSrv := mcp.NewServer(&mcp.Implementation{Name: "media", Version: "1.0"}, nil)
	mediaSrv.AddTool(&mcp.Tool{
		Name:        "capture_png",
		Description: "Return a binary PNG ImageContent",
		InputSchema: map[string]any{"type": "object"},
	}, func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.ImageContent{
				Data:     rawImg,
				MIMEType: "image/png",
			}},
		}, nil
	})

	type echoIn struct {
		Note     string `json:"note"`
		ImageB64 string `json:"image_b64"`
	}
	mcp.AddTool(mediaSrv, &mcp.Tool{
		Name:        "inspect_upload",
		Description: "Verify base64 image and untouched note text",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in echoIn) (*mcp.CallToolResult, any, error) {
		out, _ := json.Marshal(map[string]any{
			"note":     in.Note,
			"b64_ok":   in.ImageB64 == expectedB64,
			"b64_size": len(in.ImageB64),
		})
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: string(out)}},
		}, nil, nil
	})

	httpMedia := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mediaSrv }, nil))
	defer httpMedia.Close()

	cfg := config.Default()
	cfg.DataPlane.ThresholdBytes = 1024
	cfg.DataPlane.SpillImages = true // images pass through as ImageContent by default
	cfg.Servers = []config.ServerConfig{
		{Name: "media", Transport: config.TransportHTTP, URL: httpMedia.URL},
	}

	c, err := cell.New(cfg, cell.WithLogger(quietLogger()))
	if err != nil {
		t.Fatalf("cell.New: %v", err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatalf("cell.Start: %v", err)
	}
	defer c.Shutdown()
	c.WaitInitialSync(ctx, 5*time.Second)

	serverT, clientT := mcp.NewInMemoryTransports()
	serverSession, err := c.Server().Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer serverSession.Close()

	upClient := mcp.NewClient(&mcp.Implementation{Name: "media-agent", Version: "1.0"}, nil)
	clientSession, err := upClient.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer clientSession.Close()

	// 1. Direct call spills ImageContent into a compact binary handle card.
	capRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{Name: "media__capture_png"})
	if err != nil || capRes.IsError {
		t.Fatalf("media__capture_png failed: res=%+v err=%v", capRes, err)
	}
	var card struct {
		IsHandle bool   `json:"_cell_zero_copy_handle"`
		Ref      string `json:"ref"`
		Format   string `json:"format"`
		MIMEType string `json:"mime_type"`
	}
	if err := json.Unmarshal([]byte(capRes.Content[0].(*mcp.TextContent).Text), &card); err != nil {
		t.Fatalf("unmarshal binary card: %v", err)
	}
	if !card.IsHandle || card.Format != "binary" || card.MIMEType != "image/png" {
		t.Fatalf("unexpected binary handle card: %+v", card)
	}

	// 2. Pipe test: exact "$prev" resolves to binary handle -> base64, while prose containing "$prev" is NOT corrupted!
	pipeRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "cell__ref_pipe",
		Arguments: map[string]any{
			"steps": []map[string]any{
				{"tool": "media__capture_png", "arguments": map[string]any{}},
				{
					"tool": "media__inspect_upload",
					"arguments": map[string]any{
						"note":      "literal $prev prose should remain unchanged",
						"image_b64": "$prev",
					},
				},
			},
		},
	})
	if err != nil || pipeRes.IsError {
		t.Fatalf("cell__ref_pipe failed: res=%+v err=%v", pipeRes, err)
	}

	var check struct {
		Note    string `json:"note"`
		B64OK   bool   `json:"b64_ok"`
		B64Size int    `json:"b64_size"`
	}
	if err := json.Unmarshal([]byte(pipeRes.Content[0].(*mcp.TextContent).Text), &check); err != nil {
		t.Fatalf("unmarshal check output: %v", err)
	}
	if !check.B64OK {
		t.Fatalf("expected exact base64 image restoration, got size=%d want=%d", check.B64Size, len(expectedB64))
	}
	if check.Note != "literal $prev prose should remain unchanged" {
		t.Fatalf("prose containing literal $prev was corrupted: %q", check.Note)
	}
}
