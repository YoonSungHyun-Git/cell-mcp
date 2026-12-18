package membrane

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/mesh"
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

	// Route downstream stderr directly through a line-buffered slog writer (no extra goroutine or pipe leak).
	cmd.Stderr = &slogLineWriter{
		serverName: cfg.Name,
		logger:     logger,
		maxLine:    64 * 1024,
	}

	return &mcp.CommandTransport{
		Command:           cmd,
		TerminateDuration: 5 * time.Second,
	}
}

type slogLineWriter struct {
	mu         sync.Mutex
	buf        bytes.Buffer
	serverName string
	logger     *slog.Logger
	maxLine    int
}

func (w *slogLineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	total := len(p)
	for len(p) > 0 {
		idx := bytes.IndexByte(p, '\n')
		if idx < 0 {
			remaining := w.maxLine - w.buf.Len()
			if remaining > 0 {
				if len(p) > remaining {
					w.buf.Write(p[:remaining])
				} else {
					w.buf.Write(p)
				}
			}
			break
		}
		chunk := p[:idx]
		remaining := w.maxLine - w.buf.Len()
		if remaining > 0 {
			if len(chunk) > remaining {
				w.buf.Write(chunk[:remaining])
			} else {
				w.buf.Write(chunk)
			}
		}
		if line := strings.TrimSpace(w.buf.String()); line != "" {
			w.logger.Debug("downstream stderr", "server", w.serverName, "line", line)
		}
		w.buf.Reset()
		p = p[idx+1:]
	}
	return total, nil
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
		CheckRedirect: sameOriginRedirect,
	}
}

// maxDownstreamRedirects caps redirect chains followed for a downstream server.
const maxDownstreamRedirects = 5

// sameOriginRedirect only follows redirects that stay on the scheme and host of the
// original request. headerRoundTripper adds the configured headers (which usually carry
// a bearer token) to every request it sends, so following a redirect to another origin
// would hand that token to a host the operator never configured.
func sameOriginRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxDownstreamRedirects {
		return fmt.Errorf("stopped after %d redirects", maxDownstreamRedirects)
	}
	orig := via[0].URL
	if !strings.EqualFold(req.URL.Scheme, orig.Scheme) || !strings.EqualFold(req.URL.Host, orig.Host) {
		return fmt.Errorf("refusing redirect from %s://%s to another origin %s://%s",
			orig.Scheme, orig.Host, req.URL.Scheme, req.URL.Host)
	}
	return nil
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
