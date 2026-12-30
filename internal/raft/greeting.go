package raft

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"

	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
)

// The nodes of a cluster run builds with the same data format
// (datadir.FormatVersion): what one of them replicates, the others apply. So
// every connection between two nodes for Raft begins with a greeting. The node
// that dials says its data format, the node that accepts answers with its own,
// and each of them ends the connection when the other one says another number
// or none. That happens before a request of Raft is read, so a node of
// another format exchanges nothing with the group: no entry, no snapshot, no
// vote and no heartbeat. A build that knows no greeting says none, and is
// refused like any other.
//
// The greeting is the innermost thing on a connection: it comes after TLS and
// after the number of the shard group on a shared listener.

const (
	// greetingSize is the length of a greeting: the mark and the data format.
	greetingSize = 8
	// hangUpTimeout is how long a node that is not admitted waits for a greeting
	// before it hangs up. A peer sends it as soon as it has connected.
	hangUpTimeout = time.Second
)

// greetingMark begins a greeting. Its first byte is neither the first byte of
// a TLS connection nor the type of an RPC, so that a node which expects one of
// those does not take a greeting for it.
var greetingMark = [4]byte{0xC0, 'd', 'f', 'v'}

// greetingLayer is the listener of a group with the greeting on every
// connection.
type greetingLayer struct {
	hraft.StreamLayer
	format  uint32
	logger  *slog.Logger
	refused *RefusedPeers
}

// greeting puts the greeting on the connections of layer.
func greeting(layer hraft.StreamLayer, cfg Config) *greetingLayer {
	format := cfg.DataFormat
	if format == 0 {
		format = datadir.FormatVersion
	}
	refused := cfg.Refused
	if refused == nil {
		refused = &RefusedPeers{}
	}
	return &greetingLayer{StreamLayer: layer, format: format, logger: cfg.logger(), refused: refused}
}

// Dial connects to the group on another node and exchanges the greeting. It
// returns a DataFormatError when the other end says another data format, or
// none.
func (l *greetingLayer) Dial(address hraft.ServerAddress, timeout time.Duration) (net.Conn, error) {
	conn, err := l.StreamLayer.Dial(address, timeout)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(timeout))
	if _, err := conn.Write(l.own()); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("say the data format to %s: %w", address, err)
	}
	theirs, _, err := readGreeting(conn)
	_ = conn.SetDeadline(time.Time{})
	if err == nil && theirs == l.format {
		l.refused.forget(string(address))
		return conn, nil
	}
	_ = conn.Close()
	// The library logs every request that fails for it, at this level. Those
	// lines are left out (logSink), and this one stands for them.
	refusal := &DataFormatError{Peer: string(address), Ours: l.format, Theirs: theirs, Said: err == nil}
	l.say(slog.LevelError, string(address), "raft: no connection to a peer that does not have the data format of this node", refusal)
	return nil, refusal
}

// Accept returns a connection at once. Its first Read or Write exchanges the
// greeting, which the transport does for every connection in a goroutine of
// its own: one client that stays silent keeps nobody else waiting.
func (l *greetingLayer) Accept() (net.Conn, error) {
	conn, err := l.StreamLayer.Accept()
	if err != nil {
		return nil, err
	}
	return &greetedConn{Conn: conn, layer: l}, nil
}

func (l *greetingLayer) own() []byte {
	out := make([]byte, 0, greetingSize)
	return binary.BigEndian.AppendUint32(append(out, greetingMark[:]...), l.format)
}

// say logs a refusal, once for each peer and not with every connection.
func (l *greetingLayer) say(level slog.Level, peer, message string, refusal *DataFormatError) {
	if l.refused.first(peer) {
		l.logger.Log(context.Background(), level, message, "event", "codeq_raft_data_format_refused", "peer", peer,
			"dataFormatVersion", refusal.Ours, "theirs", refusal.Theirs, "err", refusal.Error())
	}
}

// readGreeting reads the greeting of the other end. sent says whether the
// other end has sent anything at all.
func readGreeting(conn net.Conn) (format uint32, sent bool, err error) {
	var got [greetingSize]byte
	n, err := io.ReadFull(conn, got[:])
	if err != nil {
		return 0, n > 0, err
	}
	if [4]byte(got[:4]) != greetingMark {
		return 0, true, errNoGreeting
	}
	return binary.BigEndian.Uint32(got[4:]), true, nil
}

// errNoGreeting reports a connection that begins with something else than a
// greeting.
var errNoGreeting = errors.New("the connection does not begin with a data format")

// greetedConn is a connection that a greetingLayer has accepted.
type greetedConn struct {
	net.Conn
	layer *greetingLayer
	once  sync.Once
	// err is why the connection is not one to speak Raft on.
	err error
}

// open exchanges the greeting once. A refused connection ends like one that
// the other end has closed, which the transport does not log: say has logged
// the reason.
func (c *greetedConn) open() error {
	c.once.Do(func() {
		if c.err = c.greet(transportTimeout); c.err != nil {
			_ = c.Close()
			c.err = io.EOF
		}
	})
	return c.err
}

// hangUp ends the connection of a node that is not admitted. The node answers
// the greeting first, so that the other end knows that it has reached a node of
// its own data format which does not listen yet.
func (c *greetedConn) hangUp() {
	c.once.Do(func() {
		_ = c.greet(hangUpTimeout)
		c.err = io.EOF
	})
	_ = c.Close()
}

// greet reads the greeting of the node that dialed and answers it, and gives
// the other end the time within to send it. The answer goes out whatever the
// number is, so that the other end can say whom it has reached.
func (c *greetedConn) greet(within time.Duration) error {
	l := c.layer
	// The layers below set and clear deadlines of their own while they shake
	// hands, so the time is kept here and ends the read that is under way.
	var (
		mu   sync.Mutex
		over bool
	)
	silent := time.AfterFunc(within, func() {
		mu.Lock()
		defer mu.Unlock()
		if !over {
			_ = c.SetDeadline(time.Now())
		}
	})
	defer func() {
		silent.Stop()
		mu.Lock()
		defer mu.Unlock()
		over = true
		_ = c.SetDeadline(time.Time{})
	}()
	theirs, sent, err := readGreeting(c.Conn)
	if err != nil && !sent {
		return err // a health check or a port scan, and no peer
	}
	peer, _, _ := net.SplitHostPort(c.RemoteAddr().String())
	said := err == nil
	if said {
		if _, err := c.Conn.Write(l.own()); err != nil {
			return err
		}
		if theirs == l.format {
			return nil
		}
	}
	refusal := &DataFormatError{Peer: peer, Ours: l.format, Theirs: theirs, Said: said}
	l.say(slog.LevelWarn, peer, "raft: closed the connection of a peer that does not have the data format of this node", refusal)
	return refusal
}

func (c *greetedConn) Read(p []byte) (int, error) {
	if err := c.open(); err != nil {
		return 0, err
	}
	return c.Conn.Read(p)
}

func (c *greetedConn) Write(p []byte) (int, error) {
	if err := c.open(); err != nil {
		return 0, err
	}
	return c.Conn.Write(p)
}

// DataFormatError reports a node at the other end of a Raft connection whose
// build reads and writes another data format than this one, or does not say
// which.
type DataFormatError struct {
	// Peer is the address that was dialed, or the host that dialed.
	Peer string
	// Ours and Theirs are the data formats of the two ends. Theirs counts only
	// with Said.
	Ours, Theirs uint32
	// Said is false when the other end named no data format: it ended the
	// connection, or it sent something else.
	Said bool
}

func (e *DataFormatError) Error() string {
	if !e.Said {
		return fmt.Sprintf("%s did not say its data format, and this node has data format %d: "+
			"it runs a build that names none, or it ended the connection", e.Peer, e.Ours)
	}
	return fmt.Sprintf("%s has data format %d and this node has data format %d: "+
		"the nodes of a cluster run builds with the same data format", e.Peer, e.Theirs, e.Ours)
}

// RefusedPeers remembers which peers the log has named for their data format,
// so that it names each of them once and not with every connection. A peer is
// the address that this node dials, or the host that dials this node. The
// groups of a node share one (Config.Refused), and the zero value is ready.
type RefusedPeers struct {
	mu    sync.Mutex
	named map[string]struct{}
}

// first reports whether the log has not named peer yet, and remembers it.
func (n *RefusedPeers) first(peer string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if _, named := n.named[peer]; named {
		return false
	}
	if n.named == nil || len(n.named) >= maxRefusedHosts {
		n.named = make(map[string]struct{})
	}
	n.named[peer] = struct{}{}
	return true
}

// forget lets the log name peer again: a connection to it was made.
func (n *RefusedPeers) forget(peer string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	delete(n.named, peer)
}
