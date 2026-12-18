package membrane

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/mesh"
)

// ErrConflict marks registration requests that clash with an existing server owned by
// another (equally or more trusted) discovery source.
var ErrConflict = errors.New("server name conflict")

// ToolQuery selects tools for GET /api/v1/tools.
type ToolQuery struct {
	Query  string // free-text search; empty lists every tool
	Name   string // exact qualified name; returns at most that tool
	Limit  int
	Schema bool // include each tool's input schema
}

// ErrUnavailable marks requests that could not be applied right now; clients should retry.
var ErrUnavailable = errors.New("temporarily unavailable")

// ErrNotWaiting marks retry requests for a server that is not waiting to reconnect.
var ErrNotWaiting = errors.New("server is not waiting to reconnect")

// UpstreamOptions configures the upstream Cell Membrane listener and gateway control plane.
type UpstreamOptions struct {
	Config          config.UpstreamConfig
	CellID          string
	MaxHops         int
	Server          *mcp.Server
	StatusFunc      func() any
	HistoryFunc     func(window time.Duration) any
	RegisterFunc    func(srv config.ServerConfig, ttl time.Duration) error
	UnregisterFunc  func(name string) error
	RetryFunc       func(name string) error
	EventsFunc      func(window time.Duration, limit int) any
	SearchToolsFunc func(ctx context.Context, q ToolQuery) any
	// ErrorsFunc lists recent failed tool calls for GET /api/v1/errors.
	ErrorsFunc   func(server, tool string, limit int) any
	CallToolFunc func(ctx context.Context, qualifiedName string, args json.RawMessage) (*mcp.CallToolResult, error)
	OnListen     func(boundAddr string)
	Logger       *slog.Logger
}

// BuildUpstreamHTTPHandler constructs the HTTP mux serving the MCP endpoint
// (Streamable HTTP or legacy SSE) alongside /healthz and /status observability endpoints.
func BuildUpstreamHTTPHandler(opts UpstreamOptions) (http.Handler, error) {
	if opts.Server == nil {
		return nil, fmt.Errorf("upstream MCP server is nil")
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	var mcpHandler http.Handler
	switch opts.Config.Transport {
	case config.TransportHTTP:
		mcpHandler = mcp.NewStreamableHTTPHandler(
			func(*http.Request) *mcp.Server { return opts.Server },
			&mcp.StreamableHTTPOptions{
				Logger: logger,
			},
		)
	case config.TransportSSE:
		mcpHandler = mcp.NewSSEHandler(
			func(*http.Request) *mcp.Server { return opts.Server },
			nil,
		)
	default:
		return nil, fmt.Errorf("transport %q is not an HTTP transport", opts.Config.Transport)
	}

	// Wrap MCP endpoint with mesh loop detection + hop propagation and optional bearer auth.
	protectedMCP := withMeshLoopGuard(opts.CellID, opts.MaxHops, withBearerAuth(opts.Config, mcpHandler))

	endpoint := opts.Config.Endpoint
	if endpoint == "" {
		if opts.Config.Transport == config.TransportSSE {
			endpoint = "/sse"
		} else {
			endpoint = "/mcp"
		}
	}
	if !strings.HasPrefix(endpoint, "/") {
		endpoint = "/" + endpoint
	}

	mux := http.NewServeMux()
	mux.Handle(endpoint, protectedMCP)
	// Also route subpath requests (e.g., SSE session message callbacks under endpoint/).
	if !strings.HasSuffix(endpoint, "/") {
		mux.Handle(endpoint+"/", protectedMCP)
	}

	// Dual-protocol gateway: when serving Streamable HTTP at /mcp, also expose Legacy SSE
	// at /sse on the same port so both modern and legacy MCP clients connect effortlessly.
	if opts.Config.Transport == config.TransportHTTP && endpoint != "/sse" {
		sseHandler := mcp.NewSSEHandler(func(*http.Request) *mcp.Server { return opts.Server }, nil)
		protectedSSE := withMeshLoopGuard(opts.CellID, opts.MaxHops, withBearerAuth(opts.Config, sseHandler))
		mux.Handle("/sse", protectedSSE)
		mux.Handle("/sse/", protectedSSE)
	}

	// Built-in Gateway Web Dashboard.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" && r.URL.Path != "/ui" {
			http.NotFound(w, r)
			return
		}
		nonce := newCSPNonce()
		h := w.Header()
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'nonce-"+nonce+"'; style-src 'unsafe-inline'; "+
			"connect-src 'self'; img-src 'self' data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		_, _ = w.Write([]byte(strings.Replace(dashboardHTML, "<script>", `<script nonce="`+nonce+`">`, 1)))
	})

	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":  "ok",
			"cell_id": opts.CellID,
		})
	})

	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		if !readAuthorized(r, opts.Config) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if opts.StatusFunc == nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"cell_id": opts.CellID})
			return
		}
		_ = json.NewEncoder(w).Encode(opts.StatusFunc())
	})

	// Metrics history (ring buffer of periodic samples) for dashboard trend charts.
	// ?window=<seconds> limits the result to recent samples.
	mux.HandleFunc("/api/v1/metrics/history", func(w http.ResponseWriter, r *http.Request) {
		if !readAuthorized(r, opts.Config) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var window time.Duration
		if raw := r.URL.Query().Get("window"); raw != "" {
			secs, err := strconv.Atoi(raw)
			if err != nil || secs < 0 {
				http.Error(w, "window must be a non-negative number of seconds", http.StatusBadRequest)
				return
			}
			window = time.Duration(secs) * time.Second
		}
		w.Header().Set("Content-Type", "application/json")
		if opts.HistoryFunc == nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"points": []any{}})
			return
		}
		_ = json.NewEncoder(w).Encode(opts.HistoryFunc(window))
	})

	// Recent activity (breaker, reconnects, registrations, routing changes): GET /api/v1/events?window=<s>&limit=<n>
	mux.HandleFunc("/api/v1/events", func(w http.ResponseWriter, r *http.Request) {
		if !readAuthorized(r, opts.Config) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		q := r.URL.Query()
		var window time.Duration
		limit := 0
		if raw := q.Get("window"); raw != "" {
			secs, err := strconv.Atoi(raw)
			if err != nil || secs < 0 {
				http.Error(w, "window must be a non-negative number of seconds", http.StatusBadRequest)
				return
			}
			window = time.Duration(secs) * time.Second
		}
		if raw := q.Get("limit"); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 0 {
				http.Error(w, "limit must be a non-negative integer", http.StatusBadRequest)
				return
			}
			limit = n
		}
		w.Header().Set("Content-Type", "application/json")
		if opts.EventsFunc == nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"events": []any{}})
			return
		}
		_ = json.NewEncoder(w).Encode(opts.EventsFunc(window, limit))
	})

	// Active Network Self-Registration API: POST /api/v1/register, DELETE /api/v1/register/{name}
	mux.HandleFunc("/api/v1/register", func(w http.ResponseWriter, r *http.Request) {
		if !adminAuthorized(r, opts.Config) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !controlAllowed(w, opts.Config) || !requireJSON(w, r) {
			return
		}
		if opts.RegisterFunc == nil {
			http.Error(w, "registration not enabled", http.StatusNotImplemented)
			return
		}
		var req struct {
			config.ServerConfig
			TTLSeconds int `json:"ttl_seconds"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
			http.Error(w, fmt.Sprintf("invalid JSON body: %v", err), http.StatusBadRequest)
			return
		}
		ttl := time.Duration(req.TTLSeconds) * time.Second
		if err := opts.RegisterFunc(req.ServerConfig, ttl); err != nil {
			status := http.StatusBadRequest
			switch {
			case errors.Is(err, ErrConflict):
				status = http.StatusConflict
			case errors.Is(err, ErrUnavailable):
				status = http.StatusServiceUnavailable
				w.Header().Set("Retry-After", "1")
			}
			http.Error(w, err.Error(), status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "registered",
			"name":   req.ServerConfig.Name,
		})
	})

	mux.HandleFunc("/api/v1/register/", func(w http.ResponseWriter, r *http.Request) {
		if !adminAuthorized(r, opts.Config) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodDelete {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !controlAllowed(w, opts.Config) {
			return
		}
		if opts.UnregisterFunc == nil {
			http.Error(w, "unregistration not enabled", http.StatusNotImplemented)
			return
		}
		name := strings.TrimPrefix(r.URL.Path, "/api/v1/register/")
		if name == "" {
			http.Error(w, "server name required", http.StatusBadRequest)
			return
		}
		if err := opts.UnregisterFunc(name); err != nil {
			status := http.StatusNotFound
			if errors.Is(err, ErrUnavailable) {
				status = http.StatusServiceUnavailable
				w.Header().Set("Retry-After", "1")
			}
			http.Error(w, err.Error(), status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "unregistered",
			"name":   name,
		})
	})

	// Reconnect a server now instead of waiting out its backoff: POST /api/v1/servers/{name}/retry
	mux.HandleFunc("POST /api/v1/servers/{name}/retry", func(w http.ResponseWriter, r *http.Request) {
		if !adminAuthorized(r, opts.Config) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if !controlAllowed(w, opts.Config) || !requireJSON(w, r) {
			return
		}
		if opts.RetryFunc == nil {
			http.Error(w, "retry not enabled", http.StatusNotImplemented)
			return
		}
		name := r.PathValue("name")
		if err := opts.RetryFunc(name); err != nil {
			status := http.StatusNotFound
			if errors.Is(err, ErrNotWaiting) {
				status = http.StatusConflict
			}
			http.Error(w, err.Error(), status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "retrying", "name": name})
	})

	// Unified Tool Catalog Search API (powers Dashboard & external inspectors).
	mux.HandleFunc("/api/v1/tools", func(w http.ResponseWriter, r *http.Request) {
		if !readAuthorized(r, opts.Config) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if opts.SearchToolsFunc == nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"tools": []any{}})
			return
		}
		params := r.URL.Query()
		tq := ToolQuery{Query: params.Get("q"), Name: params.Get("name"), Limit: 50, Schema: params.Get("schema") != "0"}
		if rawLimit := params.Get("limit"); rawLimit != "" {
			var parsed int
			if _, err := fmt.Sscanf(rawLimit, "%d", &parsed); err == nil && parsed > 0 {
				tq.Limit = min(parsed, 5000)
			}
		}
		_ = json.NewEncoder(w).Encode(opts.SearchToolsFunc(r.Context(), tq))
	})

	// Recent failed tool calls with their full error text, for the dashboard drill-down.
	mux.HandleFunc("/api/v1/errors", func(w http.ResponseWriter, r *http.Request) {
		if !readAuthorized(r, opts.Config) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		q := r.URL.Query()
		limit := 0
		if raw := q.Get("limit"); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 0 {
				http.Error(w, "limit must be a non-negative integer", http.StatusBadRequest)
				return
			}
			limit = n
		}
		w.Header().Set("Content-Type", "application/json")
		if opts.ErrorsFunc == nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"errors": []any{}})
			return
		}
		_ = json.NewEncoder(w).Encode(opts.ErrorsFunc(q.Get("server"), q.Get("tool"), limit))
	})

	// Live Tool Execution API (for Dashboard testing & REST bridges).
	mux.HandleFunc("/api/v1/tools/call", func(w http.ResponseWriter, r *http.Request) {
		if !adminAuthorized(r, opts.Config) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !controlAllowed(w, opts.Config) || !requireJSON(w, r) {
			return
		}
		if opts.CallToolFunc == nil {
			http.Error(w, "tool call not enabled", http.StatusNotImplemented)
			return
		}
		var req struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&req); err != nil {
			http.Error(w, fmt.Sprintf("invalid JSON: %v", err), http.StatusBadRequest)
			return
		}
		res, err := opts.CallToolFunc(r.Context(), req.Name, req.Arguments)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(res)
	})

	guard := newRequestGuard(opts.Config.Address, opts.Config.AllowedHosts, opts.Config.AllowedOrigins)
	return guard.wrap(mux), nil
}

// controlAllowed reports whether state-changing control endpoints (tool execution and
// server registration) may run. Without auth_token they are disabled unless the operator
// explicitly opts in with allow_unauthenticated_control.
func controlAllowed(w http.ResponseWriter, cfg config.UpstreamConfig) bool {
	if cfg.AuthToken != "" || cfg.AllowUnauthenticatedControl {
		return true
	}
	http.Error(w, "control API disabled: set upstream.auth_token (or -auth-token / CELL_AUTH_TOKEN), or opt in with upstream.allow_unauthenticated_control / -allow-unauthenticated-control", http.StatusForbidden)
	return false
}

// ServeUpstream starts the configured upstream transport and blocks until ctx is cancelled
// or a fatal transport error occurs.
func ServeUpstream(ctx context.Context, opts UpstreamOptions) error {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	switch opts.Config.Transport {
	case config.TransportStdio:
		logger.Info("serving upstream MCP over stdio", "cell_id", opts.CellID)
		err := opts.Server.Run(ctx, &mcp.StdioTransport{})
		if errors.Is(err, context.Canceled) {
			return nil
		}
		return err

	case config.TransportHTTP, config.TransportSSE:
		handler, err := BuildUpstreamHTTPHandler(opts)
		if err != nil {
			return err
		}
		ln, err := net.Listen("tcp", opts.Config.Address)
		if err != nil {
			return fmt.Errorf("listening on %s: %w", opts.Config.Address, err)
		}
		if opts.OnListen != nil {
			opts.OnListen(ln.Addr().String())
		}
		srv := &http.Server{
			Handler:           handler,
			ReadHeaderTimeout: 10 * time.Second,
		}
		logger.Info("serving upstream MCP over HTTP",
			"cell_id", opts.CellID,
			"transport", opts.Config.Transport,
			"addr", ln.Addr().String(),
			"endpoint", opts.Config.Endpoint,
		)
		if opts.Config.AuthToken == "" && opts.Config.PeerToken == "" && isNonLoopbackAddr(ln.Addr().String()) {
			logger.Warn("HTTP gateway is exposed on a non-loopback address without auth_token (insecure_no_auth is set); anyone who can reach this address can use the gateway",
				"addr", ln.Addr().String(),
			)
		}

		errCh := make(chan error, 1)
		go func() {
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- err
				return
			}
			errCh <- nil
		}()

		select {
		case <-ctx.Done():
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutdownCtx)
			return <-errCh
		case err := <-errCh:
			return err
		}

	default:
		return fmt.Errorf("unsupported upstream transport %q", opts.Config.Transport)
	}
}

func withBearerAuth(cfg config.UpstreamConfig, next http.Handler) http.Handler {
	if cfg.AuthToken == "" && cfg.PeerToken == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !readAuthorized(r, cfg) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="cell-mcp"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isNonLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && !ip.IsLoopback()
}

// readAuthorized reports whether r may use the MCP endpoint and the read-only API.
// Both the operator token (upstream.auth_token) and the mesh peer token
// (mesh.auth_token, when mesh is enabled) are accepted. With neither configured the
// listener is open, which ValidateExposure only allows on loopback.
func readAuthorized(r *http.Request, cfg config.UpstreamConfig) bool {
	if cfg.AuthToken == "" && cfg.PeerToken == "" {
		return true
	}
	if cfg.AuthToken != "" && checkBearer(r, cfg.AuthToken) {
		return true
	}
	return cfg.PeerToken != "" && checkBearer(r, cfg.PeerToken)
}

// adminAuthorized reports whether r may use state-changing control endpoints
// (register, unregister, retry, tools/call). Only the operator token counts: the mesh
// token is handed to every peer, so it must not grant control over this Cell.
func adminAuthorized(r *http.Request, cfg config.UpstreamConfig) bool {
	if cfg.AuthToken == "" {
		// No operator token: controlAllowed decides (disabled unless explicitly opened),
		// but a configured peer token still has to be presented.
		return readAuthorized(r, cfg)
	}
	return checkBearer(r, cfg.AuthToken)
}

func checkBearer(r *http.Request, expected string) bool {
	authz := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(authz, prefix) {
		return false
	}
	provided := strings.TrimPrefix(authz, prefix)
	return subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) == 1
}

func withMeshLoopGuard(cellID string, maxHops int, next http.Handler) http.Handler {
	if cellID == "" {
		return next
	}
	if maxHops <= 0 {
		maxHops = mesh.DefaultMaxHops
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hops := mesh.ParseHops(r.Header.Get(mesh.HopHeader))
		if mesh.CheckLoop(hops, cellID, maxHops) {
			http.Error(w, fmt.Sprintf("mesh routing loop detected for cell %s (hops=%s)", cellID, mesh.FormatHops(hops)), http.StatusLoopDetected)
			return
		}
		if len(hops) > 0 {
			r = r.WithContext(mesh.WithIncomingHops(r.Context(), hops))
		}
		next.ServeHTTP(w, r)
	})
}
