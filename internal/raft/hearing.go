package raft

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"sync"
	"sync/atomic"
	"time"

	hraft "github.com/hashicorp/raft"
)

// hearing decides which requests of the other nodes this one hears.
//
// A node that has to be added to a group may have been a voter that lost its data
// directory. It has forgotten in which term it was, whom it voted for and which
// entries it has confirmed, and not everybody knows that. A member that was away
// for a while still counts its vote, and so does the beginning of the log that it
// gets. Its vote could elect a leader without an entry that counts as written
// because this node had it. Its answers could keep a leader of an earlier term in
// office, one that stood still for a while, next to the real one. And it could
// take itself for the only voter there is.
//
// So it waits (Config.Waiting). It is down, as far as the others can tell, until
// it is admitted. Then it gets the log, from the leaders of that day on. It votes
// and stands for election once it has arrived.
//
// A group that has gone on without members that were lost for good (Recover) has
// to be deaf to them. They can come back with the data they had, and nobody has to
// do anything for that: the power returns, and they start. They are a quorum of
// the group they know, so one of them leads, and it sends its log to whoever is
// left as well. hashicorp/raft follows the leader of a later term whoever it is,
// and drops what that one does not have: everything since the recovery. So the
// terms go on far above those from before (Config.Since), and a request of an
// earlier one is refused. The refusal does not say the term. Whoever learned it
// would go on from there.
//
// A cluster that was restored from a backup has to be deaf to the one that the
// backup was taken of, for the same reasons (restored.go).
type hearing struct {
	// since is the first term whose requests the node hears. It is zero while the
	// node waits and is not admitted.
	since   atomic.Uint64
	arrived atomic.Bool
	// lead is what the requests that the node hears say about the log.
	lead lead
	// join, when set, gets every request with entries before Raft does, and may
	// change it.
	join func(*hraft.AppendEntriesRequest)
}

// never is an election timeout that does not run out.
const never = 100 * 365 * 24 * time.Hour

var (
	errNoElections = errors.New("this node takes no part in elections of the group yet")
	errEarlierTerm = errors.New("the request is from before this node was added to the group, from before the group went on without members that were lost for good, " +
		"or from a cluster that a backup was taken of")
)

// Admit lets a node that waits receive the log of the group, from the leader of
// the given term and from later ones.
func (d *DB) Admit(term uint64) { d.hearing.from(term) }

// from raises the first term that the node hears.
func (h *hearing) from(term uint64) {
	for before := h.since.Load(); before < term && !h.since.CompareAndSwap(before, term); before = h.since.Load() {
	}
}

// arrive ends the wait. A node that was never admitted hears the terms from since
// on.
func (h *hearing) arrive(since uint64) {
	h.from(since)
	h.arrived.Store(true)
}

// Arrive makes a node that waits a member like any other. The caller knows that it
// holds the state of the group, or that the others it had to wait for hold the same
// one.
func (d *DB) Arrive() error {
	d.hearing.arrive(d.cfg.Since)
	settings := d.raft.ReloadableConfig()
	settings.HeartbeatTimeout, settings.ElectionTimeout = d.cfg.heartbeat(), d.cfg.election()
	if err := d.raft.ReloadConfig(settings); err != nil {
		return fmt.Errorf("raft: take part in elections: %w", err)
	}
	return nil
}

// admitted reports whether other nodes can reach this one.
func (h *hearing) admitted() bool { return h.since.Load() != 0 || h.arrived.Load() }

// hears returns why the node does not hear a request, or nil. It remembers what the
// others say about the log.
func (h *hearing) hears(request any) error {
	if err := h.refuses(request); err != nil {
		return err
	}
	h.lead.hear(request)
	if entries, ok := request.(*hraft.AppendEntriesRequest); ok && h.join != nil {
		h.join(entries)
	}
	return nil
}

// refuses returns why the node does not hear a request, or nil.
func (h *hearing) refuses(request any) error {
	arrived, since := h.arrived.Load(), h.since.Load()
	term, election := termOf(request)
	switch {
	case election && !arrived:
		return errNoElections
	case since == 0 && !arrived, term < since:
		return errEarlierTerm
	}
	return nil
}

// termOf returns the term in which a request was sent, and whether the request is
// about an election.
func termOf(request any) (term uint64, election bool) {
	switch r := request.(type) {
	case *hraft.AppendEntriesRequest:
		return r.Term, false
	case *hraft.InstallSnapshotRequest:
		return r.Term, false
	case *hraft.RequestVoteRequest:
		return r.Term, true
	case *hraft.RequestPreVoteRequest:
		return r.Term, true
	}
	// A leader that hands over does not say its term. It asks for an election, and
	// that one is held in the group as this node knows it.
	return math.MaxUint64, true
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
		if greeted, ok := conn.(*greetedConn); ok {
			go greeted.hangUp()
			continue
		}
		_ = conn.Close()
	}
}

// listen returns the listener that the group shares with others. A group that has a
// port of its own gets one there.
func listen(cfg Config) (layer hraft.StreamLayer, err error) {
	switch {
	case cfg.StreamLayer != nil:
		return cfg.StreamLayer, nil
	case cfg.Security != nil:
		layer, err = listenSecure(cfg.BindAddr, cfg.Security)
	default:
		layer, err = listenTCP(cfg.BindAddr)
	}
	if err != nil {
		return nil, fmt.Errorf("tcp transport: %w", err)
	}
	return layer, nil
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

// sieve hands Raft only the requests of other nodes that hears lets through.
// Whoever sent one of the others gets the reason.
type sieve struct {
	networkTransport
	hears    func(request any) error
	requests chan hraft.RPC
	// settled is the highest term of a heartbeat that the main loop of Raft has
	// answered, or the term the node started in. The term of Raft is at least
	// that, and never goes back.
	settled atomic.Uint64
	closing sync.Once
	closed  chan struct{}
}

// newSieve returns the sieve of a node that starts in the given term, or in a later
// one.
func newSieve(t networkTransport, hears func(request any) error, term uint64) *sieve {
	s := &sieve{networkTransport: t, hears: hears, requests: make(chan hraft.RPC), closed: make(chan struct{})}
	s.settled.Store(term)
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
			if err := s.hears(request.Command); err != nil {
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
// through Consumer, except the first of a term.
//
// hashicorp/raft handles a heartbeat in the goroutine of its connection, beside
// the main loop, and one of a later term raises the term there. The loop of a
// leader does not hear of that: it waits for work, and gives the next entry it is
// handed the term that the node knows by then, which is the term of another
// leader. The entries of that leader then pass for copies of it, because an index
// and a term name one entry, and the node keeps and applies an entry that nobody
// else has. A process that stood still while the others elected a leader finds
// such a heartbeat and writes of its clients waiting when it runs again.
//
// So a heartbeat that may raise the term goes to the main loop, like every other
// request that can. A leader ends its loop there, before it looks at another
// entry. All later heartbeats of the term change nothing that the loop relies on,
// and take the short way as before.
func (s *sieve) SetHeartbeatHandler(handle func(hraft.RPC)) {
	s.networkTransport.SetHeartbeatHandler(func(heartbeat hraft.RPC) {
		if err := s.hears(heartbeat.Command); err != nil {
			refuse(heartbeat, err)
			return
		}
		if term, _ := termOf(heartbeat.Command); term > s.settled.Load() {
			s.settle(heartbeat, term)
			return
		}
		handle(heartbeat)
	})
}

// settle hands a heartbeat of a term to the main loop of Raft and passes its answer
// on. After an answer the term of Raft is that of the heartbeat, or a later one.
func (s *sieve) settle(heartbeat hraft.RPC, term uint64) {
	answers := make(chan hraft.RPCResponse, 1)
	select {
	case s.requests <- hraft.RPC{Command: heartbeat.Command, RespChan: answers}:
	case <-s.closed:
		return
	}
	select {
	case answer := <-answers:
		for answer.Error == nil {
			if settled := s.settled.Load(); term <= settled || s.settled.CompareAndSwap(settled, term) {
				break
			}
		}
		heartbeat.RespChan <- answer
	case <-s.closed:
	}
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
