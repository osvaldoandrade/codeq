package raft

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"time"

	hraft "github.com/hashicorp/raft"
)

// memoryNetwork connects voters without sockets. A test needs no free ports,
// and a voter that is down cannot lose its address to another process.
type memoryNetwork struct {
	mu    sync.Mutex
	nodes map[string]*endpoint
	// starved is the address that no log entry reaches, or "".
	starved string
	// asked counts the requests that were sent to an address, and offered the
	// snapshots among them.
	asked, offered map[string]int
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
	if err := e.network.send(e.address, string(to)); err != nil {
		return nil, err
	}
	pipe, far := net.Pipe()
	near := &memoryConn{Conn: pipe, network: e.network, from: e.address, to: string(to)}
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
func (n *memoryNetwork) pause(address string) (resume func()) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.paused, n.resumed = address, make(chan struct{})
	return func() {
		n.mu.Lock()
		defer n.mu.Unlock()
		n.paused = ""
		close(n.resumed)
	}
}

// send returns when a request may go from one address to another.
func (n *memoryNetwork) send(from, to string) error {
	n.mu.Lock()
	if n.asked == nil {
		n.asked = map[string]int{}
	}
	n.asked[to]++
	paused, resumed := n.paused, n.resumed
	n.mu.Unlock()
	switch paused {
	case from:
		<-resumed
	case to:
		return fmt.Errorf("%s does not answer", to)
	}
	return nil
}

// hold keeps what some voters answer another on its way: the voter that asked
// reads nothing of it. The function that is returned lets it all arrive.
func (n *memoryNetwork) hold(asking string, answering ...string) (release func()) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.asking, n.held, n.arrived, n.waiting = asking, answering, make(chan struct{}), 0
	return func() {
		n.mu.Lock()
		defer n.mu.Unlock()
		n.asking, n.held = "", nil
		close(n.arrived)
	}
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

// requests returns how many requests were sent to an address, whether it has
// answered them or not.
func (n *memoryNetwork) requests(address string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.asked[address]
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
	network  *memoryNetwork
	from, to string
}

func (c *memoryConn) Write(request []byte) (int, error) {
	if err := c.network.send(c.from, c.to); err != nil {
		return 0, err
	}
	// Raft sends the names of the fields along with a request.
	if bytes.Contains(request, []byte("AppendedAt")) && c.network.starves(c.to) {
		return len(request), nil
	}
	if bytes.Contains(request, []byte("SnapshotVersion")) {
		c.network.offer(c.to)
	}
	return c.Conn.Write(request)
}

// Read takes an answer off the connection, which lets the other side go on,
// and hands it over once it may arrive.
func (c *memoryConn) Read(answer []byte) (int, error) {
	n, err := c.Conn.Read(answer)
	if n > 0 {
		c.network.arrive(c.from, c.to)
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
