package discovery

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

// MCPJSONProvider imports and hot-watches standard `{"mcpServers": {...}}` JSON config files
// used by Claude Desktop, Cursor, VS Code, Windsurf, and similar MCP clients, automatically
// absorbing those servers into the Cell-MCP gateway without manual YAML duplication.
type MCPJSONProvider struct {
	paths    []string
	debounce time.Duration
	logger   *slog.Logger
}

// NewMCPJSONProvider creates a provider watching one or more standard MCP JSON config files.
func NewMCPJSONProvider(paths []string, logger *slog.Logger) *MCPJSONProvider {
	if logger == nil {
		logger = slog.Default()
	}
	cleaned := make([]string, 0, len(paths))
	for _, p := range paths {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			cleaned = append(cleaned, trimmed)
		}
	}
	return &MCPJSONProvider{
		paths:    cleaned,
		debounce: 250 * time.Millisecond,
		logger:   logger.With("provider", "mcp-json"),
	}
}

func (p *MCPJSONProvider) Name() string { return "mcp-json" }

// Trust reports the trust level of servers this provider finds.
func (p *MCPJSONProvider) Trust() config.TrustLevel { return config.TrustLocal }

func (p *MCPJSONProvider) Start(ctx context.Context) (<-chan Event, error) {
	ch := make(chan Event, 32)
	if len(p.paths) == 0 {
		close(ch)
		return ch, nil
	}

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("creating mcp-json watcher: %w", err)
	}

	absPaths := make([]string, 0, len(p.paths))
	watchedDirs := make(map[string]bool)
	for _, raw := range p.paths {
		abs, err := filepath.Abs(raw)
		if err != nil {
			continue
		}
		absPaths = append(absPaths, abs)
		dir := filepath.Dir(abs)
		if !watchedDirs[dir] {
			if _, statErr := os.Stat(dir); statErr == nil {
				if addErr := watcher.Add(dir); addErr == nil {
					watchedDirs[dir] = true
				}
			}
		}
	}

	go p.loop(ctx, watcher, absPaths, ch)
	return ch, nil
}

func (p *MCPJSONProvider) loop(ctx context.Context, watcher *fsnotify.Watcher, absPaths []string, out chan<- Event) {
	defer close(out)
	defer watcher.Close()

	state := make(map[string]config.ServerConfig)
	p.rescan(ctx, absPaths, &state, out)

	var (
		debounceTimer *time.Timer
		debounceCh    <-chan time.Time
	)
	stopDebounce := func() {
		if debounceTimer != nil {
			debounceTimer.Stop()
			debounceTimer = nil
			debounceCh = nil
		}
	}
	defer stopDebounce()

	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-watcher.Events:
			if !ok {
				return
			}
			matched := false
			for _, target := range absPaths {
				if sameFilePath(ev.Name, target) {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
			if debounceTimer == nil {
				debounceTimer = time.NewTimer(p.debounce)
				debounceCh = debounceTimer.C
			} else {
				debounceTimer.Reset(p.debounce)
			}
		case err, ok := <-watcher.Errors:
			if !ok {
				return
			}
			p.logger.Warn("mcp-json watcher error", "err", err)
		case <-debounceCh:
			debounceTimer = nil
			debounceCh = nil
			p.rescan(ctx, absPaths, &state, out)
		}
	}
}

type standardMCPJSON struct {
	MCPServers map[string]standardMCPServerEntry `json:"mcpServers"`
	Servers    map[string]standardMCPServerEntry `json:"servers"` // VS Code mcp.json variant
}

type standardMCPServerEntry struct {
	Command   string            `json:"command"`
	Args      []string          `json:"args"`
	Env       map[string]string `json:"env"`
	Cwd       string            `json:"cwd"`
	URL       string            `json:"url"`
	ServerURL string            `json:"serverUrl"` // Antigravity/Windsurf variant
	Type      string            `json:"type"`      // stdio | http | sse
	Transport string            `json:"transport"`
	Headers   map[string]string `json:"headers"`
	Disabled  bool              `json:"disabled"`
}

func (p *MCPJSONProvider) rescan(ctx context.Context, absPaths []string, state *map[string]config.ServerConfig, out chan<- Event) {
	next := make(map[string]config.ServerConfig)

	for _, filePath := range absPaths {
		data, err := os.ReadFile(filePath)
		if err != nil {
			continue
		}
		var doc standardMCPJSON
		if err := json.Unmarshal(data, &doc); err != nil {
			p.logger.Warn("skipping invalid mcp json file", "file", filePath, "err", err)
			continue
		}

		merged := make(map[string]standardMCPServerEntry)
		for k, v := range doc.Servers {
			merged[k] = v
		}
		for k, v := range doc.MCPServers {
			merged[k] = v
		}

		for rawName, entry := range merged {
			if entry.Disabled {
				continue
			}
			srv, ok := convertStandardMCPEntry(rawName, entry)
			if !ok {
				continue
			}
			if err := config.ValidateServerConfig(srv); err != nil {
				p.logger.Warn("skipping invalid imported mcp entry", "name", rawName, "err", err)
				continue
			}
			next[srv.Name] = srv
		}
	}

	events := diffServers(p.Name(), *state, next)
	if len(events) > 0 {
		p.logger.Info("mcp-json scan produced changes", "events", len(events))
	}
	*state = next

	for _, ev := range events {
		select {
		case <-ctx.Done():
			return
		case out <- ev:
		}
	}
}

func convertStandardMCPEntry(rawName string, entry standardMCPServerEntry) (config.ServerConfig, bool) {
	// Guard against self-recursion if the client config itself invokes cell-mcp.
	cmdBase := strings.ToLower(filepath.Base(entry.Command))
	if strings.Contains(cmdBase, "cell-mcp") {
		return config.ServerConfig{}, false
	}

	name := SanitizeServerName(rawName)
	urlStr := strings.TrimSpace(entry.URL)
	if urlStr == "" {
		urlStr = strings.TrimSpace(entry.ServerURL)
	}

	trStr := strings.ToLower(strings.TrimSpace(entry.Transport))
	if trStr == "" {
		trStr = strings.ToLower(strings.TrimSpace(entry.Type))
	}

	var tr config.TransportType
	switch {
	case trStr == "sse":
		tr = config.TransportSSE
	case trStr == "http" || trStr == "streamable-http" || trStr == "streamablehttp":
		tr = config.TransportHTTP
	case urlStr != "":
		if strings.Contains(strings.ToLower(urlStr), "/sse") {
			tr = config.TransportSSE
		} else {
			tr = config.TransportHTTP
		}
	case entry.Command != "":
		tr = config.TransportStdio
	default:
		return config.ServerConfig{}, false
	}

	env := make(map[string]string, len(entry.Env))
	for k, v := range entry.Env {
		env[k] = os.ExpandEnv(v)
	}
	headers := make(map[string]string, len(entry.Headers))
	for k, v := range entry.Headers {
		headers[k] = os.ExpandEnv(v)
	}

	return config.ServerConfig{
		Name:      name,
		Transport: tr,
		Command:   os.ExpandEnv(entry.Command),
		Args:      entry.Args,
		Env:       env,
		WorkDir:   os.ExpandEnv(entry.Cwd),
		URL:       os.ExpandEnv(urlStr),
		Headers:   headers,
		Tags:      []string{"imported", "mcp-json"},
	}, true
}
