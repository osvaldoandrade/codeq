package raft

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"

	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
)

// Security puts TLS under the Raft transport (ADR 0022). Both ends of a
// connection present a certificate, and Accept and Dial have to check the one
// of the other end: whoever passes may speak Raft. Without a Security, which
// is a nil one, a node speaks plaintext.
//
// The two Plaintext fields are for a cluster that moves from plaintext to TLS
// while it runs. Its nodes restart one at a time, and each of them has to
// understand peers that are one step ahead or behind.
type Security struct {
	// Accept is for the connections of peers and Dial for the ones to them.
	Accept, Dial *tls.Config
	// AcceptPlaintext lets peers in that do not use TLS.
	AcceptPlaintext bool
	// DialPlaintext opens the connections to the peers without TLS.
	DialPlaintext bool
	// Logger receives a warning about the peers that are refused.
	Logger *slog.Logger

	// timeout is for tests; zero selects transportTimeout.
	timeout  time.Duration
	refusals refusals
}

const (
	// recordHandshake is the first byte of a TLS connection. A plaintext one
	// starts with the group of the shared listener, whose first byte is 0, or
	// with the type of an RPC, a number below 5.
	recordHandshake = 0x16

	directionAccepted = "accepted"
	directionDialed   = "dialed"
	outcomeTLS        = "tls"
	outcomePlaintext  = "plaintext"
	outcomeFailed     = "failed"
)

var (
	// errPlaintextPeer refuses a peer that does not use TLS.
	errPlaintextPeer = errors.New("the peer does not use TLS")
	// errNothingSent ends a connection on which nothing arrived: a health check
	// or a port scan, and no peer.
	errNothingSent = errors.New("the connection ended before anything was sent")
)

// accept returns the connection to speak Raft on: TLS over raw once the
// handshake is done, or raw as it is for a peer that may speak plaintext. It
// logs and closes a connection that it refuses. One that stays silent is
// closed after a while.
func (s *Security) accept(raw net.Conn) (net.Conn, error) {
	_ = raw.SetDeadline(time.Now().Add(cmp.Or(s.timeout, transportTimeout)))
	conn, outcome, err := s.identify(raw)
	if err != nil {
		_ = raw.Close()
		s.refuse(raw.RemoteAddr(), err)
		return nil, err
	}
	_ = raw.SetDeadline(time.Time{})
	countConnection(directionAccepted, outcome)
	return conn, nil
}

// identify tells TLS from plaintext by the first byte of the connection, which
// whoever reads next gets as well.
func (s *Security) identify(raw net.Conn) (conn net.Conn, outcome string, err error) {
	first := make([]byte, 1)
	if _, err := io.ReadFull(raw, first); err != nil {
		return nil, "", errNothingSent
	}
	peeked := &peekedConn{Conn: raw, data: io.MultiReader(bytes.NewReader(first), raw)}
	if first[0] != recordHandshake {
		if !s.AcceptPlaintext {
			return nil, "", errPlaintextPeer
		}
		return peeked, outcomePlaintext, nil
	}
	secure := tls.Server(peeked, s.Accept)
	return secure, outcomeTLS, secure.Handshake()
}

func (s *Security) refuse(from net.Addr, err error) {
	if errors.Is(err, errNothingSent) {
		return
	}
	countConnection(directionAccepted, outcomeFailed)
	host, _, _ := net.SplitHostPort(from.String())
	if s.refusals.due(host, time.Now()) {
		s.Logger.Warn("refused a connection to the Raft port",
			"event", "codeq_raft_connection_refused", "remote", from.String(), "err", err)
	}
}

// dial connects to the peer at address. The timeout is for the connection and
// the handshake together.
func (s *Security) dial(address hraft.ServerAddress, timeout time.Duration) (net.Conn, error) {
	if s == nil {
		return net.DialTimeout("tcp", string(address), timeout)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	raw, err := new(net.Dialer).DialContext(ctx, "tcp", string(address))
	if err != nil {
		return nil, err
	}
	if s.DialPlaintext {
		countConnection(directionDialed, outcomePlaintext)
		return raw, nil
	}
	conn := tls.Client(raw, s.Dial)
	if err := conn.HandshakeContext(ctx); err != nil {
		_ = raw.Close()
		countConnection(directionDialed, outcomeFailed)
		return nil, fmt.Errorf("TLS with the Raft peer at %s: %w", address, err)
	}
	countConnection(directionDialed, outcomeTLS)
	return conn, nil
}

func countConnection(direction, outcome string) {
	metrics.RaftConnectionsTotal.WithLabelValues(direction, outcome).Inc()
}

// peekedConn is a connection whose first byte has been looked at.
type peekedConn struct {
	net.Conn
	data io.Reader
}

func (c *peekedConn) Read(p []byte) (int, error) { return c.data.Read(p) }

// refusals keeps the log readable: a peer that is refused comes back several
// times a second, for as long as nobody corrects it.
type refusals struct {
	mu   sync.Mutex
	said map[string]time.Time
}

const (
	// refusalInterval is how often the log repeats that a host is refused.
	refusalInterval = time.Minute
	// maxRefusedHosts bounds what is remembered. No cluster has so many
	// nodes, so more of them are a scan.
	maxRefusedHosts = 256
)

// due reports whether the log should say now that host was refused.
func (r *refusals) due(host string, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if last, ok := r.said[host]; ok && now.Sub(last) < refusalInterval {
		return false
	}
	if r.said == nil || len(r.said) >= maxRefusedHosts {
		r.said = make(map[string]time.Time)
	}
	r.said[host] = now
	return true
}

// secureLayer is the transport of a shard that listens on a port of its own.
// It is what hraft.NewTCPTransport opens, with a Security.
type secureLayer struct {
	net.Listener
	security *Security
}

// listenSecure listens on addr, which has to be the address the peers reach
// this node at, because it is the one the shard announces.
func listenSecure(addr string, security *Security) (*secureLayer, error) {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	if err := ValidateAdvertiseAddr(listener.Addr().String()); err != nil {
		_ = listener.Close()
		return nil, err
	}
	return &secureLayer{Listener: listener, security: security}, nil
}

// Accept returns a connection at once. Its first Read or Write makes the
// handshake.
func (l *secureLayer) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &acceptedConn{Conn: conn, security: l.security}, nil
}

// Dial connects to the shard of a peer.
func (l *secureLayer) Dial(address hraft.ServerAddress, timeout time.Duration) (net.Conn, error) {
	return l.security.dial(address, timeout)
}

// acceptedConn is a connection of a secureLayer. Its handshake waits until the
// transport reads, which it does for every connection in a goroutine of its
// own. Accept cannot make it, because one client that stays silent would keep
// all the peers waiting.
type acceptedConn struct {
	net.Conn
	security *Security
	once     sync.Once
	// peer is what accept returned, nil when it refused the connection.
	peer net.Conn
}

// open returns the connection to speak Raft on. A refused one ends like one
// that the other end has closed, which the transport does not log: accept has
// logged the reason.
func (c *acceptedConn) open() (net.Conn, error) {
	c.once.Do(func() {
		if peer, err := c.security.accept(c.Conn); err == nil {
			c.peer = peer
		}
	})
	if c.peer == nil {
		return nil, io.EOF
	}
	return c.peer, nil
}

func (c *acceptedConn) Read(p []byte) (int, error) {
	peer, err := c.open()
	if err != nil {
		return 0, err
	}
	return peer.Read(p)
}

func (c *acceptedConn) Write(p []byte) (int, error) {
	peer, err := c.open()
	if err != nil {
		return 0, err
	}
	return peer.Write(p)
}

// Close closes the connection, whether its handshake was made or not.
func (c *acceptedConn) Close() error {
	c.once.Do(func() { c.peer = c.Conn })
	if c.peer == nil {
		return nil // accept closed it
	}
	return c.peer.Close()
}
