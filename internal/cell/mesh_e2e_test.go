package cell_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/cell"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/membrane"
	"github.com/YoonSungHyun-Git/cell-mcp/internal/mesh"
)

func startHTTPTestCell(t *testing.T, ctx context.Context, c *cell.Cell, cfg *config.CellConfig) *httptest.Server {
	t.Helper()
	handler, err := membrane.BuildUpstreamHTTPHandler(membrane.UpstreamOptions{
		Config:     cfg.Upstream,
		CellID:     cfg.Cell.ID,
		MaxHops:    cfg.Mesh.MaxHops,
		Server:     c.Server(),
		StatusFunc: func() any { return c.Status() },
		Logger:     quietLogger(),
	})
	if err != nil {
		t.Fatalf("BuildUpstreamHTTPHandler(%s): %v", cfg.Cell.ID, err)
	}
	srv := httptest.NewServer(handler)
	if err := c.AnnouncePeer(ctx, srv.Listener.Addr().String()); err != nil {
		srv.Close()
		t.Fatalf("AnnouncePeer(%s): %v", cfg.Cell.ID, err)
	}
	return srv
}

func TestCellPhase4MDNSSwarmHierarchicalDiscoveryAndAuth(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	bus := mesh.NewMemoryBus()
	const clusterName = "swarm-prod"
	const sharedToken = "swarm-secret-token"

	// Downstream MCP server attached to Leaf Cell.
	sensorSrv := newTestMCPServer("sensor")
	httpSensor := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return sensorSrv }, nil))
	defer httpSensor.Close()

	// 1. Leaf Cell: hosts `sensor`, announces itself via mDNS (role=leaf).
	leafCfg := config.Default()
	leafCfg.Cell.ID = "cell-leaf"
	leafCfg.Cell.Name = "leaf-node"
	leafCfg.Upstream = config.UpstreamConfig{
		Transport: config.TransportHTTP,
		Endpoint:  "/mcp",
		AuthToken: sharedToken,
	}
	leafCfg.Mesh = config.MeshConfig{
		Enabled:   true,
		Cluster:   clusterName,
		Role:      config.MeshRoleLeaf,
		AuthToken: sharedToken,
		MDNS: config.MDNSConfig{
			Enabled:          true,
			AnnounceInterval: 150 * time.Millisecond,
			PeerTTL:          1 * time.Second,
		},
	}
	leafCfg.Servers = []config.ServerConfig{
		{Name: "sensor", Transport: config.TransportHTTP, URL: httpSensor.URL},
	}
	leafCell, err := cell.New(leafCfg, cell.WithMDNSBus(bus), cell.WithLogger(quietLogger()))
	if err != nil {
		t.Fatalf("leafCell New: %v", err)
	}
	if err := leafCell.Start(ctx); err != nil {
		t.Fatalf("leafCell Start: %v", err)
	}
	leafCell.WaitInitialSync(ctx, 5*time.Second)
	httpLeaf := startHTTPTestCell(t, ctx, leafCell, leafCfg)
	defer httpLeaf.Close()
	defer leafCell.Shutdown()

	// 2. Rogue Leaf Cell with WRONG cluster auth token -> must be rejected by HMAC verification!
	rogueSrv := newTestMCPServer("rogue")
	httpRogueLeaf := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return rogueSrv }, nil))
	defer httpRogueLeaf.Close()

	rogueCfg := config.Default()
	rogueCfg.Cell.ID = "cell-rogue"
	rogueCfg.Upstream = config.UpstreamConfig{
		Transport: config.TransportHTTP,
		Endpoint:  "/mcp",
		AuthToken: "WRONG-TOKEN",
	}
	rogueCfg.Mesh = config.MeshConfig{
		Enabled:   true,
		Cluster:   clusterName,
		Role:      config.MeshRoleLeaf,
		AuthToken: "WRONG-TOKEN",
		MDNS: config.MDNSConfig{
			Enabled:          true,
			AnnounceInterval: 150 * time.Millisecond,
			PeerTTL:          1 * time.Second,
		},
	}
	rogueCfg.Servers = []config.ServerConfig{
		{Name: "rogue", Transport: config.TransportHTTP, URL: httpRogueLeaf.URL},
	}
	rogueCell, err := cell.New(rogueCfg, cell.WithMDNSBus(bus), cell.WithLogger(quietLogger()))
	if err != nil {
		t.Fatalf("rogueCell New: %v", err)
	}
	if err := rogueCell.Start(ctx); err != nil {
		t.Fatalf("rogueCell Start: %v", err)
	}
	defer rogueCell.Shutdown()
	httpRogueCell := startHTTPTestCell(t, ctx, rogueCell, rogueCfg)
	defer httpRogueCell.Close()

	// 3. Mid-Tier Peer Cell (role=peer): zero static config -> auto-discovers `cell-leaf` via mDNS!
	midCfg := config.Default()
	midCfg.Cell.ID = "cell-mid"
	midCfg.Cell.Name = "mid-peer"
	midCfg.Upstream = config.UpstreamConfig{
		Transport: config.TransportHTTP,
		Endpoint:  "/mcp",
		AuthToken: sharedToken,
	}
	midCfg.Mesh = config.MeshConfig{
		Enabled:   true,
		Cluster:   clusterName,
		Role:      config.MeshRolePeer,
		AuthToken: sharedToken,
		MDNS: config.MDNSConfig{
			Enabled:          true,
			AnnounceInterval: 150 * time.Millisecond,
			PeerTTL:          1 * time.Second,
		},
	}
	midCell, err := cell.New(midCfg, cell.WithMDNSBus(bus), cell.WithLogger(quietLogger()))
	if err != nil {
		t.Fatalf("midCell New: %v", err)
	}
	if err := midCell.Start(ctx); err != nil {
		t.Fatalf("midCell Start: %v", err)
	}
	defer midCell.Shutdown()
	httpMid := startHTTPTestCell(t, ctx, midCell, midCfg)
	defer httpMid.Close()

	// 4. Root Hub Cell (role=hub): zero static config -> auto-discovers `cell-mid` and `cell-leaf` via mDNS!
	hubCfg := config.Default()
	hubCfg.Cell.ID = "cell-hub"
	hubCfg.Cell.Name = "root-hub"
	hubCfg.Upstream = config.UpstreamConfig{
		Transport: config.TransportHTTP,
		Endpoint:  "/mcp",
		AuthToken: sharedToken,
	}
	hubCfg.Mesh = config.MeshConfig{
		Enabled:   true,
		Cluster:   clusterName,
		Role:      config.MeshRoleHub,
		AuthToken: sharedToken,
		MDNS: config.MDNSConfig{
			Enabled:          true,
			AnnounceInterval: 150 * time.Millisecond,
			PeerTTL:          1 * time.Second,
		},
	}
	hubCell, err := cell.New(hubCfg, cell.WithMDNSBus(bus), cell.WithLogger(quietLogger()))
	if err != nil {
		t.Fatalf("hubCell New: %v", err)
	}
	if err := hubCell.Start(ctx); err != nil {
		t.Fatalf("hubCell Start: %v", err)
	}
	defer hubCell.Shutdown()

	// Connect an upstream MCP client to the Root Hub Cell.
	serverT, clientT := mcp.NewInMemoryTransports()
	serverSession, err := hubCell.Server().Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatalf("hubCell connect: %v", err)
	}
	defer serverSession.Close()

	upClient := mcp.NewClient(&mcp.Implementation{Name: "swarm-client", Version: "1.0"}, nil)
	clientSession, err := upClient.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("swarm client connect: %v", err)
	}
	defer clientSession.Close()

	// Wait for 3-tier recursive tool: hub -> mid -> leaf -> sensor!
	recursiveTool := "cell-mid__cell-leaf__sensor__echo"
	waitForTool(t, ctx, clientSession, recursiveTool, true)

	// Invoke tool recursively across 3 Cell hops with bearer auth + X-Cell-Hops propagation!
	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      recursiveTool,
		Arguments: map[string]any{"text": "swarm-hello"},
	})
	if err != nil || res.IsError {
		t.Fatalf("3-tier recursive CallTool failed: res=%+v err=%v", res, err)
	}
	if got := res.Content[0].(*mcp.TextContent).Text; got != "sensor:swarm-hello" {
		t.Fatalf("3-tier CallTool result = %q, want sensor:swarm-hello", got)
	}

	// Verify rogue cell was rejected and never attached.
	waitForTool(t, ctx, clientSession, "cell-rogue__rogue__echo", false)

	snap := hubCell.Status()
	if !snap.Mesh.Enabled || !snap.Mesh.MDNSEnabled || snap.Mesh.Cluster != clusterName || snap.Mesh.PeerCount < 1 {
		t.Fatalf("unexpected hub mesh status: %+v", snap.Mesh)
	}

	// Shut down Leaf Cell -> mDNS TTL=0 goodbye propagates and removes its tools cleanly!
	leafCell.Shutdown()
	httpLeaf.Close()

	waitForTool(t, ctx, clientSession, "cell-leaf__sensor__echo", false)
}

func TestCellPhase4StaticWANPeersInheritMeshAuth(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	leafMCP := newTestMCPServer("remote-db")
	httpLeafMCP := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return leafMCP }, nil))
	defer httpLeafMCP.Close()

	// Remote Peer Cell requiring shared mesh token.
	remoteCfg := config.Default()
	remoteCfg.Cell.ID = "cell-cloud-west"
	remoteCfg.Upstream = config.UpstreamConfig{
		Transport: config.TransportHTTP,
		Endpoint:  "/mcp",
	}
	remoteCfg.Mesh = config.MeshConfig{
		Enabled:   true,
		Cluster:   "global",
		AuthToken: "wan-mesh-secret",
	}
	remoteCfg.Servers = []config.ServerConfig{
		{Name: "db", Transport: config.TransportHTTP, URL: httpLeafMCP.URL},
	}
	remoteCell, err := cell.New(remoteCfg, cell.WithLogger(quietLogger()))
	if err != nil {
		t.Fatalf("remoteCell New: %v", err)
	}
	if err := remoteCell.Start(ctx); err != nil {
		t.Fatalf("remoteCell Start: %v", err)
	}
	defer remoteCell.Shutdown()
	remoteCell.WaitInitialSync(ctx, 5*time.Second)

	httpRemote := startHTTPTestCell(t, ctx, remoteCell, remoteCfg)
	defer httpRemote.Close()

	// Local Cell declares remote peer under `mesh.peers` (no explicit per-peer header needed!).
	localCfg := config.Default()
	localCfg.Cell.ID = "cell-local-mac"
	localCfg.Mesh = config.MeshConfig{
		Enabled:   true,
		Cluster:   "global",
		AuthToken: "wan-mesh-secret",
		Peers: []config.PeerConfig{
			{Name: "cloud-west", URL: httpRemote.URL + "/mcp"},
		},
	}
	localCell, err := cell.New(localCfg, cell.WithLogger(quietLogger()))
	if err != nil {
		t.Fatalf("localCell New: %v", err)
	}
	if err := localCell.Start(ctx); err != nil {
		t.Fatalf("localCell Start: %v", err)
	}
	defer localCell.Shutdown()

	serverT, clientT := mcp.NewInMemoryTransports()
	serverSession, err := localCell.Server().Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatalf("localCell connect: %v", err)
	}
	defer serverSession.Close()

	upClient := mcp.NewClient(&mcp.Implementation{Name: "wan-client", Version: "1.0"}, nil)
	clientSession, err := upClient.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("wan client connect: %v", err)
	}
	defer clientSession.Close()

	waitForTool(t, ctx, clientSession, "cloud-west__db__echo", true)
	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "cloud-west__db__echo",
		Arguments: map[string]any{"text": "wan-ping"},
	})
	if err != nil || res.IsError {
		t.Fatalf("WAN peer call failed: res=%+v err=%v", res, err)
	}
	if got := res.Content[0].(*mcp.TextContent).Text; got != "remote-db:wan-ping" {
		t.Fatalf("WAN peer result = %q, want remote-db:wan-ping", got)
	}
}
