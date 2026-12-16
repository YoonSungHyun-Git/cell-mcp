package discovery

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

// FileWatchProvider monitors a Cell YAML/JSON configuration file for changes and
// emits incremental Added/Updated/Removed events without restarting unchanged servers.
type FileWatchProvider struct {
	path     string
	debounce time.Duration
	logger   *slog.Logger
}

// NewFileWatchProvider creates a hot-reloading config file discovery provider.
func NewFileWatchProvider(path string, logger *slog.Logger) *FileWatchProvider {
	if logger == nil {
		logger = slog.Default()
	}
	return &FileWatchProvider{
		path:     path,
		debounce: 200 * time.Millisecond,
		logger:   logger.With("provider", "filewatch", "path", path),
	}
}

func (p *FileWatchProvider) Name() string { return "filewatch" }

// Trust reports the trust level of servers this provider finds.
func (p *FileWatchProvider) Trust() config.TrustLevel { return config.TrustOperator }

func (p *FileWatchProvider) Start(ctx context.Context) (<-chan Event, error) {
	absPath, err := filepath.Abs(p.path)
	if err != nil {
		return nil, fmt.Errorf("resolving config path %q: %w", p.path, err)
	}
	parentDir := filepath.Dir(absPath)

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("creating fsnotify watcher: %w", err)
	}
	// Watch the parent directory so atomic editor saves (temp file + rename) are always detected.
	if err := watcher.Add(parentDir); err != nil {
		_ = watcher.Close()
		return nil, fmt.Errorf("watching directory %q: %w", parentDir, err)
	}

	ch := make(chan Event, 32)
	go p.loop(ctx, watcher, absPath, ch)
	return ch, nil
}

func (p *FileWatchProvider) loop(ctx context.Context, watcher *fsnotify.Watcher, absPath string, out chan<- Event) {
	defer close(out)
	defer watcher.Close()

	state := make(map[string]config.ServerConfig)
	p.reload(ctx, absPath, &state, out)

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
			if !sameFilePath(ev.Name, absPath) {
				continue
			}
			if ev.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Rename|fsnotify.Chmod) == 0 {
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
			p.logger.Warn("config watcher error", "err", err)

		case <-debounceCh:
			debounceTimer = nil
			debounceCh = nil
			p.reload(ctx, absPath, &state, out)
		}
	}
}

func (p *FileWatchProvider) reload(ctx context.Context, absPath string, state *map[string]config.ServerConfig, out chan<- Event) {
	cfg, err := config.LoadFile(absPath)
	if err != nil {
		p.logger.Warn("ignoring invalid hot-reloaded config; preserving active servers", "err", err)
		return
	}

	next := make(map[string]config.ServerConfig, len(cfg.Servers))
	for _, srv := range cfg.Servers {
		if !srv.IsEnabled() {
			continue
		}
		next[srv.Name] = srv
	}

	events := diffServers(p.Name(), *state, next)
	if len(events) > 0 {
		p.logger.Info("detected config change", "events", len(events))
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

func sameFilePath(a, b string) bool {
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return filepath.Base(a) == filepath.Base(b)
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(absA, absB)
	}
	return absA == absB
}
