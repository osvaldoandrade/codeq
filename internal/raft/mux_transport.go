package raft

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"

	hraft "github.com/hashicorp/raft"
)

// MuxAcceptor owns one TCP listener and demultiplexes incoming raft
// connections to per-shard StreamLayers by a uint32 group ID written
// on the connection as the first 4 bytes after dial.
//
// This is the M2.T3 foundation: instead of every Pebble shard binding
// its own TCP port for raft, every shard shares one port. The wire
// shape is intentionally minimal — a 4-byte BE group ID prefix on
// every accept, then the raw hraft.NetworkTransport protocol takes
// over. No new RPCs, no protobuf, no breaking change to hashicorp/raft.
type MuxAcceptor struct {
	listener net.Listener
	// advertise is what every registered group announces to its peers;
	// nil announces the listener address (single voter, tests).
	advertise net.Addr
	// security is the TLS of every group's connections; nil is plaintext.
	security *Security

	mu     sync.Mutex
	groups map[uint32]*muxStreamLayer
	closed bool
	// done is closed by Close, and ends the accept loop when it pauses.
	done chan struct{}

	logger *slog.Logger
}

// After an error the accept loop waits this long before it tries again, twice as long
// after the next one, and so on. net/http and hashicorp/raft wait as long.
const (
	minAcceptPause = 5 * time.Millisecond
	maxAcceptPause = time.Second
)

// NewMuxAcceptor opens a TCP listener at bindAddr and starts the
// accept loop. Each call to RegisterGroup returns a StreamLayer that
// receives connections whose group-ID prefix matches. Its groups
// advertise the listener address; a multi-voter deployment that binds a
// wildcard address must use NewMuxAcceptorAdvertising instead.
func NewMuxAcceptor(bindAddr string, logger *slog.Logger) (*MuxAcceptor, error) {
	return NewMuxAcceptorAdvertising(bindAddr, "", nil, logger)
}

// NewMuxAcceptorAdvertising is NewMuxAcceptor whose groups advertise
// advertise (this voter's own peer address, e.g.
// "codeq-0.ns.svc.cluster.local:7000") instead of the listener address.
// An empty advertise keeps the listener address. Peers only see the
// advertised address in RPC headers; they keep dialing the addresses in
// the replicated Raft configuration.
//
// With a security the connections of all groups use TLS, and the group ID
// travels inside it. A nil one is plaintext.
func NewMuxAcceptorAdvertising(bindAddr, advertise string, security *Security, logger *slog.Logger) (*MuxAcceptor, error) {
	var adv net.Addr
	if advertise != "" {
		if err := ValidateAdvertiseAddr(advertise); err != nil {
			return nil, fmt.Errorf("mux: %w", err)
		}
		adv = advertisedAddr(advertise)
	}
	l, err := net.Listen("tcp", bindAddr)
	if err != nil {
		return nil, fmt.Errorf("mux listen %s: %w", bindAddr, err)
	}
	a := newMuxAcceptor(l, adv, security, logger)
	// goroutine: ends with Close.
	go a.acceptLoop()
	return a, nil
}

// newMuxAcceptor returns an acceptor whose accept loop does not run yet.
func newMuxAcceptor(l net.Listener, advertise net.Addr, security *Security, logger *slog.Logger) *MuxAcceptor {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &MuxAcceptor{
		listener:  l,
		advertise: advertise,
		security:  security,
		groups:    make(map[uint32]*muxStreamLayer),
		done:      make(chan struct{}),
		logger:    logger,
	}
}

// Addr returns the actual bind address of the underlying listener
// (useful when bindAddr was passed as ":0" for an ephemeral port).
func (a *MuxAcceptor) Addr() net.Addr { return a.listener.Addr() }

// AdvertiseAddr returns the address every registered group announces to
// its peers: the configured advertise address, else the listener address.
func (a *MuxAcceptor) AdvertiseAddr() net.Addr {
	if a.advertise != nil {
		return a.advertise
	}
	return a.listener.Addr()
}

// Close stops the accept loop and closes the underlying listener and
// every registered StreamLayer. After Close, all registered
// StreamLayers' Accept() unblock with a "closed" error.
func (a *MuxAcceptor) Close() error {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil
	}
	a.closed = true
	close(a.done)
	groups := a.groups
	a.groups = nil
	a.mu.Unlock()

	_ = a.listener.Close()
	for _, g := range groups {
		g.closeQueue()
	}
	return nil
}

// RegisterGroup returns a StreamLayer that owns connections matching
// the given groupID. Each groupID must be registered exactly once per
// MuxAcceptor — duplicate registration returns an error.
//
// The returned StreamLayer dials peers at `peerAddr` (the peer's
// MuxAcceptor address) using the same wire shape — emits the groupID
// prefix on connect, then yields the raw connection.
func (a *MuxAcceptor) RegisterGroup(groupID uint32) (hraft.StreamLayer, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil, errors.New("mux: acceptor closed")
	}
	if _, exists := a.groups[groupID]; exists {
		return nil, fmt.Errorf("mux: groupID %d already registered", groupID)
	}
	sl := newMuxStreamLayer(a, groupID)
	a.groups[groupID] = sl
	return sl, nil
}

// acceptLoop drives the underlying listener. For each connection it
// reads the 4-byte BE group ID, looks up the StreamLayer, and pushes
// the connection onto that layer's queue. Malformed or unknown
// connections are closed.
//
// A process that has no file descriptor left cannot accept anything, and the connection
// stays where it is, so the next try fails at once as well. That is why the loop pauses
// after an error. It logs the first one of a row.
func (a *MuxAcceptor) acceptLoop() {
	var pause time.Duration
	for {
		conn, err := a.listener.Accept()
		switch {
		case err == nil:
			pause = 0
			go a.routeConn(conn)
			continue
		case errors.Is(err, net.ErrClosed):
			return
		case pause == 0:
			a.logger.Warn("raft: cannot accept a connection, trying again until it works", "err", err)
		}
		pause = min(max(2*pause, minAcceptPause), maxAcceptPause)
		select {
		case <-a.done:
			return
		case <-time.After(pause):
		}
	}
}

func (a *MuxAcceptor) routeConn(conn net.Conn) {
	if a.security != nil {
		var err error
		if conn, err = a.security.accept(conn); err != nil {
			return
		}
	}
	// Reading the prefix is a tiny operation — a 1s deadline keeps a
	// half-open connection from blocking the route goroutine forever.
	_ = conn.SetReadDeadline(time.Now().Add(1 * time.Second))
	var idBuf [4]byte
	if _, err := io.ReadFull(conn, idBuf[:]); err != nil {
		_ = conn.Close()
		return
	}
	_ = conn.SetReadDeadline(time.Time{}) // clear deadline; raft uses its own
	groupID := binary.BigEndian.Uint32(idBuf[:])

	a.mu.Lock()
	sl, ok := a.groups[groupID]
	a.mu.Unlock()
	if !ok {
		if idBuf[0] == recordHandshake && a.security == nil {
			a.logger.Warn("raft: closed a connection that uses TLS, because tls.raft.mode is off", "remote", conn.RemoteAddr().String())
		} else {
			a.logger.Warn("raft: closed a connection for a shard that this node does not have", "shard", groupID)
		}
		_ = conn.Close()
		return
	}
	sl.push(conn)
}

// muxStreamLayer is the per-group StreamLayer surface that hraft's
// NetworkTransport sees. Accept() pops connections routed to this
// group's ID; Dial() opens a new TCP connection to the target and
// writes the group ID prefix before handing off.
type muxStreamLayer struct {
	parent  *MuxAcceptor
	groupID uint32

	queue  chan net.Conn
	closed chan struct{}
}

func newMuxStreamLayer(parent *MuxAcceptor, groupID uint32) *muxStreamLayer {
	return &muxStreamLayer{
		parent:  parent,
		groupID: groupID,
		queue:   make(chan net.Conn, 32),
		closed:  make(chan struct{}),
	}
}

func (l *muxStreamLayer) push(conn net.Conn) {
	select {
	case l.queue <- conn:
	case <-l.closed:
		_ = conn.Close()
	}
}

func (l *muxStreamLayer) closeQueue() {
	select {
	case <-l.closed:
	default:
		close(l.closed)
	}
	// Drain anything queued.
drain:
	for {
		select {
		case c := <-l.queue:
			_ = c.Close()
		default:
			break drain
		}
	}
}

// --- net.Listener ---

// Accept returns the next routed connection for this group. Blocks
// until a connection arrives or the layer is closed.
func (l *muxStreamLayer) Accept() (net.Conn, error) {
	select {
	case c := <-l.queue:
		return c, nil
	case <-l.closed:
		return nil, errors.New("mux: stream layer closed")
	}
}

func (l *muxStreamLayer) Close() error {
	l.closeQueue()
	return nil
}

// Addr is the address hraft.NetworkTransport advertises as this voter
// (RPC header Addr, persisted votes, the leader address followers record),
// so it must be this voter's own peer address, never the shared wildcard
// listener address.
func (l *muxStreamLayer) Addr() net.Addr { return l.parent.AdvertiseAddr() }

// --- hraft.StreamLayer ---

// Dial opens a connection to address, with TLS if the acceptor has a
// Security, and prefixes it with this group's ID. The prefix has already
// been written on the returned conn: hraft.NetworkTransport then runs its
// usual RPC protocol on top.
func (l *muxStreamLayer) Dial(address hraft.ServerAddress, timeout time.Duration) (net.Conn, error) {
	conn, err := l.parent.security.dial(address, timeout)
	if err != nil {
		return nil, err
	}
	var idBuf [4]byte
	binary.BigEndian.PutUint32(idBuf[:], l.groupID)
	if _, err := conn.Write(idBuf[:]); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("mux dial %s: write groupID: %w", address, err)
	}
	return conn, nil
}
