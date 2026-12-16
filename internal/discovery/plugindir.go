package discovery

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"
	"gopkg.in/yaml.v3"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

// PluginDirProvider watches one or more directories for drop-in MCP plugin manifests
// (*.yaml, *.yml, *.json) or executable MCP binaries (stdio) and hot-reloads them.
type PluginDirProvider struct {
	dirs     []string
	debounce time.Duration
	logger   *slog.Logger
}

// NewPluginDirProvider constructs a directory-watching plugin discovery provider.
func NewPluginDirProvider(dirs []string, logger *slog.Logger) *PluginDirProvider {
	if logger == nil {
		logger = slog.Default()
	}
	cleaned := make([]string, 0, len(dirs))
	for _, d := range dirs {
		if trimmed := strings.TrimSpace(d); trimmed != "" {
			cleaned = append(cleaned, trimmed)
		}
	}
	return &PluginDirProvider{
		dirs:     cleaned,
		debounce: 250 * time.Millisecond,
		logger:   logger.With("provider", "plugindir"),
	}
}

func (p *PluginDirProvider) Name() string { return "plugindir" }

// Trust reports the trust level of servers this provider finds.
func (p *PluginDirProvider) Trust() config.TrustLevel { return config.TrustLocal }

func (p *PluginDirProvider) Start(ctx context.Context) (<-chan Event, error) {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("creating plugin watcher: %w", err)
	}

	absDirs := make([]string, 0, len(p.dirs))
	for _, dir := range p.dirs {
		abs, err := filepath.Abs(dir)
		if err != nil {
			_ = watcher.Close()
			return nil, fmt.Errorf("resolving plugin dir %q: %w", dir, err)
		}
		if err := os.MkdirAll(abs, 0o755); err != nil {
			_ = watcher.Close()
			return nil, fmt.Errorf("ensuring plugin dir %q: %w", abs, err)
		}
		if err := watcher.Add(abs); err != nil {
			_ = watcher.Close()
			return nil, fmt.Errorf("watching plugin dir %q: %w", abs, err)
		}
		absDirs = append(absDirs, abs)
	}

	ch := make(chan Event, 32)
	go p.loop(ctx, watcher, absDirs, ch)
	return ch, nil
}

func (p *PluginDirProvider) loop(ctx context.Context, watcher *fsnotify.Watcher, dirs []string, out chan<- Event) {
	defer close(out)
	defer watcher.Close()

	state := make(map[string]config.ServerConfig)
	p.rescan(ctx, dirs, &state, out)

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

		case _, ok := <-watcher.Events:
			if !ok {
				return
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
			p.logger.Warn("plugin dir watcher error", "err", err)

		case <-debounceCh:
			debounceTimer = nil
			debounceCh = nil
			p.rescan(ctx, dirs, &state, out)
		}
	}
}

func (p *PluginDirProvider) rescan(ctx context.Context, dirs []string, state *map[string]config.ServerConfig, out chan<- Event) {
	next := make(map[string]config.ServerConfig)

	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			p.logger.Warn("failed to read plugin directory", "dir", dir, "err", err)
			continue
		}

		// First pass: load YAML/JSON plugin manifests (they take precedence over bare executables).
		manifestClaimed := make(map[string]bool)
		for _, entry := range entries {
			if entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
				continue
			}
			ext := strings.ToLower(filepath.Ext(entry.Name()))
			if ext != ".yaml" && ext != ".yml" && ext != ".json" {
				continue
			}

			fullPath := filepath.Join(dir, entry.Name())
			servers, err := parsePluginManifest(fullPath, dir)
			if err != nil {
				p.logger.Warn("skipping invalid plugin manifest", "file", fullPath, "err", err)
				continue
			}
			for _, srv := range servers {
				if !srv.IsEnabled() {
					continue
				}
				next[srv.Name] = srv
				manifestClaimed[srv.Name] = true
			}
		}

		// Second pass: detect drop-in executable MCP binaries (stdio).
		for _, entry := range entries {
			if entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
				continue
			}
			ext := strings.ToLower(filepath.Ext(entry.Name()))
			if ext == ".yaml" || ext == ".yml" || ext == ".json" {
				continue
			}
			info, err := entry.Info()
			if err != nil || !isExecutablePlugin(entry.Name(), info) {
				continue
			}

			base := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
			name := SanitizeServerName(base)
			if manifestClaimed[name] {
				continue
			}
			fullPath := filepath.Join(dir, entry.Name())
			srv := config.ServerConfig{
				Name:      name,
				Transport: config.TransportStdio,
				Command:   fullPath,
				WorkDir:   dir,
				Tags:      []string{"plugin", "binary"},
			}
			if err := config.ValidateServerConfig(srv); err != nil {
				p.logger.Warn("skipping invalid plugin binary", "file", fullPath, "err", err)
				continue
			}
			next[srv.Name] = srv
		}
	}

	events := diffServers(p.Name(), *state, next)
	if len(events) > 0 {
		p.logger.Info("plugin directory scan produced changes", "events", len(events))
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

type pluginManifestEnvelope struct {
	Servers []config.ServerConfig `yaml:"servers" json:"servers"`
}

func parsePluginManifest(filePath, pluginDir string) ([]config.ServerConfig, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, err
	}

	// Support either `{servers: [...]}` or a single `ServerConfig` object per manifest file.
	var env pluginManifestEnvelope
	if err := yaml.Unmarshal(data, &env); err == nil && len(env.Servers) > 0 {
		out := make([]config.ServerConfig, 0, len(env.Servers))
		for _, srv := range env.Servers {
			srv = normalizePluginServer(srv, filePath, pluginDir)
			if err := config.ValidateServerConfig(srv); err != nil {
				return nil, err
			}
			out = append(out, srv)
		}
		return out, nil
	}

	var single config.ServerConfig
	if err := yaml.Unmarshal(data, &single); err != nil {
		return nil, err
	}
	single = normalizePluginServer(single, filePath, pluginDir)
	if err := config.ValidateServerConfig(single); err != nil {
		return nil, err
	}
	return []config.ServerConfig{single}, nil
}

func normalizePluginServer(srv config.ServerConfig, filePath, pluginDir string) config.ServerConfig {
	if srv.Name == "" {
		base := strings.TrimSuffix(filepath.Base(filePath), filepath.Ext(filePath))
		srv.Name = SanitizeServerName(base)
	}
	if srv.Transport == "" {
		if srv.URL != "" {
			srv.Transport = config.TransportHTTP
		} else {
			srv.Transport = config.TransportStdio
		}
	}
	srv.Command = os.ExpandEnv(srv.Command)
	srv.URL = os.ExpandEnv(srv.URL)
	srv.WorkDir = os.ExpandEnv(srv.WorkDir)
	for k, v := range srv.Env {
		srv.Env[k] = os.ExpandEnv(v)
	}
	for k, v := range srv.Headers {
		srv.Headers[k] = os.ExpandEnv(v)
	}
	// Resolve relative command paths like "./my-mcp" against the plugin directory.
	if srv.Transport == config.TransportStdio && srv.Command != "" &&
		(strings.HasPrefix(srv.Command, "./") || strings.HasPrefix(srv.Command, ".\\")) {
		srv.Command = filepath.Join(pluginDir, srv.Command)
	}
	return srv
}

func isExecutablePlugin(name string, info os.FileInfo) bool {
	if runtime.GOOS == "windows" {
		ext := strings.ToLower(filepath.Ext(name))
		return ext == ".exe" || ext == ".bat" || ext == ".cmd"
	}
	return info.Mode()&0o111 != 0
}
