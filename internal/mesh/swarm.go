package mesh

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"time"
)

// Packet represents a single raw mDNS datagram received from the network or bus.
type Packet struct {
	Data   []byte
	FromIP string
}

// PacketTransport abstracts mDNS packet broadcast and reception so real LAN nodes
// use UDP multicast while unit/E2E tests can use an in-memory MemoryBus deterministically.
type PacketTransport interface {
	Send(data []byte) error
	Receive(ctx context.Context) (Packet, error)
	Close() error
}

// UDPMulticastTransport implements PacketTransport over RFC 6762 UDP multicast (224.0.0.251:5353).
type UDPMulticastTransport struct {
	groupAddr *net.UDPAddr
	recvConn  *net.UDPConn
	sendConn  *net.UDPConn
}

// OpenUDPMulticast opens a UDP multicast listener and sender on multicastAddr (default 224.0.0.251:5353).
func OpenUDPMulticast(multicastAddr string) (*UDPMulticastTransport, error) {
	if multicastAddr == "" {
		multicastAddr = DefaultMulticastAddr
	}
	gaddr, err := net.ResolveUDPAddr("udp4", multicastAddr)
	if err != nil {
		return nil, fmt.Errorf("resolving multicast addr %q: %w", multicastAddr, err)
	}
	recvConn, err := net.ListenMulticastUDP("udp4", nil, gaddr)
	if err != nil {
		return nil, fmt.Errorf("listening multicast %q: %w", multicastAddr, err)
	}
	_ = recvConn.SetReadBuffer(65536)

	sendConn, err := net.DialUDP("udp4", nil, gaddr)
	if err != nil {
		_ = recvConn.Close()
		return nil, fmt.Errorf("dialing multicast %q: %w", multicastAddr, err)
	}
	return &UDPMulticastTransport{
		groupAddr: gaddr,
		recvConn:  recvConn,
		sendConn:  sendConn,
	}, nil
}

func (u *UDPMulticastTransport) Send(data []byte) error {
	_, err := u.sendConn.Write(data)
	return err
}

func (u *UDPMulticastTransport) Receive(ctx context.Context) (Packet, error) {
	buf := make([]byte, 4096)
	for {
		if ctx.Err() != nil {
			return Packet{}, ctx.Err()
		}
		_ = u.recvConn.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
		n, src, err := u.recvConn.ReadFromUDP(buf)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return Packet{}, err
		}
		out := make([]byte, n)
		copy(out, buf[:n])
		fromIP := ""
		if src != nil && src.IP != nil {
			fromIP = src.IP.String()
		}
		return Packet{Data: out, FromIP: fromIP}, nil
	}
}

func (u *UDPMulticastTransport) Close() error {
	err1 := u.sendConn.Close()
	err2 := u.recvConn.Close()
	if err1 != nil {
		return err1
	}
	return err2
}

// MemoryBus is an in-process broadcast bus implementing PacketTransport via Attach()
// endpoints — ideal for deterministic multi-Cell P2P mesh tests without OS multicast dependency.
type MemoryBus struct {
	mu   sync.RWMutex
	subs map[*memoryEndpoint]struct{}
}

// NewMemoryBus creates a new in-memory mDNS broadcast bus.
func NewMemoryBus() *MemoryBus {
	return &MemoryBus{
		subs: make(map[*memoryEndpoint]struct{}),
	}
}

// Attach returns a PacketTransport connected to this MemoryBus.
func (b *MemoryBus) Attach() PacketTransport {
	ep := &memoryEndpoint{
		bus:  b,
		ch:   make(chan Packet, 64),
		done: make(chan struct{}),
	}
	b.mu.Lock()
	b.subs[ep] = struct{}{}
	b.mu.Unlock()
	return ep
}

func (b *MemoryBus) broadcast(data []byte) {
	copied := make([]byte, len(data))
	copy(copied, data)
	b.mu.RLock()
	defer b.mu.RUnlock()
	for ep := range b.subs {
		select {
		case ep.ch <- Packet{Data: copied, FromIP: "127.0.0.1"}:
		default:
		}
	}
}

func (b *MemoryBus) detach(ep *memoryEndpoint) {
	b.mu.Lock()
	delete(b.subs, ep)
	b.mu.Unlock()
}

type memoryEndpoint struct {
	bus       *MemoryBus
	ch        chan Packet
	done      chan struct{}
	closeOnce sync.Once
}

func (e *memoryEndpoint) Send(data []byte) error {
	e.bus.broadcast(data)
	return nil
}

func (e *memoryEndpoint) Receive(ctx context.Context) (Packet, error) {
	select {
	case <-ctx.Done():
		return Packet{}, ctx.Err()
	case <-e.done:
		return Packet{}, net.ErrClosed
	case pkt := <-e.ch:
		return pkt, nil
	}
}

func (e *memoryEndpoint) Close() error {
	e.closeOnce.Do(func() {
		e.bus.detach(e)
		close(e.done)
	})
	return nil
}

// Announcer periodically broadcasts a Cell's mDNS presence and answers incoming PTR queries,
// emitting a TTL=0 goodbye packet upon clean shutdown.
type Announcer struct {
	ann       PeerAnnouncement
	secret    string
	interval  time.Duration
	transport PacketTransport
	logger    *slog.Logger

	cancel context.CancelFunc
	done   chan struct{}
}

// NewAnnouncer builds an mDNS peer beacon announcer. When secret is non-empty, every
// packet carries a fresh timestamp and an HMAC proof (see ComputeAuthProof).
func NewAnnouncer(ann PeerAnnouncement, secret string, interval time.Duration, transport PacketTransport, logger *slog.Logger) *Announcer {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	if ann.TTL == 0 {
		ann.TTL = uint32((interval * 3).Seconds())
		if ann.TTL < 10 {
			ann.TTL = 10
		}
	}
	if logger == nil {
		logger = slog.Default()
	}
	ann.ApplyDefaults()
	ann.AuthProof = ""
	return &Announcer{
		ann:       ann,
		secret:    secret,
		interval:  interval,
		transport: transport,
		logger:    logger.With("component", "mdns-announcer", "cell_id", ann.CellID),
	}
}

// packet encodes a freshly timestamped and signed announcement with the given TTL.
func (a *Announcer) packet(ttl uint32) ([]byte, error) {
	ann := a.ann
	ann.TTL = ttl
	ann.Timestamp = time.Now().Unix()
	ann.AuthProof = ComputeAuthProof(a.secret, ann)
	return EncodeMDNSAnnouncement(ann)
}

func (a *Announcer) send(ttl uint32) error {
	pkt, err := a.packet(ttl)
	if err != nil {
		return err
	}
	return a.transport.Send(pkt)
}

// Start begins periodic mDNS announcements and query responses in the background.
func (a *Announcer) Start(parentCtx context.Context) error {
	if _, err := a.packet(a.ann.TTL); err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(parentCtx)
	a.cancel = cancel
	a.done = make(chan struct{})

	go func() {
		defer close(a.done)
		defer func() {
			// Best-effort goodbye packet on shutdown.
			_ = a.send(0)
			_ = a.transport.Close()
		}()

		// Immediate initial announcement.
		if err := a.send(a.ann.TTL); err != nil {
			a.logger.Debug("initial mDNS announce failed", "err", err)
		}

		// Respond to incoming mDNS PTR queries for immediate discovery.
		go func() {
			for {
				in, err := a.transport.Receive(ctx)
				if err != nil {
					return
				}
				if IsMDNSQuery(in.Data) {
					_ = a.send(a.ann.TTL)
				}
			}
		}()

		ticker := time.NewTicker(a.interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := a.send(a.ann.TTL); err != nil {
					a.logger.Debug("periodic mDNS announce failed", "err", err)
				}
			}
		}
	}()

	a.logger.Info("mDNS peer announcer started",
		"cluster", a.ann.Cluster,
		"host", a.ann.Host,
		"port", a.ann.Port,
		"role", a.ann.Role,
	)
	return nil
}

// Stop sends a goodbye packet and waits for the announcer goroutine to exit.
func (a *Announcer) Stop() {
	if a.cancel != nil {
		a.cancel()
	}
	if a.done != nil {
		<-a.done
	}
}
