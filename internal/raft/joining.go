package raft

import (
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	hraft "github.com/hashicorp/raft"
)

// joining keeps a node that has to be added to a group (Config.Joining) out of
// the decisions of that group until it holds the state.
//
// The node may have been a voter that lost its data directory. It has forgotten
// in which term it was, whom it voted for and which entries it has confirmed, and
// not everybody knows that. A member that was away for a while still counts its
// vote, and so does the beginning of the log that it gets. Its vote could elect a
// leader without an entry that counts as written because this node had it. Its
// answers could keep a leader of an earlier term in office, one that stood still
// for a while, next to the real one. And it could take itself for the only voter
// there is.
//
// So it is down, as far as the others can tell, until it is admitted. Then it
// gets the log, from the leaders of that day on. It votes and stands for election
// once it has arrived.
type joining struct {
	// since is the first term whose leader the node follows. It is zero until
	// the node is admitted.
	since   atomic.Uint64
	arrived atomic.Bool
}

// never is an election timeout that does not run out.
const never = 100 * 365 * 24 * time.Hour

var (
	errNoElections   = errors.New("this node is being added to the group and takes no part in elections before it holds the state")
	errEarlierLeader = errors.New("this node is being added to the group and follows no leader from before that")
)

// Admit lets a node that was opened with Config.Joining receive the log of the
// group, from the leader of the given term and from later ones.
func (d *DB) Admit(term uint64) {
	since := &d.joining.since
	for before := since.Load(); before < term && !since.CompareAndSwap(before, term); before = since.Load() {
	}
}

// Arrive makes a node that was opened with Config.Joining a member like any
// other. The caller knows that it holds the state of the group.
func (d *DB) Arrive() error {
	d.joining.arrived.Store(true)
	settings := d.raft.ReloadableConfig()
	settings.HeartbeatTimeout, settings.ElectionTimeout = d.cfg.heartbeat(), d.cfg.election()
	if err := d.raft.ReloadConfig(settings); err != nil {
		return fmt.Errorf("raft: take part in elections: %w", err)
	}
	return nil
}

// admitted reports whether other nodes can reach this one.
func (j *joining) admitted() bool { return j.since.Load() != 0 || j.arrived.Load() }

// refuses returns why the node takes no part in a request, or nil.
func (j *joining) refuses(request any) error {
	if j.arrived.Load() {
		return nil
	}
	var term uint64
	switch r := request.(type) {
	case *hraft.AppendEntriesRequest:
		term = r.Term
	case *hraft.InstallSnapshotRequest:
		term = r.Term
	default:
		return errNoElections
	}
	if since := j.since.Load(); since == 0 || term < since {
		return errEarlierLeader
	}
	return nil
}

// waitingLayer hangs up on every other node until this one is admitted. A
// request can be refused as well, but a leader whose log has moved on would go
// on sending a snapshot of the whole state for that.
type waitingLayer struct {
	hraft.StreamLayer
	admitted func() bool
}

// Accept returns the next connection that comes after the admission.
func (l waitingLayer) Accept() (net.Conn, error) {
	for {
		conn, err := l.StreamLayer.Accept()
		if err != nil || l.admitted() {
			return conn, err
		}
		_ = conn.Close()
	}
}

// tcpLayer is the TCP listener of one shard group. It does what the one of
// hashicorp/raft does, which cannot be wrapped.
type tcpLayer struct {
	net.Listener
}

// listenTCP listens on addr, which has to be the address the others reach this
// node at, because it is the one the group announces.
func listenTCP(addr string) (hraft.StreamLayer, error) {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	if err := ValidateAdvertiseAddr(listener.Addr().String()); err != nil {
		_ = listener.Close()
		return nil, err
	}
	return tcpLayer{listener}, nil
}

// Dial connects to the group on another node.
func (tcpLayer) Dial(address hraft.ServerAddress, timeout time.Duration) (net.Conn, error) {
	return net.DialTimeout("tcp", string(address), timeout)
}

// sieve hands Raft only the requests of other nodes that refuses lets through.
// Whoever sent one of the others gets the reason.
type sieve struct {
	networkTransport
	refuses  func(request any) error
	requests chan hraft.RPC
	closing  sync.Once
	closed   chan struct{}
}

func newSieve(t networkTransport, refuses func(request any) error) *sieve {
	s := &sieve{networkTransport: t, refuses: refuses, requests: make(chan hraft.RPC), closed: make(chan struct{})}
	// goroutine: ends with Close.
	go s.run()
	return s
}

func (s *sieve) run() {
	for {
		select {
		case <-s.closed:
			return
		case request := <-s.networkTransport.Consumer():
			if err := s.refuses(request.Command); err != nil {
				refuse(request, err)
				continue
			}
			select {
			case s.requests <- request:
			case <-s.closed:
				return
			}
		}
	}
}

// Consumer returns the requests that Raft gets.
func (s *sieve) Consumer() <-chan hraft.RPC { return s.requests }

// SetHeartbeatHandler hands Raft the heartbeats that it gets. They do not come
// through Consumer.
func (s *sieve) SetHeartbeatHandler(handle func(hraft.RPC)) {
	s.networkTransport.SetHeartbeatHandler(func(heartbeat hraft.RPC) {
		if err := s.refuses(heartbeat.Command); err != nil {
			refuse(heartbeat, err)
			return
		}
		handle(heartbeat)
	})
}

// Close ends the transport. A request that is on its way to Raft gets no answer.
func (s *sieve) Close() error {
	s.closing.Do(func() { close(s.closed) })
	return s.networkTransport.Close()
}

// refuse answers a request that Raft does not get.
func refuse(request hraft.RPC, reason error) {
	if request.Reader == nil {
		request.Respond(nil, reason)
		return
	}
	// A snapshot follows its request on the same connection. What is not read
	// of it would be taken for the next requests.
	// goroutine: ends with the snapshot, or with the connection.
	go func() {
		_, _ = io.Copy(io.Discard, request.Reader)
		request.Respond(nil, reason)
	}()
}
