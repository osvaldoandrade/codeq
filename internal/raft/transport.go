package raft

import (
	"fmt"
	"net"
	"time"

	hraft "github.com/hashicorp/raft"
)

const (
	// transportMaxPool is how many idle connections the transport keeps per peer.
	transportMaxPool = 3
	// transportTimeout bounds the I/O of one Raft RPC.
	transportTimeout = 10 * time.Second
)

// networkTransport is what hashicorp/raft uses of a transport between
// processes. It looks for the last two by type assertion: a wrapper that lacks
// them turns pre-votes off and leaves connections open, without an error.
type networkTransport interface {
	hraft.Transport
	hraft.WithClose
	hraft.WithPreVote
}

// guarded puts around t what this package adds to a transport.
func guarded(t networkTransport) networkTransport {
	return &heartbeatTransport{networkTransport: pipelineTransport{t}}
}

// openTransport builds the Raft network transport on the listener of cfg.
func openTransport(cfg Config) (networkTransport, error) {
	layer, err := listen(cfg)
	if err != nil {
		return nil, err
	}
	return transportOn(greeting(layer, cfg), cfg), nil
}

// transportOn builds the Raft network transport on a listener.
func transportOn(layer hraft.StreamLayer, cfg Config) networkTransport {
	conf := hraft.NetworkTransportConfig{
		Stream:  layer,
		MaxPool: transportMaxPool,
		Timeout: transportTimeout,
		Logger:  raftLogger(cfg.logger()),
	}
	if len(cfg.PeerDialAddrs) > 0 {
		conf.ServerAddressProvider = newPeerDialer(cfg.SelfID, layer.Addr(), cfg.PeerDialAddrs)
	}
	return guarded(newElectionTransport(conf))
}

// openHearing is openTransport for a node that hears what h lets through. term is
// the one that its store holds: Raft starts in it, or in a later one.
func openHearing(cfg Config, h *hearing, term uint64) (networkTransport, error) {
	base, err := listen(cfg)
	if err != nil {
		return nil, err
	}
	var layer hraft.StreamLayer = greeting(base, cfg)
	if cfg.Waiting {
		layer = waitingLayer{StreamLayer: layer, admitted: h.admitted}
	}
	return newSieve(transportOn(layer, cfg), h.hears, term), nil
}

// peerDialer is the hashicorp/raft ServerAddressProvider behind
// Config.PeerDialAddrs: for every outgoing RPC it replaces the peer's address
// from the replicated configuration with the address configured here.
type peerDialer struct {
	self  hraft.ServerID
	local hraft.ServerAddress
	peers map[hraft.ServerID]hraft.ServerAddress
}

// newPeerDialer returns the provider of a node that announces the address local.
// The transport asks for that one too, when it writes the header of an RPC.
func newPeerDialer(selfID string, local net.Addr, dialAddrs map[string]string) *peerDialer {
	p := &peerDialer{
		self:  hraft.ServerID(selfID),
		local: hraft.ServerAddress(local.String()),
		peers: make(map[hraft.ServerID]hraft.ServerAddress, len(dialAddrs)),
	}
	for id, addr := range dialAddrs {
		p.peers[hraft.ServerID(id)] = hraft.ServerAddress(addr)
	}
	return p
}

// NoDialAddrError reports a server Config.PeerDialAddrs does not name. The
// transport then dials the server's address in the replicated configuration
// and logs a warning.
type NoDialAddrError struct {
	ServerID string
}

func (e *NoDialAddrError) Error() string {
	return fmt.Sprintf("raft: no dial address configured for server %q", e.ServerID)
}

// ServerAddr returns the address to dial for id, or this node's advertised
// address for its own id.
func (p *peerDialer) ServerAddr(id hraft.ServerID) (hraft.ServerAddress, error) {
	if id == p.self {
		return p.local, nil
	}
	if addr, ok := p.peers[id]; ok {
		return addr, nil
	}
	return "", &NoDialAddrError{ServerID: string(id)}
}
