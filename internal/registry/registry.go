package registry

import (
	"context"
	"slices"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/protocol"
)

// ToolEntry maps a merged namespaced tool to its owning downstream server.
type ToolEntry struct {
	QualifiedName string
	ServerName    string
	OriginalName  string
	Tags          []string
	Tool          *mcp.Tool
}

// ResourceEntry maps a merged cell-scoped resource URI to its owning downstream server.
type ResourceEntry struct {
	QualifiedURI string
	ServerName   string
	OriginalURI  string
	Resource     *mcp.Resource
}

// PromptEntry maps a merged namespaced prompt to its owning downstream server.
type PromptEntry struct {
	QualifiedName string
	ServerName    string
	OriginalName  string
	Prompt        *mcp.Prompt
}

// Delta describes what changed in the Registry after updating or removing a server's capabilities.
type Delta[T any] struct {
	Removed []string
	Upsert  []T
}

// Router defines how tools in the Registry are exposed or filtered for upstream clients.
// Phase 1 uses DirectRouter; Phase 3 plugs in MetaToolRouter / SemanticRouter here.
type Router interface {
	Mode() config.RoutingMode
	SelectTools(query string, all []ToolEntry, limit int) []ToolEntry
}

// DirectRouter exposes all registered tools directly without filtering.
type DirectRouter struct{}

func (DirectRouter) Mode() config.RoutingMode { return config.RoutingModeDirect }

func (DirectRouter) SelectTools(_ string, all []ToolEntry, limit int) []ToolEntry {
	if limit > 0 && len(all) > limit {
		return all[:limit]
	}
	return all
}

// Registry is the thread-safe metabolic catalog that merges tools, resources, and prompts
// from all active downstream MCP organelles.
type Registry struct {
	mu sync.RWMutex

	tools     map[string]ToolEntry
	resources map[string]ResourceEntry
	prompts   map[string]PromptEntry

	serverTools     map[string]map[string]struct{}
	serverResources map[string]map[string]struct{}
	serverPrompts   map[string]map[string]struct{}

	router Router
}

// New creates an empty Registry configured with the given Router (defaults to DirectRouter).
func New(router Router) *Registry {
	if router == nil {
		router = DirectRouter{}
	}
	return &Registry{
		tools:           make(map[string]ToolEntry),
		resources:       make(map[string]ResourceEntry),
		prompts:         make(map[string]PromptEntry),
		serverTools:     make(map[string]map[string]struct{}),
		serverResources: make(map[string]map[string]struct{}),
		serverPrompts:   make(map[string]map[string]struct{}),
		router:          router,
	}
}

// ReplaceServerTools atomically replaces the tool set owned by serverName and returns the delta.
func (r *Registry) ReplaceServerTools(serverName string, rawTools []*mcp.Tool) Delta[ToolEntry] {
	return r.ReplaceServerToolsWithTags(serverName, nil, rawTools)
}

// ReplaceServerToolsWithTags atomically replaces the tool set owned by serverName while attaching
// server-level discovery tags to boost semantic intent routing.
func (r *Registry) ReplaceServerToolsWithTags(serverName string, tags []string, rawTools []*mcp.Tool) Delta[ToolEntry] {
	r.mu.Lock()
	defer r.mu.Unlock()

	oldSet := r.serverTools[serverName]
	newSet := make(map[string]struct{}, len(rawTools))
	upsert := make([]ToolEntry, 0, len(rawTools))
	copiedTags := slices.Clone(tags)

	for _, orig := range rawTools {
		if orig == nil || orig.Name == "" {
			continue
		}
		qName := protocol.QualifyTool(serverName, orig.Name)
		cloned := cloneToolForUpstream(orig, serverName, qName)
		entry := ToolEntry{
			QualifiedName: qName,
			ServerName:    serverName,
			OriginalName:  orig.Name,
			Tags:          copiedTags,
			Tool:          cloned,
		}
		r.tools[qName] = entry
		newSet[qName] = struct{}{}
		upsert = append(upsert, entry)
	}

	var removed []string
	for oldName := range oldSet {
		if _, kept := newSet[oldName]; !kept {
			delete(r.tools, oldName)
			removed = append(removed, oldName)
		}
	}
	if len(newSet) == 0 {
		delete(r.serverTools, serverName)
	} else {
		r.serverTools[serverName] = newSet
	}

	slices.Sort(removed)
	return Delta[ToolEntry]{Removed: removed, Upsert: upsert}
}

// ReplaceServerResources atomically replaces the resource set owned by serverName.
func (r *Registry) ReplaceServerResources(serverName string, rawResources []*mcp.Resource) Delta[ResourceEntry] {
	r.mu.Lock()
	defer r.mu.Unlock()

	oldSet := r.serverResources[serverName]
	newSet := make(map[string]struct{}, len(rawResources))
	upsert := make([]ResourceEntry, 0, len(rawResources))

	for _, orig := range rawResources {
		if orig == nil || orig.URI == "" {
			continue
		}
		qURI := protocol.QualifyResourceURI(serverName, orig.URI)
		cloned := *orig
		cloned.URI = qURI
		if cloned.Name != "" {
			cloned.Name = protocol.QualifyTool(serverName, cloned.Name)
		}
		entry := ResourceEntry{
			QualifiedURI: qURI,
			ServerName:   serverName,
			OriginalURI:  orig.URI,
			Resource:     &cloned,
		}
		r.resources[qURI] = entry
		newSet[qURI] = struct{}{}
		upsert = append(upsert, entry)
	}

	var removed []string
	for oldURI := range oldSet {
		if _, kept := newSet[oldURI]; !kept {
			delete(r.resources, oldURI)
			removed = append(removed, oldURI)
		}
	}
	if len(newSet) == 0 {
		delete(r.serverResources, serverName)
	} else {
		r.serverResources[serverName] = newSet
	}

	slices.Sort(removed)
	return Delta[ResourceEntry]{Removed: removed, Upsert: upsert}
}

// ReplaceServerPrompts atomically replaces the prompt set owned by serverName.
func (r *Registry) ReplaceServerPrompts(serverName string, rawPrompts []*mcp.Prompt) Delta[PromptEntry] {
	r.mu.Lock()
	defer r.mu.Unlock()

	oldSet := r.serverPrompts[serverName]
	newSet := make(map[string]struct{}, len(rawPrompts))
	upsert := make([]PromptEntry, 0, len(rawPrompts))

	for _, orig := range rawPrompts {
		if orig == nil || orig.Name == "" {
			continue
		}
		qName := protocol.QualifyPrompt(serverName, orig.Name)
		cloned := *orig
		cloned.Name = qName
		if cloned.Description != "" {
			cloned.Description = "[" + serverName + "] " + cloned.Description
		} else {
			cloned.Description = "[" + serverName + "] prompt " + orig.Name
		}
		entry := PromptEntry{
			QualifiedName: qName,
			ServerName:    serverName,
			OriginalName:  orig.Name,
			Prompt:        &cloned,
		}
		r.prompts[qName] = entry
		newSet[qName] = struct{}{}
		upsert = append(upsert, entry)
	}

	var removed []string
	for oldName := range oldSet {
		if _, kept := newSet[oldName]; !kept {
			delete(r.prompts, oldName)
			removed = append(removed, oldName)
		}
	}
	if len(newSet) == 0 {
		delete(r.serverPrompts, serverName)
	} else {
		r.serverPrompts[serverName] = newSet
	}

	slices.Sort(removed)
	return Delta[PromptEntry]{Removed: removed, Upsert: upsert}
}

// RemoveServer purges all tools, resources, and prompts belonging to serverName
// and returns the removed qualified identifiers for upstream sync.
func (r *Registry) RemoveServer(serverName string) (removedTools, removedResources, removedPrompts []string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	for name := range r.serverTools[serverName] {
		delete(r.tools, name)
		removedTools = append(removedTools, name)
	}
	delete(r.serverTools, serverName)

	for uri := range r.serverResources[serverName] {
		delete(r.resources, uri)
		removedResources = append(removedResources, uri)
	}
	delete(r.serverResources, serverName)

	for name := range r.serverPrompts[serverName] {
		delete(r.prompts, name)
		removedPrompts = append(removedPrompts, name)
	}
	delete(r.serverPrompts, serverName)

	slices.Sort(removedTools)
	slices.Sort(removedResources)
	slices.Sort(removedPrompts)
	return removedTools, removedResources, removedPrompts
}

// LookupTool finds the routing entry for a qualified tool name.
func (r *Registry) LookupTool(qualifiedName string) (ToolEntry, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.tools[qualifiedName]
	return e, ok
}

// LookupResource finds the routing entry for a qualified resource URI.
func (r *Registry) LookupResource(qualifiedURI string) (ResourceEntry, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.resources[qualifiedURI]
	return e, ok
}

// LookupPrompt finds the routing entry for a qualified prompt name.
func (r *Registry) LookupPrompt(qualifiedName string) (PromptEntry, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.prompts[qualifiedName]
	return e, ok
}

// Counts returns total merged tools, resources, and prompts across all servers.
func (r *Registry) Counts() (tools, resources, prompts int) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.tools), len(r.resources), len(r.prompts)
}

// AllTools returns a sorted snapshot of all registered downstream tools.
func (r *Registry) AllTools() []ToolEntry {
	r.mu.RLock()
	all := make([]ToolEntry, 0, len(r.tools))
	for _, e := range r.tools {
		all = append(all, e)
	}
	r.mu.RUnlock()

	slices.SortFunc(all, func(a, b ToolEntry) int {
		return strings.Compare(a.QualifiedName, b.QualifiedName)
	})
	return all
}

// RankTools scores and ranks tools for the given intent query (optionally filtered by serverName)
// using the configured SemanticRouter (falling back to a default SemanticRouter).
func (r *Registry) RankTools(ctx context.Context, query, serverFilter string, limit int) []ScoredTool {
	all := r.AllTools()
	if serverFilter != "" {
		filtered := make([]ToolEntry, 0, len(all))
		for _, e := range all {
			if strings.EqualFold(e.ServerName, serverFilter) {
				filtered = append(filtered, e)
			}
		}
		all = filtered
	}
	if sr, ok := r.router.(*SemanticRouter); ok {
		return sr.RankTools(ctx, query, all, limit)
	}
	return NewSemanticRouter(config.RoutingModeSemantic, nil).RankTools(ctx, query, all, limit)
}

// SearchTools performs intent-ranked matching across all registered tools.
func (r *Registry) SearchTools(query string, limit int) []ToolEntry {
	ranked := r.RankTools(context.Background(), query, "", limit)
	out := make([]ToolEntry, len(ranked))
	for i, item := range ranked {
		out[i] = item.Entry
	}
	return out
}

func cloneToolForUpstream(orig *mcp.Tool, serverName, qualifiedName string) *mcp.Tool {
	cloned := *orig
	cloned.Name = qualifiedName
	if cloned.Description != "" {
		cloned.Description = "[" + serverName + "] " + cloned.Description
	} else {
		cloned.Description = "[" + serverName + "] tool " + orig.Name
	}
	// Ensure InputSchema satisfies MCP SDK's non-nil object schema invariant.
	if cloned.InputSchema == nil {
		cloned.InputSchema = map[string]any{"type": "object"}
	}
	return &cloned
}
