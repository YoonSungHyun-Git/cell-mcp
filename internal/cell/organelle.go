package cell

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/health"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/membrane"
)

// OrganelleState represents the operational lifecycle of a managed downstream MCP server.
type OrganelleState string

const (
	StateConnecting OrganelleState = "connecting"
	StateHealthy    OrganelleState = "healthy"
	StateDegraded   OrganelleState = "degraded"
	StateIsolated   OrganelleState = "isolated"
	StateStopped    OrganelleState = "stopped"
)

// OrganelleStatus is an observability snapshot for a single downstream MCP server.
type OrganelleStatus struct {
	Name          string               `json:"name"`
	Source        string               `json:"source,omitempty"`
	Transport     config.TransportType `json:"transport"`
	IsPeer        bool                 `json:"is_peer,omitempty"`
	State         OrganelleState       `json:"state"`
	ToolCount     int                  `json:"tool_count"`
	ResourceCount int                  `json:"resource_count"`
	PromptCount   int                  `json:"prompt_count"`
	Restarts      int                  `json:"restarts"`
	LastError     string               `json:"last_error,omitempty"`
	LastSyncedAt  time.Time            `json:"last_synced_at,omitempty"`
	NextRetryAt   *time.Time           `json:"next_retry_at,omitempty"`
	LeaseEndsAt   *time.Time           `json:"lease_ends_at,omitempty"`
	// Exhausted is true when the server stopped after health.restart.max_retries. It no
	// longer reconnects on its own; POST /api/v1/servers/{name}/retry restarts it.
	Exhausted bool `json:"exhausted,omitempty"`
	// Trust is how much the gateway trusts this server, from how it was found.
	Trust   config.TrustLevel   `json:"trust"`
	Breaker health.BreakerStats `json:"breaker"`
	// Endpoint says where the server runs: the URL without credentials or query for HTTP
	// and SSE, or the command name (without arguments) for stdio.
	Endpoint string `json:"endpoint,omitempty"`
	// ServerName and ServerVersion are what the server reported when it connected.
	ServerName    string `json:"server_name,omitempty"`
	ServerVersion string `json:"server_version,omitempty"`
}

// safeEndpoint describes where a server runs without exposing secrets: arguments, URL
// credentials, query strings and fragments are left out.
func safeEndpoint(cfg config.ServerConfig) string {
	if cfg.Transport == config.TransportStdio {
		// Configs may use either separator whatever the host OS, so split on both.
		cmd := strings.TrimSpace(cfg.Command)
		return cmd[strings.LastIndexAny(cmd, `/\`)+1:]
	}
	u, err := url.Parse(strings.TrimSpace(cfg.URL))
	if err != nil || u.Host == "" {
		return ""
	}
	u.User, u.RawQuery, u.Fragment, u.ForceQuery = nil, "", "", false
	return u.String()
}

// TransportFactory allows tests to inject custom transports (e.g. in-memory transports).
type TransportFactory func(cfg config.ServerConfig, cellID string, logger *slog.Logger) (mcp.Transport, error)

type organelleCallbacks struct {
	onSync       func(serverName string, tools []*mcp.Tool, resources []*mcp.Resource, prompts []*mcp.Prompt)
	onDisconnect func(serverName string)
	onEvent      func(serverName, kind, text string)
}

// Organelle supervises a single downstream MCP server with circuit breaking,
// periodic ping health checks, dynamic list-change syncing, and self-healing restarts.
type Organelle struct {
	cfg              config.ServerConfig
	source           string
	healthCfg        config.HealthConfig
	cellID           string
	cellName         string
	cellVersion      string
	logger           *slog.Logger
	transportFactory TransportFactory
	callbacks        organelleCallbacks

	breaker *health.CircuitBreaker
	backoff health.Backoff

	mu            sync.RWMutex
	session       *mcp.ClientSession
	sessionCancel context.CancelFunc
	state         OrganelleState
	restarts      int
	lastErr       string
	serverName    string
	serverVersion string
	lastSyncedAt  time.Time
	toolCount     int
	resourceCount int
	promptCount   int

	refreshCh   chan struct{}
	reconnectCh chan struct{}
	retryCh     chan struct{}
	nextRetryAt time.Time

	cancel context.CancelFunc
	done   chan struct{}

	// exhausted is set when the supervisor gave up after health.restart.max_retries.
	// Such an organelle no longer reconnects on its own; see Exhausted.
	exhausted atomic.Bool
}

func newOrganelle(
	srvCfg config.ServerConfig,
	source string,
	healthCfg config.HealthConfig,
	cellID, cellName, cellVersion string,
	logger *slog.Logger,
	factory TransportFactory,
	callbacks organelleCallbacks,
) *Organelle {
	if factory == nil {
		factory = membrane.BuildDownstreamTransport
	}
	if logger == nil {
		logger = slog.Default()
	}
	if source == "" {
		source = "manual"
	}
	return &Organelle{
		cfg:              srvCfg,
		source:           source,
		healthCfg:        healthCfg,
		cellID:           cellID,
		cellName:         cellName,
		cellVersion:      cellVersion,
		logger:           logger.With("server", srvCfg.Name, "source", source, "transport", srvCfg.Transport),
		transportFactory: factory,
		callbacks:        callbacks,
		breaker: health.NewCircuitBreaker(
			healthCfg.CircuitBreaker.FailureThreshold,
			healthCfg.CircuitBreaker.RecoveryTimeout,
		),
		backoff:     health.NewBackoff(healthCfg.Restart.InitialBackoff, healthCfg.Restart.MaxBackoff),
		state:       StateConnecting,
		refreshCh:   make(chan struct{}, 1),
		reconnectCh: make(chan struct{}, 1),
		retryCh:     make(chan struct{}, 1),
	}
}

// Start launches the background homeostasis supervisor loop for this organelle.
func (o *Organelle) Start(parentCtx context.Context) {
	ctx, cancel := context.WithCancel(parentCtx)
	o.cancel = cancel
	o.done = make(chan struct{})
	go o.supervise(ctx)
}

// Stop cancels the supervisor loop and waits for graceful shutdown of the downstream connection.
func (o *Organelle) Stop() {
	if o.cancel != nil {
		o.cancel()
	}
	if o.done != nil {
		<-o.done
	}
}

// Status returns a thread-safe observability snapshot of this organelle.
func (o *Organelle) Status() OrganelleStatus {
	o.mu.RLock()
	defer o.mu.RUnlock()
	st := OrganelleStatus{
		Name:          o.cfg.Name,
		Source:        o.source,
		Transport:     o.cfg.Transport,
		IsPeer:        o.cfg.IsPeer,
		State:         o.state,
		ToolCount:     o.toolCount,
		ResourceCount: o.resourceCount,
		PromptCount:   o.promptCount,
		Restarts:      o.restarts,
		LastError:     o.lastErr,
		LastSyncedAt:  o.lastSyncedAt,
		Breaker:       o.breaker.Stats(),
		Exhausted:     o.exhausted.Load(),
		Trust:         o.trust(),
		Endpoint:      safeEndpoint(o.cfg),
		ServerName:    o.serverName,
		ServerVersion: o.serverVersion,
	}
	if !o.nextRetryAt.IsZero() {
		t := o.nextRetryAt
		st.NextRetryAt = &t
	}
	return st
}

// CallTool routes a tool invocation to the downstream MCP server through the CircuitBreaker.
func (o *Organelle) CallTool(ctx context.Context, originalName string, rawArgs json.RawMessage) (*mcp.CallToolResult, error) {
	if !o.breaker.Allow() {
		return nil, fmt.Errorf("downstream server %q is isolated by circuit breaker (state=%s)", o.cfg.Name, o.breaker.State())
	}

	session := o.activeSession()
	if session == nil {
		o.breaker.RecordFailure()
		return nil, fmt.Errorf("downstream server %q is not connected", o.cfg.Name)
	}

	callCtx, cancel := context.WithTimeout(ctx, o.callTimeout())
	defer cancel()

	var args any = map[string]any{}
	if len(rawArgs) > 0 {
		var parsed map[string]any
		if err := json.Unmarshal(rawArgs, &parsed); err == nil && parsed != nil {
			args = parsed
		} else {
			args = rawArgs
		}
	}

	res, err := session.CallTool(callCtx, &mcp.CallToolParams{
		Name:      originalName,
		Arguments: args,
	})
	if err != nil {
		o.handleRPCErr("CallTool", err)
		return nil, fmt.Errorf("calling %s.%s: %w", o.cfg.Name, originalName, err)
	}

	o.breaker.RecordSuccess()
	return res, nil
}

// ReadResource routes a resource read request to the downstream MCP server.
func (o *Organelle) ReadResource(ctx context.Context, originalURI string) (*mcp.ReadResourceResult, error) {
	if !o.breaker.Allow() {
		return nil, fmt.Errorf("downstream server %q is isolated by circuit breaker (state=%s)", o.cfg.Name, o.breaker.State())
	}

	session := o.activeSession()
	if session == nil {
		o.breaker.RecordFailure()
		return nil, fmt.Errorf("downstream server %q is not connected", o.cfg.Name)
	}

	callCtx, cancel := context.WithTimeout(ctx, o.callTimeout())
	defer cancel()

	res, err := session.ReadResource(callCtx, &mcp.ReadResourceParams{URI: originalURI})
	if err != nil {
		o.handleRPCErr("ReadResource", err)
		return nil, fmt.Errorf("reading resource %s from %s: %w", originalURI, o.cfg.Name, err)
	}

	o.breaker.RecordSuccess()
	return res, nil
}

// GetPrompt routes a prompt get request to the downstream MCP server.
func (o *Organelle) GetPrompt(ctx context.Context, originalName string, args map[string]string) (*mcp.GetPromptResult, error) {
	if !o.breaker.Allow() {
		return nil, fmt.Errorf("downstream server %q is isolated by circuit breaker (state=%s)", o.cfg.Name, o.breaker.State())
	}

	session := o.activeSession()
	if session == nil {
		o.breaker.RecordFailure()
		return nil, fmt.Errorf("downstream server %q is not connected", o.cfg.Name)
	}

	callCtx, cancel := context.WithTimeout(ctx, o.callTimeout())
	defer cancel()

	res, err := session.GetPrompt(callCtx, &mcp.GetPromptParams{
		Name:      originalName,
		Arguments: args,
	})
	if err != nil {
		o.handleRPCErr("GetPrompt", err)
		return nil, fmt.Errorf("getting prompt %s.%s: %w", o.cfg.Name, originalName, err)
	}

	o.breaker.RecordSuccess()
	return res, nil
}

func (o *Organelle) supervise(ctx context.Context) {
	defer close(o.done)
	defer func() {
		o.setState(StateStopped, "")
		if o.callbacks.onDisconnect != nil {
			o.callbacks.onDisconnect(o.cfg.Name)
		}
	}()

	attempt := 0
	for {
		if ctx.Err() != nil {
			return
		}

		o.setState(StateConnecting, "")
		session, sessionCancel, err := o.connect(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			opened := o.breaker.RecordFailure()
			o.setState(StateIsolated, err.Error())
			o.logger.Warn("failed to connect to downstream server", "attempt", attempt+1, "err", err)
			switch {
			case opened:
				o.emit(EventKindBreaker, fmt.Sprintf("circuit opened after %d failed connection attempts: %v", o.breaker.Stats().ConsecutiveFailures, err))
			case attempt == 0:
				o.emit(EventKindRestart, fmt.Sprintf("could not connect: %v", err))
			default:
				o.emit(EventKindRestart, fmt.Sprintf("reconnect attempt %d failed: %v", attempt+1, err))
			}

			if o.healthCfg.Restart.MaxRetries > 0 && attempt+1 >= o.healthCfg.Restart.MaxRetries {
				o.logger.Error("downstream server exhausted max retries; stopping organelle", "max_retries", o.healthCfg.Restart.MaxRetries)
				o.emit(EventKindRestart, fmt.Sprintf("stopped after %d failed attempts; it restarts when rediscovered or retried", attempt+1))
				o.exhausted.Store(true)
				return
			}

			delay := o.backoff.Next(attempt)
			attempt++
			o.incrementRestarts()
			if !o.waitRetry(ctx, delay) {
				return
			}
			continue
		}

		// Connected: reset breaker and sync initial capabilities.
		attempt = 0
		o.breaker.Reset()
		o.setSession(session, sessionCancel)

		if err := o.syncCapabilities(ctx, session); err != nil {
			o.logger.Warn("initial capability sync failed; reconnecting", "err", err)
			o.emit(EventKindRestart, fmt.Sprintf("connected but could not list capabilities: %v", err))
			o.teardownSession(session, sessionCancel, err.Error())
			o.incrementRestarts()
			if !o.waitRetry(ctx, o.backoff.Next(attempt)) {
				return
			}
			attempt++
			continue
		}

		o.setState(StateHealthy, "")
		o.emit(EventKindHealth, "connected with "+countPhrase(o.toolCountSnapshot(), "tool")+", "+
			countPhrase(o.resourceCountSnapshot(), "resource")+", "+countPhrase(o.promptCountSnapshot(), "prompt"))
		o.logger.Info("downstream organelle healthy",
			"tools", o.toolCountSnapshot(),
			"resources", o.resourceCountSnapshot(),
			"prompts", o.promptCountSnapshot(),
		)

		// Monitor connection liveness, periodic pings, and dynamic list_changed events.
		reason := o.monitorSession(ctx, session)
		o.teardownSession(session, sessionCancel, reason)

		if ctx.Err() != nil {
			return
		}

		o.breaker.ForceOpen()
		o.setState(StateIsolated, reason)
		o.incrementRestarts()
		o.emit(EventKindBreaker, "connection lost, circuit opened: "+reason)

		if o.healthCfg.Restart.MaxRetries > 0 && attempt+1 >= o.healthCfg.Restart.MaxRetries {
			o.logger.Error("downstream server exhausted max retries after disconnect", "max_retries", o.healthCfg.Restart.MaxRetries)
			o.emit(EventKindRestart, "stopped after too many reconnects; it restarts when rediscovered or retried")
			o.exhausted.Store(true)
			return
		}

		delay := o.backoff.Next(attempt)
		attempt++
		o.logger.Warn("downstream organelle disconnected; scheduling self-healing restart",
			"reason", reason,
			"retry_in", delay,
		)
		if !o.waitRetry(ctx, delay) {
			return
		}
	}
}

func (o *Organelle) connect(ctx context.Context) (*mcp.ClientSession, context.CancelFunc, error) {
	transport, err := o.transportFactory(o.cfg, o.cellID, o.logger)
	if err != nil {
		return nil, nil, fmt.Errorf("building transport: %w", err)
	}

	client := mcp.NewClient(
		&mcp.Implementation{
			Name:    o.cellName,
			Version: o.cellVersion,
		},
		&mcp.ClientOptions{
			Logger: o.logger,
			ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) {
				o.triggerRefresh()
			},
			ResourceListChangedHandler: func(context.Context, *mcp.ResourceListChangedRequest) {
				o.triggerRefresh()
			},
			PromptListChangedHandler: func(context.Context, *mcp.PromptListChangedRequest) {
				o.triggerRefresh()
			},
		},
	)

	// Keep sessionCtx alive for the full session lifetime because transports like
	// SSEClientTransport bind their persistent GET stream directly to the Connect ctx.
	// Enforce ConnectTimeout using a one-shot timer that is disarmed on success.
	sessionCtx, sessionCancel := context.WithCancel(ctx)
	connectTimer := time.AfterFunc(o.healthCfg.ConnectTimeout, sessionCancel)
	session, err := client.Connect(sessionCtx, transport, nil)
	if !connectTimer.Stop() {
		sessionCancel()
		if session != nil {
			_ = session.Close()
		}
		if err != nil {
			return nil, nil, err
		}
		return nil, nil, fmt.Errorf("connecting timed out after %s", o.healthCfg.ConnectTimeout)
	}
	if err != nil {
		sessionCancel()
		return nil, nil, err
	}
	return session, sessionCancel, nil
}

func (o *Organelle) monitorSession(ctx context.Context, session *mcp.ClientSession) string {
	waitCh := make(chan error, 1)
	go func() {
		waitCh <- session.Wait()
	}()

	ticker := time.NewTicker(o.healthCfg.CheckInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return "context cancelled"
		case err := <-waitCh:
			if err == nil {
				return "downstream connection closed"
			}
			return fmt.Sprintf("downstream connection closed: %v", err)
		case <-o.reconnectCh:
			return "circuit breaker triggered self-healing reconnect"
		case <-o.refreshCh:
			if err := o.syncCapabilities(ctx, session); err != nil {
				o.logger.Warn("dynamic capability refresh failed", "err", err)
			}
		case <-ticker.C:
			pingCtx, cancel := context.WithTimeout(ctx, minDuration(o.healthCfg.CheckInterval, 5*time.Second))
			err := pingErr(session.Ping(pingCtx, nil))
			cancel()
			if err != nil {
				o.logger.Warn("health ping failed", "err", err)
				opened := o.breaker.RecordFailure()
				if opened || errors.Is(err, mcp.ErrConnectionClosed) {
					return fmt.Sprintf("health ping failed: %v", err)
				}
				if o.Status().State != StateDegraded {
					o.emit(EventKindHealth, fmt.Sprintf("health ping failed, marked degraded: %v", err))
				}
				o.setState(StateDegraded, err.Error())
			} else {
				o.breaker.RecordSuccess()
				if o.Status().State == StateDegraded {
					o.emit(EventKindHealth, "health ping succeeded again, back to healthy")
				}
				o.setState(StateHealthy, "")
			}
		}
	}
}

func (o *Organelle) syncCapabilities(ctx context.Context, session *mcp.ClientSession) error {
	syncCtx, cancel := context.WithTimeout(ctx, o.callTimeout())
	defer cancel()

	var caps *mcp.ServerCapabilities
	if initRes := session.InitializeResult(); initRes != nil {
		caps = initRes.Capabilities
		if initRes.ServerInfo != nil {
			o.mu.Lock()
			o.serverName, o.serverVersion = initRes.ServerInfo.Name, initRes.ServerInfo.Version
			o.mu.Unlock()
		}
	}

	var tools []*mcp.Tool
	if caps == nil || caps.Tools != nil {
		for tool, err := range session.Tools(syncCtx, nil) {
			if err != nil {
				return fmt.Errorf("listing tools: %w", err)
			}
			tools = append(tools, tool)
		}
	}

	var resources []*mcp.Resource
	if caps == nil || caps.Resources != nil {
		for res, err := range session.Resources(syncCtx, nil) {
			if err != nil {
				// Some servers advertise partial capabilities; log and continue if resources fail.
				if caps == nil {
					o.logger.Debug("downstream does not support resources/list", "err", err)
					break
				}
				return fmt.Errorf("listing resources: %w", err)
			}
			resources = append(resources, res)
		}
	}

	var prompts []*mcp.Prompt
	if caps == nil || caps.Prompts != nil {
		for prompt, err := range session.Prompts(syncCtx, nil) {
			if err != nil {
				if caps == nil {
					o.logger.Debug("downstream does not support prompts/list", "err", err)
					break
				}
				return fmt.Errorf("listing prompts: %w", err)
			}
			prompts = append(prompts, prompt)
		}
	}

	o.mu.Lock()
	o.toolCount = len(tools)
	o.resourceCount = len(resources)
	o.promptCount = len(prompts)
	o.lastSyncedAt = time.Now()
	o.mu.Unlock()

	if o.callbacks.onSync != nil {
		o.callbacks.onSync(o.cfg.Name, tools, resources, prompts)
	}
	return nil
}

func (o *Organelle) teardownSession(session *mcp.ClientSession, sessionCancel context.CancelFunc, reason string) {
	o.mu.Lock()
	if o.session == session {
		o.session = nil
		o.sessionCancel = nil
	}
	o.toolCount = 0
	o.resourceCount = 0
	o.promptCount = 0
	if reason != "" {
		o.lastErr = reason
	}
	o.mu.Unlock()

	if o.callbacks.onDisconnect != nil {
		o.callbacks.onDisconnect(o.cfg.Name)
	}
	if session != nil {
		_ = session.Close()
	}
	if sessionCancel != nil {
		sessionCancel()
	}
}

func (o *Organelle) handleRPCErr(op string, err error) {
	o.logger.Warn("downstream RPC error", "op", op, "err", err)
	opened := o.breaker.RecordFailure()
	if opened || errors.Is(err, mcp.ErrConnectionClosed) {
		o.triggerReconnect()
	}
}

func (o *Organelle) triggerRefresh() {
	select {
	case o.refreshCh <- struct{}{}:
	default:
	}
}

func (o *Organelle) triggerReconnect() {
	select {
	case o.reconnectCh <- struct{}{}:
	default:
	}
}

func (o *Organelle) activeSession() *mcp.ClientSession {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.session
}

func (o *Organelle) setSession(s *mcp.ClientSession, cancel context.CancelFunc) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.session = s
	o.sessionCancel = cancel
}

func (o *Organelle) setState(state OrganelleState, lastErr string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.state = state
	if lastErr != "" || state == StateHealthy {
		o.lastErr = lastErr
	}
}

func (o *Organelle) emit(kind, text string) {
	if o.callbacks.onEvent != nil {
		o.callbacks.onEvent(o.cfg.Name, kind, truncateText(text, 240))
	}
}

func (o *Organelle) incrementRestarts() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.restarts++
}

func (o *Organelle) toolCountSnapshot() int {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.toolCount
}

func (o *Organelle) resourceCountSnapshot() int {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.resourceCount
}

func (o *Organelle) promptCountSnapshot() int {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.promptCount
}

func (o *Organelle) callTimeout() time.Duration {
	if o.cfg.Timeout > 0 {
		return o.cfg.Timeout
	}
	return o.healthCfg.CallTimeout
}

// pingErr treats a "method not found" reply to ping as success. Some servers do not
// implement the optional ping method, but answering the request at all shows the
// connection and the server are alive; counting it as a failure made the circuit
// breaker restart such servers every few health intervals.
func pingErr(err error) error {
	var rpcErr *jsonrpc.Error
	if errors.As(err, &rpcErr) && rpcErr.Code == jsonrpc.CodeMethodNotFound {
		return nil
	}
	return err
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

// waitRetry sleeps for the backoff delay before the next reconnect attempt. It returns
// early when RetryNow is called, and false only when ctx is cancelled.
func (o *Organelle) waitRetry(ctx context.Context, d time.Duration) bool {
	// Drop a retry request that arrived while the server was connected.
	select {
	case <-o.retryCh:
	default:
	}
	o.mu.Lock()
	o.nextRetryAt = time.Now().Add(d)
	o.mu.Unlock()
	defer func() {
		o.mu.Lock()
		o.nextRetryAt = time.Time{}
		o.mu.Unlock()
	}()

	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	case <-o.retryCh:
		o.logger.Info("reconnect requested; skipping remaining backoff")
		return true
	}
}

// trust returns the server's trust level, derived from its source when unset.
func (o *Organelle) trust() config.TrustLevel {
	if o.cfg.Trust != "" {
		return o.cfg.Trust
	}
	return config.TrustForSource(o.source)
}

// Exhausted reports whether the supervisor stopped for good after using up
// health.restart.max_retries. An exhausted organelle must be replaced to reconnect.
func (o *Organelle) Exhausted() bool { return o.exhausted.Load() }

// RetryNow asks the supervisor to skip the rest of its current backoff and reconnect.
// It reports whether the organelle was waiting to reconnect.
func (o *Organelle) RetryNow() bool {
	o.mu.RLock()
	waiting := !o.nextRetryAt.IsZero()
	o.mu.RUnlock()
	if !waiting {
		return false
	}
	select {
	case o.retryCh <- struct{}{}:
	default:
	}
	return true
}
