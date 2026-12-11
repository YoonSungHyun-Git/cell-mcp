package discovery

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

// PushProvider allows any MCP server, sidecar, or user on the network to dynamically
// register and heartbeat itself via HTTP (`POST /api/v1/register`, `DELETE /api/v1/register/{name}`).
type PushProvider struct {
	mu      sync.Mutex
	entries map[string]pushEntry
	out     chan Event
	logger  *slog.Logger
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
	}
}

func (p *PushProvider) Name() string { return "register-api" }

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
	prev, existed := p.entries[srv.Name]
	p.entries[srv.Name] = pushEntry{server: srv, expiresAt: expires}
	p.mu.Unlock()

	evType := EventAdded
	if existed {
		if prev.server.Equal(srv) {
			// Heartbeat refresh only: no need to restart organelle.
			return nil
		}
		evType = EventUpdated
	}

	p.logger.Info("registered MCP server via API", "server", srv.Name, "transport", srv.Transport, "ttl", ttl)
	p.emit(Event{
		Type:   evType,
		Source: p.Name(),
		Server: srv,
	})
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
	existing, ok := p.entries[name]
	if ok {
		delete(p.entries, name)
	}
	p.mu.Unlock()

	if !ok {
		return fmt.Errorf("registered server %q not found", name)
	}
	p.logger.Info("unregistered MCP server via API", "server", name)
	p.emit(Event{
		Type:   EventRemoved,
		Source: p.Name(),
		Server: existing.server,
	})
	return nil
}

func (p *PushProvider) reapLoop(ctx context.Context) {
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			var expired []config.ServerConfig
			p.mu.Lock()
			for name, entry := range p.entries {
				if !entry.expiresAt.IsZero() && now.After(entry.expiresAt) {
					expired = append(expired, entry.server)
					delete(p.entries, name)
				}
			}
			p.mu.Unlock()

			for _, srv := range expired {
				p.logger.Info("evicted expired self-registered server", "server", srv.Name)
				p.emit(Event{
					Type:   EventRemoved,
					Source: p.Name(),
					Server: srv,
				})
			}
		}
	}
}

func (p *PushProvider) emit(ev Event) {
	select {
	case p.out <- ev:
	default:
		p.logger.Warn("register-api event channel full; dropping event", "server", ev.Server.Name)
	}
}
