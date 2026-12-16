package discovery

import "time"

// Test-only hooks that shorten timer-driven intervals so the discovery tests run fast.
// They must be called before Start.

func (p *FileWatchProvider) SetDebounceForTest(d time.Duration) { p.debounce = d }

func (p *PluginDirProvider) SetDebounceForTest(d time.Duration) { p.debounce = d }

func (p *MCPJSONProvider) SetDebounceForTest(d time.Duration) { p.debounce = d }

func (p *PushProvider) SetReapIntervalForTest(d time.Duration) { p.reapInterval = d }

func (p *PortScanProvider) SetMinFastIntervalForTest(d time.Duration) { p.minFastInterval = d }
