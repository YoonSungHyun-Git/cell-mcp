package discovery

import (
	"slices"
	"strings"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/protocol"
)

// diffServers computes deterministic Added, Updated, and Removed discovery events
// transitioning from prev to next server maps.
func diffServers(source string, prev, next map[string]config.ServerConfig) []Event {
	var events []Event

	// Removals first (sorted for deterministic ordering).
	var removed []string
	for name := range prev {
		if _, ok := next[name]; !ok {
			removed = append(removed, name)
		}
	}
	slices.Sort(removed)
	for _, name := range removed {
		events = append(events, Event{
			Type:   EventRemoved,
			Source: source,
			Server: prev[name],
		})
	}

	// Additions and updates (sorted).
	var nextNames []string
	for name := range next {
		nextNames = append(nextNames, name)
	}
	slices.Sort(nextNames)
	for _, name := range nextNames {
		srv := next[name]
		old, existed := prev[name]
		if !existed {
			events = append(events, Event{
				Type:   EventAdded,
				Source: source,
				Server: srv,
			})
		} else if !old.Equal(srv) {
			events = append(events, Event{
				Type:   EventUpdated,
				Source: source,
				Server: srv,
			})
		}
	}

	return events
}

// SanitizeServerName converts an arbitrary filename, container name, or host label
// into a valid Cell-MCP server namespace identifier.
func SanitizeServerName(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "/")

	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
		case r == '-' || r == '.' || r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}

	out := b.String()
	// Eliminate forbidden "__" namespace separators.
	for strings.Contains(out, protocol.Separator) {
		out = strings.ReplaceAll(out, protocol.Separator, "-")
	}
	// Strip leading non-alphanumeric characters.
	out = strings.TrimLeft(out, "-._")
	if len(out) > 64 {
		out = out[:64]
	}
	if out == "" {
		return "plugin"
	}
	return out
}
