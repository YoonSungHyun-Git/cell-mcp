package discovery

import (
	"context"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

// EventType describes a lifecycle change detected by a Discovery Provider.
type EventType string

const (
	EventAdded   EventType = "added"
	EventUpdated EventType = "updated"
	EventRemoved EventType = "removed"
)

// Event is emitted whenever a downstream MCP server or peer Cell is discovered,
// updated, or disappears.
type Event struct {
	Type   EventType
	Source string // Provider name (e.g. "static", "fsnotify", "docker", "mdns")
	Server config.ServerConfig
}

// Trusted is implemented by providers that report the trust level of the servers they
// find. The cell stamps this level on every event from the provider, so a discovered or
// registered server can never claim a higher level itself.
type Trusted interface {
	Trust() config.TrustLevel
}

// Provider is the Phase 2/4 auto-discovery sensory organ interface.
// Implementations watch external sources (config files, plugin folders, Docker daemon,
// mDNS peers) and stream Events into the Cell orchestrator.
type Provider interface {
	Name() string
	Start(ctx context.Context) (<-chan Event, error)
}

// StaticProvider emits the initially configured downstream servers from CellConfig.
type StaticProvider struct {
	Servers []config.ServerConfig
}

// NewStaticProvider creates a StaticProvider for Phase 1 bootstrap configuration.
func NewStaticProvider(servers []config.ServerConfig) *StaticProvider {
	return &StaticProvider{Servers: servers}
}

func (p *StaticProvider) Name() string { return "static" }

// Trust reports the trust level of servers this provider finds.
func (p *StaticProvider) Trust() config.TrustLevel { return config.TrustOperator }

func (p *StaticProvider) Start(ctx context.Context) (<-chan Event, error) {
	ch := make(chan Event, len(p.Servers))
	go func() {
		defer close(ch)
		for _, srv := range p.Servers {
			if !srv.IsEnabled() {
				continue
			}
			select {
			case <-ctx.Done():
				return
			case ch <- Event{
				Type:   EventAdded,
				Source: p.Name(),
				Server: srv,
			}:
			}
		}
	}()
	return ch, nil
}
