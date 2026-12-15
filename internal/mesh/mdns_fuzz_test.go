package mesh_test

import (
	"testing"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/mesh"
)

// FuzzDecodeMDNSAnnouncement feeds arbitrary LAN packets to the mDNS decoder. It must
// never panic, and any announcement it accepts must carry the fields peers rely on.
func FuzzDecodeMDNSAnnouncement(f *testing.F) {
	seeds := []mesh.PeerAnnouncement{
		{
			CellID: "cell-edge-01", CellName: "edge-hub", Cluster: "prod", Role: "leaf",
			Transport: "http", Host: "192.168.1.42", Port: 8080, Endpoint: "/mcp",
			Version: "0.4.0", TTL: 30, Timestamp: 1765400000,
		},
		{
			CellID: "cell-zzz", Cluster: "lab", Role: "leaf", Transport: "http",
			Host: "10.0.0.5", Port: 8080, Endpoint: "/mcp", TTL: 30, Timestamp: 1765400000,
		},
		{CellID: "cell-goodbye", Cluster: "lab", Port: 9000, TTL: 0},
		{CellID: "cell-nohost", Port: 1},
	}
	for i, ann := range seeds {
		if i < 2 {
			ann.AuthProof = mesh.ComputeAuthProof("cluster-secret", ann)
		}
		raw, err := mesh.EncodeMDNSAnnouncement(ann)
		if err != nil {
			f.Fatalf("encode seed %d: %v", i, err)
		}
		f.Add(raw, "")
		f.Add(raw, "10.0.0.9")
	}
	q, err := mesh.EncodeMDNSQuery()
	if err != nil {
		f.Fatalf("encode query: %v", err)
	}
	f.Add(q, "")
	f.Add([]byte{}, "")
	f.Add(make([]byte, 12), "")
	// Response header with one answer whose name is a self-referencing compression pointer.
	f.Add([]byte{0, 0, 0x84, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0xC0, 12}, "")

	f.Fuzz(func(t *testing.T, pkt []byte, fallbackIP string) {
		ann, ok := mesh.DecodeMDNSAnnouncement(pkt, fallbackIP)
		if !ok {
			return
		}
		if ann.CellID == "" {
			t.Fatalf("accepted announcement without cell ID: %+v", ann)
		}
		if ann.Port <= 0 || ann.Port > 65535 {
			t.Fatalf("accepted announcement with invalid port %d", ann.Port)
		}
		if ann.Host == "" {
			t.Fatalf("accepted announcement without host: %+v", ann)
		}
	})
}
