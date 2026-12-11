package cell_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/cell"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

func TestCellPhase2HotReloadConfigAndPluginDirEndToEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Two live downstream HTTP MCP servers that will be hot-plugged dynamically via files.
	srvPlugin := newTestMCPServer("pluginA")
	httpPlugin := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srvPlugin }, nil))
	defer httpPlugin.Close()

	srvConfig := newTestMCPServer("cfgB")
	httpConfig := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srvConfig }, nil))
	defer httpConfig.Close()

	workDir := t.TempDir()
	pluginDir := filepath.Join(workDir, "plugins")
	cfgPath := filepath.Join(workDir, "cell.yaml")

	initialYAML := fmt.Sprintf(`
cell:
  name: phase2-cell
discovery:
  watch_config: true
  plugin_dirs:
    - %q
servers: []
`, pluginDir)
	if err := os.WriteFile(cfgPath, []byte(initialYAML), 0o644); err != nil {
		t.Fatalf("write initial cell.yaml: %v", err)
	}

	cfg, err := config.LoadFile(cfgPath)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}

	c, err := cell.New(cfg, cell.WithConfigPath(cfgPath), cell.WithLogger(quietLogger()))
	if err != nil {
		t.Fatalf("cell.New: %v", err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatalf("cell.Start: %v", err)
	}
	defer c.Shutdown()

	notifyCh := make(chan struct{}, 20)
	serverT, clientT := mcp.NewInMemoryTransports()
	serverSession, err := c.Server().Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatalf("upstream server connect: %v", err)
	}
	defer serverSession.Close()

	upClient := mcp.NewClient(
		&mcp.Implementation{Name: "phase2-client", Version: "0.2"},
		&mcp.ClientOptions{
			ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) {
				select {
				case notifyCh <- struct{}{}:
				default:
				}
			},
		},
	)
	clientSession, err := upClient.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("upstream client connect: %v", err)
	}
	defer clientSession.Close()

	// 1. Drop a plugin manifest into plugins/ -> Cell auto-attaches pluginA and emits list_changed!
	pluginFile := filepath.Join(pluginDir, "pluginA.yaml")
	pluginManifest := fmt.Sprintf("transport: http\nurl: %s\n", httpPlugin.URL)
	if err := os.WriteFile(pluginFile, []byte(pluginManifest), 0o644); err != nil {
		t.Fatalf("write plugin manifest: %v", err)
	}

	select {
	case <-notifyCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for tools/list_changed after dropping plugin manifest")
	}
	waitForTool(t, ctx, clientSession, "pluginA__echo", true)

	// Verify tool call works end-to-end.
	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "pluginA__echo",
		Arguments: map[string]any{"text": "hot-plugin"},
	})
	if err != nil || res.IsError {
		t.Fatalf("CallTool pluginA__echo failed: res=%+v err=%v", res, err)
	}
	if got := res.Content[0].(*mcp.TextContent).Text; got != "pluginA:hot-plugin" {
		t.Fatalf("pluginA__echo = %q, want pluginA:hot-plugin", got)
	}

	// Verify status snapshot records source="plugindir".
	foundSource := ""
	for _, org := range c.Status().Organelles {
		if org.Name == "pluginA" {
			foundSource = org.Source
		}
	}
	if foundSource != "plugindir" {
		t.Fatalf("pluginA source = %q, want plugindir", foundSource)
	}

	// 2. Edit cell.yaml to add cfgB -> FileWatchProvider hot-reloads without restarting pluginA!
	updatedYAML := fmt.Sprintf(`
cell:
  name: phase2-cell
discovery:
  watch_config: true
  plugin_dirs:
    - %q
servers:
  - name: cfgB
    transport: http
    url: %s
`, pluginDir, httpConfig.URL)
	if err := os.WriteFile(cfgPath, []byte(updatedYAML), 0o644); err != nil {
		t.Fatalf("update cell.yaml: %v", err)
	}

	waitForTool(t, ctx, clientSession, "cfgB__echo", true)
	res2, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "cfgB__echo",
		Arguments: map[string]any{"text": "hot-config"},
	})
	if err != nil || res2.IsError {
		t.Fatalf("CallTool cfgB__echo failed: res=%+v err=%v", res2, err)
	}
	if got := res2.Content[0].(*mcp.TextContent).Text; got != "cfgB:hot-config" {
		t.Fatalf("cfgB__echo = %q, want cfgB:hot-config", got)
	}

	// 3. Delete pluginA.yaml -> pluginA disappears while cfgB stays healthy!
	if err := os.Remove(pluginFile); err != nil {
		t.Fatalf("remove plugin manifest: %v", err)
	}
	waitForTool(t, ctx, clientSession, "pluginA__echo", false)
	waitForTool(t, ctx, clientSession, "cfgB__echo", true)
}
