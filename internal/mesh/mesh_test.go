package mesh_test

import (
	"context"
	"testing"
	"time"

	"github.com/cell-mcp/cell-mcp/internal/mesh"
)

func TestMDNSWireEncodeDecodeRoundTrip(t *testing.T) {
	proof := mesh.ComputeAuthProof("cluster-secret", "cell-edge-01", "prod", 8080)
	ann := mesh.PeerAnnouncement{
		CellID:    "cell-edge-01",
		CellName:  "edge-hub",
		Cluster:   "prod",
		Role:      "leaf",
		Transport: "http",
		Host:      "192.168.1.42",
		Port:      8080,
		Endpoint:  "/mcp",
		Version:   "0.4.0",
		AuthProof: proof,
		TTL:       30,
	}

	raw, err := mesh.EncodeMDNSAnnouncement(ann)
	if err != nil {
		t.Fatalf("EncodeMDNSAnnouncement: %v", err)
	}

	got, ok := mesh.DecodeMDNSAnnouncement(raw, "")
	if !ok {
		t.Fatal("DecodeMDNSAnnouncement returned ok=false")
	}
	if got.CellID != ann.CellID ||
		got.CellName != ann.CellName ||
		got.Cluster != ann.Cluster ||
		got.Role != ann.Role ||
		got.Host != ann.Host ||
		got.Port != ann.Port ||
		got.Endpoint != ann.Endpoint ||
		got.TTL != 30 {
		t.Fatalf("round-trip mismatch:\ngot:  %+v\nwant: %+v", got, ann)
	}

	if !mesh.VerifyAuthProof("cluster-secret", got.CellID, got.Cluster, got.Port, got.AuthProof) {
		t.Fatal("expected valid HMAC auth proof")
	}
	if mesh.VerifyAuthProof("wrong-secret", got.CellID, got.Cluster, got.Port, got.AuthProof) {
		t.Fatal("expected wrong secret to fail HMAC verification")
	}

	q, err := mesh.EncodeMDNSQuery()
	if err != nil {
		t.Fatalf("EncodeMDNSQuery: %v", err)
	}
	if !mesh.IsMDNSQuery(q) {
		t.Fatal("expected IsMDNSQuery=true for encoded query")
	}
	if mesh.IsMDNSQuery(raw) {
		t.Fatal("expected IsMDNSQuery=false for response packet")
	}
}

func TestTransitiveHopsAndLoopDetection(t *testing.T) {
	ctx := mesh.WithIncomingHops(context.Background(), []string{"cell-a", "cell-b"})
	hops := mesh.IncomingHops(ctx)
	if len(hops) != 2 || hops[0] != "cell-a" || hops[1] != "cell-b" {
		t.Fatalf("unexpected incoming hops: %v", hops)
	}
	if !mesh.CheckLoop(hops, "cell-a", 5) {
		t.Fatal("expected loop detection for cell-a")
	}
	if mesh.CheckLoop(hops, "cell-c", 5) {
		t.Fatal("unexpected loop detection for fresh cell-c")
	}
	if !mesh.CheckLoop(hops, "cell-c", 2) {
		t.Fatal("expected max_hops=2 to reject 3rd hop")
	}
}

func TestAnnouncerBroadcastsAndSendsGoodbye(t *testing.T) {
	bus := mesh.NewMemoryBus()
	listener := bus.Attach()
	defer listener.Close()

	ann := mesh.PeerAnnouncement{
		CellID:    "cell-beacon",
		CellName:  "beacon",
		Cluster:   "lab",
		Role:      "leaf",
		Transport: "http",
		Host:      "127.0.0.1",
		Port:      9091,
		Endpoint:  "/mcp",
		TTL:       15,
	}

	a := mesh.NewAnnouncer(ann, 200*time.Millisecond, bus.Attach(), nil)
	ctx, cancel := context.WithCancel(context.Background())
	if err := a.Start(ctx); err != nil {
		t.Fatalf("Announcer.Start: %v", err)
	}

	recvCtx, recvCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer recvCancel()
	pkt, err := listener.Receive(recvCtx)
	if err != nil {
		t.Fatalf("Receive initial announcement: %v", err)
	}
	got, ok := mesh.DecodeMDNSAnnouncement(pkt.Data, pkt.FromIP)
	if !ok || got.CellID != "cell-beacon" || got.TTL == 0 {
		t.Fatalf("unexpected announcement: %+v ok=%v", got, ok)
	}

	// Stop announcer -> expect TTL=0 goodbye packet.
	cancel()
	a.Stop()

	deadline := time.Now().Add(2 * time.Second)
	sawGoodbye := false
	for time.Now().Before(deadline) {
		gCtx, gCancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		gpkt, err := listener.Receive(gCtx)
		gCancel()
		if err != nil {
			break
		}
		if g, ok := mesh.DecodeMDNSAnnouncement(gpkt.Data, gpkt.FromIP); ok && g.CellID == "cell-beacon" && g.TTL == 0 {
			sawGoodbye = true
			break
		}
	}
	if !sawGoodbye {
		t.Fatal("expected TTL=0 goodbye packet upon Announcer.Stop")
	}
}
