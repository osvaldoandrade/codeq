package raft

import (
	"sync"

	hraft "github.com/hashicorp/raft"
)

// heartbeatTransport is a transport that handles no heartbeat after Close.
//
// hashicorp/raft handles a heartbeat in the goroutine of the connection it came
// on, so that the leader gets an answer while the main loop of Raft is busy.
// Neither the shutdown of Raft nor that of its own transport waits for this
// goroutine. A heartbeat of a newer term writes the term to the store, and
// whoever closes a node closes the store next, in which a write then ends the
// process ("panic: pebble: closed").
//
// The transport inside may be another wrapper, and another one may go around
// this one.
type heartbeatTransport struct {
	networkTransport

	// handling is held for reading while a heartbeat is handled. It guards
	// closed.
	handling sync.RWMutex
	closed   bool
}

var _ networkTransport = (*heartbeatTransport)(nil)

// SetHeartbeatHandler hands Raft the heartbeats that come before Close.
func (t *heartbeatTransport) SetHeartbeatHandler(handle func(hraft.RPC)) {
	t.networkTransport.SetHeartbeatHandler(func(heartbeat hraft.RPC) {
		t.handling.RLock()
		defer t.handling.RUnlock()
		// Nobody answers a heartbeat that comes too late. Its connection waits
		// for the answer or for the end of the transport, and that has come.
		if !t.closed {
			handle(heartbeat)
		}
	})
}

// Close ends the transport, and returns once no heartbeat is being handled.
func (t *heartbeatTransport) Close() error {
	err := t.networkTransport.Close()
	t.handling.Lock()
	defer t.handling.Unlock()
	t.closed = true
	return err
}
