package raft

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	hraft "github.com/hashicorp/raft"
)

// memoryNetwork connects voters without sockets. A test needs no free ports,
// and a voter that is down cannot lose its address to another process.
//
// What pause, hold and loseAnswer keep waiting goes on at the end of the test at the
// latest, before the voters stop: one that stops waits for every request it has made.
type memoryNetwork struct {
	mu    sync.Mutex
	nodes map[string]*endpoint
	// starved is the address that no log entry reaches, or "".
	starved string
	// asked counts the requests that were sent to an address, and offered the
	// snapshots among them.
	asked, offered map[string]int
	// beats counts the heartbeats from one voter to another.
	beats map[route]heartbeats
	// paused is the address of a voter whose process stands still, or "", and
	// resumed is closed when it goes on.
	paused  string
	resumed chan struct{}
	// asking is a voter, and held are voters that it asks: their answers stay
	// on their way to it until arrived is closed. waiting counts them.
	asking  string
	held    []string
	arrived chan struct{}
	waiting int
	// losing, when set, is an answer that will not arrive.
	losing *lostAnswer
}

// route is the way from one voter to another.
type route struct{ from, to string }

// heartbeats counts those that a voter is sending or has sent, and those that were
// answered, whether the answer has arrived or is still on its way.
type heartbeats struct{ sent, answered int }

// lostAnswer is the answer to the first request with entries that a voter gets.
type lostAnswer struct {
	voter string
	conn  *memoryConn   // the one the request went over
	given chan struct{} // closed when the voter has answered
	lost  chan struct{} // closed when whoever asked finds the connection broken
}

// endpoint is a voter's place in the network while the voter runs. Closing it
// breaks every connection of the voter, as the end of its process would.
type endpoint struct {
	network  *memoryNetwork
	address  string
	accepted chan net.Conn
	closed   chan struct{}
	conns    []net.Conn // guarded by network.mu
}

func (n *memoryNetwork) join(address string) *endpoint {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.nodes == nil {
		n.nodes = map[string]*endpoint{}
	}
	e := &endpoint{network: n, address: address, accepted: make(chan net.Conn), closed: make(chan struct{})}
	n.nodes[address] = e
	return e
}

func (e *endpoint) Dial(to hraft.ServerAddress, timeout time.Duration) (net.Conn, error) {
	// A voter that stands still gets a connection too, and waits with the request: the
	// network has to see one to know whether it is a heartbeat.
	if err := e.network.reach(string(to)); err != nil {
		return nil, err
	}
	pipe, far := net.Pipe()
	near := &memoryConn{Conn: pipe, network: e.network, route: route{e.address, string(to)}}
	e.network.mu.Lock()
	peer := e.network.nodes[string(to)]
	if peer != nil {
		e.conns = append(e.conns, near)
		peer.conns = append(peer.conns, far)
	}
	e.network.mu.Unlock()
	if peer == nil {
		return nil, fmt.Errorf("dial %s: nobody answers", to)
	}
	select {
	case peer.accepted <- far:
		return near, nil
	case <-peer.closed:
		return nil, fmt.Errorf("dial %s: nobody answers", to)
	case <-time.After(timeout):
		return nil, fmt.Errorf("dial %s: timed out", to)
	}
}

// pause stops the voter at an address, as far as the others can tell: it does not
// answer them. What it is about to send waits. The function that is returned lets
// it go on where it was.
func (n *memoryNetwork) pause(t *testing.T, address string) (resume func()) {
	t.Helper()
	n.mu.Lock()
	defer n.mu.Unlock()
	n.paused, n.resumed = address, make(chan struct{})
	resume = sync.OnceFunc(func() {
		n.mu.Lock()
		defer n.mu.Unlock()
		n.paused = ""
		close(n.resumed)
	})
	t.Cleanup(resume)
	return resume
}

// send returns when a request may go from one address to another.
func (n *memoryNetwork) send(from, to string) error {
	n.mu.Lock()
	paused, resumed := n.paused, n.resumed
	n.mu.Unlock()
	if paused == from {
		<-resumed
	}
	return n.reach(to)
}

// reach counts a request to an address. It fails when the voter there stands still.
func (n *memoryNetwork) reach(to string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.asked == nil {
		n.asked = map[string]int{}
	}
	n.asked[to]++
	if n.paused == to {
		return fmt.Errorf("%s does not answer", to)
	}
	return nil
}

// hold keeps what some voters answer another on its way: the voter that asked
// reads nothing of it. The function that is returned lets it all arrive.
func (n *memoryNetwork) hold(t *testing.T, asking string, answering ...string) (release func()) {
	t.Helper()
	n.mu.Lock()
	defer n.mu.Unlock()
	n.asking, n.held, n.arrived, n.waiting = asking, answering, make(chan struct{}), 0
	release = sync.OnceFunc(func() {
		n.mu.Lock()
		defer n.mu.Unlock()
		n.asking, n.held = "", nil
		close(n.arrived)
	})
	t.Cleanup(release)
	return release
}

// answersOnTheirWay returns how many answers hold keeps back now.
func (n *memoryNetwork) answersOnTheirWay() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.waiting
}

// arrive returns when an answer may reach the voter that asked for it.
func (n *memoryNetwork) arrive(asking, answering string) {
	n.mu.Lock()
	arrived := n.arrived
	if n.asking != asking || !slices.Contains(n.held, answering) {
		n.mu.Unlock()
		return
	}
	n.waiting++
	n.mu.Unlock()
	<-arrived
}

// loseAnswer lets the next request with entries reach a voter, and breaks the
// connection before its answer arrives. The channel is closed when the voter has
// answered. Whoever asked waits for the answer until the function is called.
func (n *memoryNetwork) loseAnswer(t *testing.T, voter string) (given <-chan struct{}, lose func()) {
	t.Helper()
	answer := &lostAnswer{voter: voter, given: make(chan struct{}), lost: make(chan struct{})}
	lose = sync.OnceFunc(func() { close(answer.lost) })
	t.Cleanup(lose)
	n.mu.Lock()
	defer n.mu.Unlock()
	n.losing = answer
	return answer.given, lose
}

// asks remembers that a voter got a request with entries over a connection.
func (n *memoryNetwork) asks(conn *memoryConn) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.losing != nil && n.losing.voter == conn.to && n.losing.conn == nil {
		n.losing.conn = conn
	}
}

// loses returns the answer that will not arrive if that is what comes over a
// connection next, and nil otherwise.
func (n *memoryNetwork) loses(conn *memoryConn) *lostAnswer {
	n.mu.Lock()
	defer n.mu.Unlock()
	losing := n.losing
	if losing == nil || losing.conn != conn {
		return nil
	}
	n.losing = nil
	return losing
}

// requests returns how many requests were sent to an address, whether it has
// answered them or not.
func (n *memoryNetwork) requests(address string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.asked[address]
}

// beat remembers that a voter sends a heartbeat over a connection.
func (n *memoryNetwork) beat(conn *memoryConn) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.beats == nil {
		n.beats = map[route]heartbeats{}
	}
	count := n.beats[conn.route]
	count.sent++
	n.beats[conn.route], conn.beating = count, true
}

// answer remembers that the last request over a connection was answered, if it is a
// heartbeat.
func (n *memoryNetwork) answer(conn *memoryConn) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if conn.beating {
		count := n.beats[conn.route]
		count.answered++
		n.beats[conn.route], conn.beating = count, false
	}
}

// heartbeatsTo counts the heartbeats of this voter to another one.
func (v *raftVoter) heartbeatsTo(other *raftVoter) heartbeats {
	v.network.mu.Lock()
	defer v.network.mu.Unlock()
	return v.network.beats[route{v.cfg.BindAddr, other.cfg.BindAddr}]
}

func (n *memoryNetwork) snapshots(address string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.offered[address]
}

func (n *memoryNetwork) offer(address string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.offered == nil {
		n.offered = map[string]int{}
	}
	n.offered[address]++
}

// starve loses every log entry on its way to an address from now on, and lets
// the heartbeats through.
func (n *memoryNetwork) starve(address string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.starved = address
}

func (n *memoryNetwork) starves(address string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.starved == address
}

// memoryConn is the end of a connection that opened it, which is the one that
// sends requests.
type memoryConn struct {
	net.Conn
	network *memoryNetwork
	route
	beating bool // the last request is a heartbeat without an answer; guarded by network.mu
	// greeted counts the bytes of the greeting that the other end has answered
	// with. The greeting is no request and its answer no answer to one.
	greeted int
}

func (c *memoryConn) Write(request []byte) (int, error) {
	if len(request) == greetingSize && [4]byte(request[:4]) == greetingMark {
		return c.Conn.Write(request)
	}
	// Raft sends the names of the fields along with a request. A heartbeat has no
	// entries and does not say where the log goes on.
	entries := bytes.Contains(request, []byte("AppendedAt"))
	if !entries && bytes.Contains(request, []byte("PrevLogEntry\x00")) {
		c.network.beat(c)
	}
	if err := c.network.send(c.from, c.to); err != nil {
		return 0, err
	}
	if entries && c.network.starves(c.to) {
		return len(request), nil
	}
	if bytes.Contains(request, []byte("SnapshotVersion")) {
		c.network.offer(c.to)
	}
	n, err := c.Conn.Write(request)
	if entries && err == nil {
		c.network.asks(c)
	}
	return n, err
}

// Read takes an answer off the connection, which lets the other side go on,
// and hands it over once it may arrive.
func (c *memoryConn) Read(answer []byte) (int, error) {
	if c.greeted < greetingSize {
		n, err := c.Conn.Read(answer[:min(len(answer), greetingSize-c.greeted)])
		c.greeted += n
		return n, err
	}
	n, err := c.Conn.Read(answer)
	if n > 0 {
		c.network.answer(c)
		c.network.arrive(c.from, c.to)
	}
	if losing := c.network.loses(c); losing != nil {
		close(losing.given)
		<-losing.lost
		return 0, io.ErrUnexpectedEOF
	}
	return n, err
}

func (e *endpoint) Accept() (net.Conn, error) {
	select {
	case conn := <-e.accepted:
		return conn, nil
	case <-e.closed:
		return nil, errors.New("endpoint closed")
	}
}

func (e *endpoint) Close() error {
	e.network.mu.Lock()
	defer e.network.mu.Unlock()
	if e.network.nodes[e.address] != e {
		return nil
	}
	delete(e.network.nodes, e.address)
	close(e.closed)
	for _, conn := range e.conns {
		_ = conn.Close()
	}
	return nil
}

func (e *endpoint) Addr() net.Addr { return memoryAddress(e.address) }

type memoryAddress string

func (memoryAddress) Network() string  { return "memory" }
func (a memoryAddress) String() string { return string(a) }
