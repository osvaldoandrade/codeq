package raft

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

func TestPeerDialer_ServerAddr(t *testing.T) {
	p := newPeerDialer("node-1", map[string]string{"node-2": "127.0.0.1:9002"})
	p.local = "node-1.ns:7000"

	if got, err := p.ServerAddr("node-2"); err != nil || got != "127.0.0.1:9002" {
		t.Fatalf("ServerAddr(node-2) = %q, %v; want the dial address", got, err)
	}
	// The transport encodes this node's own address through the provider:
	// it must stay the advertised address, never a dial address.
	if got, err := p.ServerAddr("node-1"); err != nil || got != "node-1.ns:7000" {
		t.Fatalf("ServerAddr(self) = %q, %v; want the advertised address", got, err)
	}
	_, err := p.ServerAddr("node-9")
	var unknown *NoDialAddrError
	if !errors.As(err, &unknown) || unknown.ServerID != "node-9" {
		t.Fatalf("ServerAddr(unknown) error = %v, want a *NoDialAddrError for node-9", err)
	}
}

// forwarder relays every TCP connection it accepts to target and counts
// them, so a test can tell which address a node dialed.
type forwarder struct {
	listener net.Listener
	target   string
	accepted atomic.Int64

	mu    sync.Mutex
	conns []net.Conn
}

func newForwarder(t *testing.T, target string) *forwarder {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("forwarder listen: %v", err)
	}
	f := &forwarder{listener: l, target: target}
	t.Cleanup(f.close)
	go f.accept()
	return f
}

func (f *forwarder) addr() string { return f.listener.Addr().String() }

func (f *forwarder) accept() {
	for {
		in, err := f.listener.Accept()
		if err != nil {
			return
		}
		f.accepted.Add(1)
		out, err := net.DialTimeout("tcp", f.target, time.Second)
		if err != nil {
			_ = in.Close()
			continue
		}
		f.mu.Lock()
		f.conns = append(f.conns, in, out)
		f.mu.Unlock()
		go f.pipe(in, out)
		go f.pipe(out, in)
	}
}

func (f *forwarder) pipe(dst, src net.Conn) {
	_, _ = io.Copy(dst, src)
	_ = dst.Close()
	_ = src.Close()
}

// close stops accepting and cuts every relayed connection.
func (f *forwarder) close() {
	_ = f.listener.Close()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.conns {
		_ = c.Close()
	}
	f.conns = nil
}

func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

// openDialingNode opens one voter of a two-voter group that reaches its peer
// only through dial. With mux it listens on a shared MuxAcceptor, as the
// server does; without it the transport owns the listener.
func openDialingNode(t *testing.T, mux bool, id string, peers, dial map[string]string) *DB {
	t.Helper()
	cfg := Config{
		Path:          t.TempDir(),
		SelfID:        id,
		BindAddr:      peers[id],
		Bootstrap:     true,
		PeerAddrs:     peers,
		PeerDialAddrs: dial,
		HeartbeatMS:   50,
		ElectionMS:    50,
		LeaderLeaseMS: 50,
		CommitMS:      10,
		ApplyTimeout:  2 * time.Second,
	}
	if mux {
		acc, err := NewMuxAcceptor(peers[id], io.Discard)
		if err != nil {
			t.Fatalf("[%s] NewMuxAcceptor: %v", id, err)
		}
		t.Cleanup(func() { _ = acc.Close() })
		sl, err := acc.RegisterGroup(0)
		if err != nil {
			t.Fatalf("[%s] RegisterGroup: %v", id, err)
		}
		cfg.StreamLayer = sl
	}
	d, err := Open(context.Background(), cfg)
	if err != nil {
		t.Fatalf("[%s] Open: %v", id, err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// With PeerDialAddrs a voter reaches its peer only at the dial address: the
// group forms and replicates through it, the peer's configured address stays
// what every voter advertises, and when the dial address goes away the peer
// is unreachable even though its configured address still accepts.
func TestOpen_PeerDialAddrsCarryEveryRPC(t *testing.T) {
	for name, mux := range map[string]bool{"tcp": false, "mux": true} {
		t.Run(name, func(t *testing.T) {
			peers := map[string]string{"node-1": freeLoopbackAddr(t), "node-2": freeLoopbackAddr(t)}
			to1 := newForwarder(t, peers["node-1"])
			to2 := newForwarder(t, peers["node-2"])
			nodes := map[string]*DB{
				"node-1": openDialingNode(t, mux, "node-1", peers, map[string]string{"node-2": to2.addr()}),
				"node-2": openDialingNode(t, mux, "node-2", peers, map[string]string{"node-1": to1.addr()}),
			}
			toPeer := map[string]*forwarder{"node-1": to2, "node-2": to1}

			var leaderID, followerID string
			wait.Until(t, 15*time.Second, "a leader elected through the dial addresses", func() bool {
				for id, other := range map[string]string{"node-1": "node-2", "node-2": "node-1"} {
					if nodes[id].IsLeader() {
						leaderID, followerID = id, other
						return true
					}
				}
				return false
			})
			leader, follower := nodes[leaderID], nodes[followerID]

			key, value := []byte("codeq/tasks/dialed"), []byte("through-the-dial-address")
			wait.Until(t, 15*time.Second, "a write committed by both voters", func() bool {
				return leader.Set(key, value) == nil
			})
			wait.Until(t, 15*time.Second, "the write applied on the follower", func() bool {
				got, err := follower.Get(key)
				return err == nil && string(got) == string(value)
			})
			if toPeer[leaderID].accepted.Load() == 0 {
				t.Fatalf("the leader replicated without using its dial address")
			}

			// The dial address never leaks into what a voter advertises.
			if got := leader.AdvertiseAddr(); got != peers[leaderID] {
				t.Fatalf("leader advertises %q, want its configured address %q", got, peers[leaderID])
			}
			wait.Until(t, 15*time.Second, "the follower to record the leader's configured address", func() bool {
				id, addr := follower.LeaderInfo()
				return id == leaderID && addr == peers[leaderID]
			})

			// No fallback: without the dial addresses neither voter reaches
			// the other, so the leader loses its quorum and none is elected.
			to1.close()
			to2.close()
			wait.Until(t, 15*time.Second, "the group to lose its leader once the dial addresses are gone", func() bool {
				return !nodes["node-1"].IsLeader() && !nodes["node-2"].IsLeader()
			})
		})
	}
}

// The provider is consulted for outgoing RPCs only; a node with no
// PeerDialAddrs keeps the transport it always had.
func TestOpenTransport_DefaultHasNoAddressProvider(t *testing.T) {
	trans, err := openTransport(Config{SelfID: "node-1", BindAddr: "127.0.0.1:0"})
	if err != nil {
		t.Fatalf("openTransport: %v", err)
	}
	nt, ok := trans.(*hraft.NetworkTransport)
	if !ok {
		t.Fatalf("transport is %T, want *hraft.NetworkTransport", trans)
	}
	defer func() { _ = nt.Close() }()
	// Without a provider EncodePeer returns the address it is given.
	if got := string(nt.EncodePeer("node-2", "node-2.ns:7000")); got != "node-2.ns:7000" {
		t.Fatalf("EncodePeer rewrote the peer address to %q", got)
	}
}
