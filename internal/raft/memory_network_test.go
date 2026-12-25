package raft

import (
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	hraft "github.com/hashicorp/raft"
)

// memoryNetwork connects voters without sockets. A test needs no free ports,
// and a voter that is down cannot lose its address to another process.
type memoryNetwork struct {
	mu    sync.Mutex
	nodes map[string]*endpoint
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
	near, far := net.Pipe()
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
