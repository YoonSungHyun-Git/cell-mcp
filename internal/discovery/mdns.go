package discovery

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/mesh"
)

// MDNSProvider discovers sibling Cell-MCP peer hubs on the local network via RFC 6762 mDNS
// (`_cell-mcp._tcp.local.`), verifying cluster membership and HMAC-SHA256 proofs before
// attaching them as authenticated recursive peer organelles.
type MDNSProvider struct {
	selfCellID string
	meshCfg    config.MeshConfig
	transport  mesh.PacketTransport
	logger     *slog.Logger

	// lastSigned holds the newest accepted signed-announcement timestamp per peer cell ID.
	// It is only touched from the single receive loop goroutine.
	lastSigned map[string]int64
}

// NewMDNSProvider constructs a Phase 4 P2P mDNS discovery provider.
// If transport is nil, UDP multicast (224.0.0.251:5353) is opened automatically on Start.
func NewMDNSProvider(selfCellID string, meshCfg config.MeshConfig, transport mesh.PacketTransport, logger *slog.Logger) *MDNSProvider {
	if logger == nil {
		logger = slog.Default()
	}
	if meshCfg.Cluster == "" {
		meshCfg.Cluster = "default"
	}
	if meshCfg.Role == "" {
		meshCfg.Role = config.MeshRolePeer
	}
	if meshCfg.MDNS.PeerTTL <= 0 {
		meshCfg.MDNS.PeerTTL = 15 * time.Second
	}
	return &MDNSProvider{
		selfCellID: selfCellID,
		meshCfg:    meshCfg,
		transport:  transport,
		logger:     logger.With("provider", "mdns", "cluster", meshCfg.Cluster, "role", meshCfg.Role),
	}
}

func (p *MDNSProvider) Name() string { return "mdns" }

// Trust reports the trust level of servers this provider finds.
func (p *MDNSProvider) Trust() config.TrustLevel { return config.TrustNetwork }

func (p *MDNSProvider) Start(ctx context.Context) (<-chan Event, error) {
	ch := make(chan Event, 32)

	// Leaf nodes only announce themselves; they do not absorb sibling peers via mDNS.
	if p.meshCfg.Role == config.MeshRoleLeaf {
		close(ch)
		return ch, nil
	}

	tr := p.transport
	if tr == nil {
		var err error
		tr, err = mesh.OpenUDPMulticast(p.meshCfg.MDNS.MulticastAddr)
		if err != nil {
			p.logger.Warn("mDNS UDP multicast unavailable; continuing without LAN peer discovery", "err", err)
			close(ch)
			return ch, nil
		}
	}

	go p.loop(ctx, tr, ch)
	return ch, nil
}

type trackedPeer struct {
	server   config.ServerConfig
	lastSeen time.Time
}

func (p *MDNSProvider) loop(ctx context.Context, tr mesh.PacketTransport, out chan<- Event) {
	defer close(out)
	defer tr.Close()

	// Send an initial PTR query so already-running Cells respond immediately.
	if q, err := mesh.EncodeMDNSQuery(); err == nil {
		_ = tr.Send(q)
	}

	pktCh := make(chan mesh.Packet, 64)
	go func() {
		defer close(pktCh)
		for {
			pkt, err := tr.Receive(ctx)
			if err != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case pktCh <- pkt:
			}
		}
	}()

	peers := make(map[string]trackedPeer)
	sweepInterval := p.meshCfg.MDNS.PeerTTL / 3
	if sweepInterval < 100*time.Millisecond {
		sweepInterval = 100 * time.Millisecond
	}
	sweepTicker := time.NewTicker(sweepInterval)
	defer sweepTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return

		case pkt, ok := <-pktCh:
			if !ok {
				return
			}
			ann, ok := mesh.DecodeMDNSAnnouncement(pkt.Data, pkt.FromIP)
			if !ok {
				continue
			}
			p.handleAnnouncement(ctx, ann, peers, out)

		case now := <-sweepTicker.C:
			for name, tp := range peers {
				if now.Sub(tp.lastSeen) > p.meshCfg.MDNS.PeerTTL {
					delete(peers, name)
					p.logger.Info("mDNS peer expired", "peer", name)
					select {
					case <-ctx.Done():
						return
					case out <- Event{
						Type:   EventRemoved,
						Source: p.Name(),
						Server: tp.server,
					}:
					}
				}
			}
		}
	}
}

func (p *MDNSProvider) handleAnnouncement(ctx context.Context, ann mesh.PeerAnnouncement, peers map[string]trackedPeer, out chan<- Event) {
	if ann.CellID == "" || ann.CellID == p.selfCellID {
		return
	}
	if !strings.EqualFold(ann.Cluster, p.meshCfg.Cluster) {
		return
	}
	if !mesh.VerifyAuthProof(p.meshCfg.AuthToken, ann, time.Now()) {
		p.logger.Warn("rejected mDNS peer with invalid cluster auth proof", "peer_id", ann.CellID)
		return
	}
	if p.meshCfg.AuthToken != "" && !p.acceptSignedTimestamp(ann.CellID, ann.Timestamp, time.Now()) {
		p.logger.Warn("rejected replayed mDNS announcement older than the last one accepted", "peer_id", ann.CellID)
		return
	}
	if !p.shouldAttachPeer(ann) {
		return
	}

	peerName := SanitizeServerName(ann.CellID)

	// TTL=0 indicates an explicit mDNS goodbye packet from a shutting-down peer.
	if ann.TTL == 0 {
		if existing, ok := peers[peerName]; ok {
			delete(peers, peerName)
			p.logger.Info("mDNS peer sent goodbye", "peer", peerName)
			select {
			case <-ctx.Done():
			case out <- Event{
				Type:   EventRemoved,
				Source: p.Name(),
				Server: existing.server,
			}:
			}
		}
		return
	}

	srv, ok := p.announcementToServer(peerName, ann)
	if !ok {
		return
	}

	existing, existed := peers[peerName]
	peers[peerName] = trackedPeer{server: srv, lastSeen: time.Now()}

	if !existed {
		p.logger.Info("discovered mDNS peer cell", "peer", peerName, "url", srv.URL, "role", ann.Role)
		select {
		case <-ctx.Done():
		case out <- Event{
			Type:   EventAdded,
			Source: p.Name(),
			Server: srv,
		}:
		}
		return
	}
	if !existing.server.Equal(srv) {
		select {
		case <-ctx.Done():
		case out <- Event{
			Type:   EventUpdated,
			Source: p.Name(),
			Server: srv,
		}:
		}
	}
}

// acceptSignedTimestamp rejects a signed announcement whose timestamp is older than the newest
// one already accepted from the same cell, so a captured announcement or goodbye cannot be
// replayed inside the MaxProofSkew window to roll a peer back or detach it. Entries older than
// twice the skew window are pruned: such timestamps already fail VerifyAuthProof.
func (p *MDNSProvider) acceptSignedTimestamp(cellID string, ts int64, now time.Time) bool {
	if p.lastSigned == nil {
		p.lastSigned = make(map[string]int64)
	}
	if last, ok := p.lastSigned[cellID]; ok && ts < last {
		return false
	}
	p.lastSigned[cellID] = ts
	if len(p.lastSigned) > 64 {
		cutoff := now.Add(-2 * mesh.MaxProofSkew).Unix()
		for id, seen := range p.lastSigned {
			if seen < cutoff {
				delete(p.lastSigned, id)
			}
		}
	}
	return true
}

// shouldAttachPeer enforces a loop-free P2P hierarchy:
//   - hub absorbs leaf, peer, and higher-ID hub cells
//   - peer absorbs leaf cells and higher-ID peer cells (deterministic tie-breaker avoids mutual double-wrapping)
func (p *MDNSProvider) shouldAttachPeer(ann mesh.PeerAnnouncement) bool {
	peerRole := config.MeshRole(strings.ToLower(strings.TrimSpace(ann.Role)))
	if peerRole == "" {
		peerRole = config.MeshRolePeer
	}

	switch p.meshCfg.Role {
	case config.MeshRoleHub:
		if peerRole == config.MeshRoleLeaf || peerRole == config.MeshRolePeer {
			return true
		}
		return p.selfCellID < ann.CellID
	case config.MeshRolePeer:
		if peerRole == config.MeshRoleLeaf {
			return true
		}
		if peerRole == config.MeshRoleHub {
			return false
		}
		return p.selfCellID < ann.CellID
	default:
		return false
	}
}

func (p *MDNSProvider) announcementToServer(peerName string, ann mesh.PeerAnnouncement) (config.ServerConfig, bool) {
	tr := config.TransportType(strings.ToLower(strings.TrimSpace(ann.Transport)))
	if tr == "" {
		tr = config.TransportHTTP
	}
	if tr != config.TransportHTTP && tr != config.TransportSSE {
		return config.ServerConfig{}, false
	}
	ep := ann.Endpoint
	if !strings.HasPrefix(ep, "/") {
		ep = "/" + ep
	}
	headers := map[string]string{}
	if p.meshCfg.AuthToken != "" {
		headers["Authorization"] = "Bearer " + p.meshCfg.AuthToken
	}

	srv := config.ServerConfig{
		Name:      peerName,
		Transport: tr,
		URL:       fmt.Sprintf("http://%s:%d%s", ann.Host, ann.Port, ep),
		Headers:   headers,
		IsPeer:    true,
		Tags:      []string{"mesh", "mdns", ann.Cluster, ann.Role},
	}
	if err := config.ValidateServerConfig(srv); err != nil {
		return config.ServerConfig{}, false
	}
	return srv, true
}
