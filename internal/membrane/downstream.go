package membrane

import (
	"bufio"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/cell-mcp/cell-mcp/internal/config"
	"github.com/cell-mcp/cell-mcp/internal/mesh"
)

// BuildDownstreamTransport constructs an MCP client transport for a downstream server
// (stdio child process, remote Streamable HTTP, or legacy HTTP+SSE).
func BuildDownstreamTransport(cfg config.ServerConfig, cellID string, logger *slog.Logger) (mcp.Transport, error) {
	if logger == nil {
		logger = slog.Default()
	}

	switch cfg.Transport {
	case config.TransportStdio:
		return buildStdioTransport(cfg, logger), nil
	case config.TransportHTTP:
		httpClient := buildHTTPClient(cfg.Headers, cellID)
		return &mcp.StreamableClientTransport{
			Endpoint:   cfg.URL,
			HTTPClient: httpClient,
			// Let the Organelle homeostasis supervisor drive reconnects and circuit breaking.
			MaxRetries: -1,
		}, nil
	case config.TransportSSE:
		httpClient := buildHTTPClient(cfg.Headers, cellID)
		return &mcp.SSEClientTransport{
			Endpoint:   cfg.URL,
			HTTPClient: httpClient,
		}, nil
	default:
		return nil, fmt.Errorf("unsupported downstream transport %q", cfg.Transport)
	}
}

func buildStdioTransport(cfg config.ServerConfig, logger *slog.Logger) mcp.Transport {
	cmd := exec.Command(cfg.Command, cfg.Args...)
	if cfg.WorkDir != "" {
		cmd.Dir = cfg.WorkDir
	}
	if len(cfg.Env) > 0 {
		env := append([]string(nil), os.Environ()...)
		for k, v := range cfg.Env {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
	}

	// Pipe downstream stderr into structured logs so stdout remains clean JSON-RPC
	// when the parent Cell itself is running in stdio mode.
	pr, pw := io.Pipe()
	cmd.Stderr = pw
	go streamStderrLogs(pr, cfg.Name, logger)

	return &mcp.CommandTransport{
		Command:           cmd,
		TerminateDuration: 5 * time.Second,
	}
}

func streamStderrLogs(r io.ReadCloser, serverName string, logger *slog.Logger) {
	defer r.Close()
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 16*1024), 256*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		logger.Debug("downstream stderr", "server", serverName, "line", line)
	}
}

// buildHTTPClient returns an HTTP client configured with custom headers and the Cell mesh hop header.
// No global Client.Timeout is set so long-lived SSE streams stay open; per-RPC timeouts are
// enforced via request contexts.
func buildHTTPClient(headers map[string]string, cellID string) *http.Client {
	copied := make(map[string]string, len(headers))
	for k, v := range headers {
		copied[k] = v
	}
	return &http.Client{
		Transport: &headerRoundTripper{
			base:    http.DefaultTransport,
			headers: copied,
			cellID:  cellID,
		},
	}
}

type headerRoundTripper struct {
	base    http.RoundTripper
	headers map[string]string
	cellID  string
}

func (rt *headerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	for k, v := range rt.headers {
		if clone.Header.Get(k) == "" {
			clone.Header.Set(k, v)
		}
	}
	if rt.cellID != "" {
		// Merge transitive hops carried in request context + existing header, then append self.
		hops := mesh.IncomingHops(req.Context())
		for _, h := range mesh.ParseHops(clone.Header.Get(mesh.HopHeader)) {
			hops = mesh.AppendHop(hops, h)
		}
		hops = mesh.AppendHop(hops, rt.cellID)
		clone.Header.Set(mesh.HopHeader, mesh.FormatHops(hops))
	}
	return rt.base.RoundTrip(clone)
}
