package discovery_test

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/cell-mcp/cell-mcp/internal/config"
	"github.com/cell-mcp/cell-mcp/internal/discovery"
	"github.com/cell-mcp/cell-mcp/internal/mesh"
)

// A captured signed announcement re-sent with a different host must not be absorbed.
func TestMDNSProviderRejectsRepointedAnnouncement(t *testing.T) {
	const secret = "mesh-secret"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	bus := mesh.NewMemoryBus()
	sender := bus.Attach()
	defer sender.Close()

	prov := discovery.NewMDNSProvider("cell-aaa", config.MeshConfig{
		Enabled:   true,
		Cluster:   "lab",
		Role:      config.MeshRoleHub,
		AuthToken: secret,
		MDNS:      config.MDNSConfig{Enabled: true, PeerTTL: time.Minute},
	}, bus.Attach(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	events, err := prov.Start(ctx)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	legit := mesh.PeerAnnouncement{
		CellID: "cell-zzz", Cluster: "lab", Role: "leaf", Transport: "http",
		Host: "10.0.0.5", Port: 8080, Endpoint: "/mcp", TTL: 30, Timestamp: time.Now().Unix(),
	}
	legit.AuthProof = mesh.ComputeAuthProof(secret, legit)

	forged := legit
	forged.Host = "10.0.0.66" // keep the captured proof, change where peers connect
	raw, err := mesh.EncodeMDNSAnnouncement(forged)
	if err != nil {
		t.Fatalf("encode forged: %v", err)
	}
	if err := sender.Send(raw); err != nil {
		t.Fatalf("send forged: %v", err)
	}

	stale := legit
	stale.Timestamp = time.Now().Add(-time.Hour).Unix()
	stale.AuthProof = mesh.ComputeAuthProof(secret, stale)
	raw, _ = mesh.EncodeMDNSAnnouncement(stale)
	_ = sender.Send(raw)

	// The genuine announcement is still accepted.
	raw, _ = mesh.EncodeMDNSAnnouncement(legit)
	_ = sender.Send(raw)

	for {
		select {
		case ev := <-events:
			if strings.Contains(ev.Server.URL, "10.0.0.66") {
				t.Fatalf("re-pointed announcement was absorbed: %+v", ev.Server)
			}
			if ev.Type == discovery.EventAdded && strings.Contains(ev.Server.URL, "10.0.0.5:8080") {
				return
			}
		case <-ctx.Done():
			t.Fatal("genuine announcement was not absorbed")
		}
	}
}
