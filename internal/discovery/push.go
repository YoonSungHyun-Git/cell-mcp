package discovery

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

// ErrBusy is returned when a registration change cannot be queued because the event
// channel is full. The change is rolled back, so the caller can safely retry.
var ErrBusy = errors.New("registration queue is full; retry shortly")

// PushProvider allows any MCP server, sidecar, or user on the network to dynamically
// register and heartbeat itself via HTTP (`POST /api/v1/register`, `DELETE /api/v1/register/{name}`).
type PushProvider struct {
	mu      sync.Mutex
	entries map[string]pushEntry
	out     chan Event
	logger  *slog.Logger

	// reapInterval is how often expired TTL leases are evicted (default 1s; tests shorten it).
	reapInterval time.Duration
}

type pushEntry struct {
	server    config.ServerConfig
	expiresAt time.Time // zero means persistent (no TTL expiration)
}

// NewPushProvider constructs an active self-registration discovery provider.
func NewPushProvider(logger *slog.Logger) *PushProvider {
	if logger == nil {
		logger = slog.Default()
	}
	return &PushProvider{
		entries: make(map[string]pushEntry),
		out:     make(chan Event, 64),
		logger:  logger.With("provider", "register-api"),

		reapInterval: time.Second,
	}
}

func (p *PushProvider) Name() string { return "register-api" }

// Trust reports the trust level of servers this provider finds.
func (p *PushProvider) Trust() config.TrustLevel { return config.TrustRegistered }

func (p *PushProvider) Start(ctx context.Context) (<-chan Event, error) {
	go p.reapLoop(ctx)
	return p.out, nil
}

// Register adds or refreshes a dynamically registered remote MCP server.
// Only remote http/sse transports are permitted over the network registration API
// to prevent arbitrary local command execution (RCE) via stdio.
// If ttl > 0, the server is automatically evicted unless refreshed before expiration.
func (p *PushProvider) Register(srv config.ServerConfig, ttl time.Duration) error {
	if srv.Transport == "" {
		if srv.URL != "" {
			srv.Transport = config.TransportHTTP
		} else {
			return fmt.Errorf("register API requires a remote http/sse url (stdio subprocesses are not allowed over HTTP API)")
		}
	}
	if srv.Transport == config.TransportStdio {
		return fmt.Errorf("register API does not allow stdio transport; configure local stdio servers via config file or plugin directory")
	}
	if err := config.ValidateServerConfig(srv); err != nil {
		return err
	}

	var expires time.Time
	if ttl > 0 {
		expires = time.Now().Add(ttl)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	prev, existed := p.entries[srv.Name]
	if existed && prev.server.Equal(srv) {
		// Heartbeat refresh only: no need to restart organelle.
		p.entries[srv.Name] = pushEntry{server: srv, expiresAt: expires}
		return nil
	}
	evType := EventAdded
	if existed {
		evType = EventUpdated
	}
	// Queue the event before recording the entry: if the queue is full the caller gets
	// ErrBusy and nothing changes, instead of a success whose event was dropped.
	if !p.tryEmit(Event{Type: evType, Source: p.Name(), Server: srv}) {
		return ErrBusy
	}
	p.entries[srv.Name] = pushEntry{server: srv, expiresAt: expires}
	p.logger.Info("registered MCP server via API", "server", srv.Name, "transport", srv.Transport, "ttl", ttl)
	return nil
}

// ExpiresAt reports when a registration lease ends. ok is false for unknown or persistent entries.
func (p *PushProvider) ExpiresAt(name string) (expires time.Time, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, found := p.entries[name]
	if !found || e.expiresAt.IsZero() {
		return time.Time{}, false
	}
	return e.expiresAt, true
}

// Unregister immediately removes a dynamically registered MCP server.
func (p *PushProvider) Unregister(name string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	existing, ok := p.entries[name]
	if !ok {
		return fmt.Errorf("%w: registered server %q not found", ErrNotRegistered, name)
	}
	if !p.tryEmit(Event{Type: EventRemoved, Source: p.Name(), Server: existing.server}) {
		return ErrBusy
	}
	delete(p.entries, name)
	p.logger.Info("unregistered MCP server via API", "server", name)
	return nil
}

// ErrNotRegistered is returned by Unregister for a name that was not registered through the API.
var ErrNotRegistered = errors.New("not registered through the API")

func (p *PushProvider) reapLoop(ctx context.Context) {
	ticker := time.NewTicker(p.reapInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			p.reapExpired(now)
		}
	}
}

// reapExpired removes leases that ended before now. A lease whose removal event cannot be
// queued stays in place and is retried on the next tick, so no removal is lost.
func (p *PushProvider) reapExpired(now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for name, entry := range p.entries {
		if entry.expiresAt.IsZero() || !now.After(entry.expiresAt) {
			continue
		}
		if !p.tryEmit(Event{Type: EventRemoved, Source: p.Name(), Server: entry.server}) {
			p.logger.Warn("register-api event queue full; will retry lease expiry", "server", name)
			continue
		}
		delete(p.entries, name)
		p.logger.Info("evicted expired self-registered server", "server", name)
	}
}

// tryEmit queues ev without blocking and reports whether it was queued.
func (p *PushProvider) tryEmit(ev Event) bool {
	select {
	case p.out <- ev:
		return true
	default:
		return false
	}
}
