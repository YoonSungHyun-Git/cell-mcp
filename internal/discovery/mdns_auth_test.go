package discovery_test

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/discovery"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/mesh"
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

// A captured older goodbye replayed inside the clock-skew window must not detach a live peer.
func TestMDNSProviderRejectsReplayedOlderAnnouncement(t *testing.T) {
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

	send := func(ann mesh.PeerAnnouncement) {
		t.Helper()
		ann.AuthProof = mesh.ComputeAuthProof(secret, ann)
		raw, err := mesh.EncodeMDNSAnnouncement(ann)
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		if err := sender.Send(raw); err != nil {
			t.Fatalf("send: %v", err)
		}
	}
	now := time.Now()
	base := mesh.PeerAnnouncement{
		CellID: "cell-zzz", Cluster: "lab", Role: "leaf", Transport: "http",
		Host: "10.0.0.5", Port: 8080, Endpoint: "/mcp", TTL: 30,
	}

	// An older, validly signed goodbye that an attacker captured earlier.
	oldGoodbye := base
	oldGoodbye.TTL = 0
	oldGoodbye.Timestamp = now.Add(-30 * time.Second).Unix()

	live := base
	live.Timestamp = now.Unix()
	send(live)
	send(live) // the same timestamp again is accepted (periodic re-announce within one second)
	send(oldGoodbye)

	// A different peer acts as an ordering marker: the receive loop handles packets in order.
	marker := base
	marker.CellID = "cell-yyy"
	marker.Port = 9090
	marker.Timestamp = now.Unix()
	send(marker)

	sawLive := false
	for {
		select {
		case ev := <-events:
			switch {
			case ev.Type == discovery.EventAdded && strings.Contains(ev.Server.URL, ":8080"):
				sawLive = true
			case ev.Type == discovery.EventRemoved:
				t.Fatalf("replayed older goodbye detached the peer: %+v", ev.Server)
			case ev.Type == discovery.EventAdded && strings.Contains(ev.Server.URL, ":9090"):
				if !sawLive {
					t.Fatal("live peer was not absorbed before the marker")
				}
				goto fresh
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for marker peer")
		}
	}

fresh:
	// A goodbye newer than the last accepted announcement still detaches the peer.
	goodbye := base
	goodbye.TTL = 0
	goodbye.Timestamp = now.Unix() + 1
	send(goodbye)
	for {
		select {
		case ev := <-events:
			if ev.Type == discovery.EventRemoved && strings.Contains(ev.Server.URL, ":8080") {
				return
			}
		case <-ctx.Done():
			t.Fatal("fresh goodbye did not detach the peer")
		}
	}
}
