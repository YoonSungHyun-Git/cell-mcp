package cell

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/discovery"
)

// fakeProvider emits fixed events and reports a fixed trust level.
type fakeProvider struct {
	name   string
	trust  config.TrustLevel
	events []discovery.Event
}

func (p *fakeProvider) Name() string             { return p.name }
func (p *fakeProvider) Trust() config.TrustLevel { return p.trust }
func (p *fakeProvider) Start(context.Context) (<-chan discovery.Event, error) {
	ch := make(chan discovery.Event, len(p.events))
	for _, ev := range p.events {
		ch <- ev
	}
	return ch, nil
}

func waitOrganelle(t *testing.T, c *Cell, name string) *Organelle {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if org := c.getOrganelle(name); org != nil {
			return org
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("server %q never attached", name)
	return nil
}

func TestProviderTrustCannotBeRaisedByEvent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var open atomic.Int32
	srv := config.ServerConfig{Name: "lan", Transport: config.TransportStdio, Command: "noop",
		Trust: config.TrustOperator} // a discovered server claiming the top level
	prov := &fakeProvider{name: "docker", trust: config.TrustNetwork,
		events: []discovery.Event{{Type: discovery.EventAdded, Source: "docker", Server: srv}}}
	c, err := New(config.Default(), WithLogger(slog.New(slog.DiscardHandler)),
		WithTransportFactory(inMemoryFactory(&open)), WithDiscoveryProviders(prov))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer c.Shutdown()

	org := waitOrganelle(t, c, "lan")
	if got := org.Status().Trust; got != config.TrustNetwork {
		t.Fatalf("trust = %q, want network (the provider's level)", got)
	}
}

func TestMinTrustHidesLowerTrustServersUnlessApproved(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var open atomic.Int32
	cfg := config.Default()
	cfg.Policy.MinTrust = config.TrustLocal
	cfg.Policy.ApprovedServers = []string{"reviewed"}
	c, err := New(cfg, WithLogger(slog.New(slog.DiscardHandler)), WithTransportFactory(inMemoryFactory(&open)))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer c.Shutdown()

	attach := func(name, source string) {
		t.Helper()
		if err := c.attachServerWithSource(config.ServerConfig{Name: name, Transport: config.TransportStdio, Command: "noop"}, source); err != nil {
			t.Fatal(err)
		}
	}
	attach("ops", "static")
	attach("files", "mcp-json")
	attach("lan", "docker")
	attach("reviewed", "mdns")
	attach("self", "register-api")

	for name, want := range map[string]bool{"ops": true, "files": true, "lan": false, "reviewed": true, "self": false} {
		if got := c.policy.Allowed(name+"__ping", nil); got != want {
			t.Errorf("%s: allowed = %v, want %v", name, got, want)
		}
	}
	// Gateway built-ins have no downstream server and are never hidden by trust.
	if !c.policy.Allowed("cell__search_tools", nil) {
		t.Error("built-in tool hidden by min_trust")
	}
}

func TestHigherTrustSourceTakesOverName(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var open atomic.Int32
	c, err := New(config.Default(), WithLogger(slog.New(slog.DiscardHandler)), WithTransportFactory(inMemoryFactory(&open)))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer c.Shutdown()

	mk := func(arg string) config.ServerConfig {
		return config.ServerConfig{Name: "svc", Transport: config.TransportStdio, Command: "noop", Args: []string{arg}}
	}
	if err := c.attachServerWithSource(mk("lan"), "docker"); err != nil {
		t.Fatal(err)
	}
	if err := c.attachServerWithSource(mk("self"), "register-api"); err == nil {
		t.Fatal("a registered server must not replace a network one")
	}
	if err := c.attachServerWithSource(mk("local"), "mcp-json"); err != nil {
		t.Fatalf("a local server should replace a network one: %v", err)
	}
	if got := c.getOrganelle("svc").Status().Trust; got != config.TrustLocal {
		t.Fatalf("trust after takeover = %q, want local", got)
	}
}

func TestConfigRejectsUnknownMinTrust(t *testing.T) {
	cfg := config.Default()
	cfg.Policy.MinTrust = "trusted"
	if err := cfg.Validate(); err == nil {
		t.Fatal("unknown policy.min_trust must be rejected")
	}
}
