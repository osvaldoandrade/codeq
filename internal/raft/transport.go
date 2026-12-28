package raft

import (
	"fmt"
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

// openTransport builds the Raft network transport: on the caller's
// StreamLayer in mux mode (every shard shares one listener), otherwise on
// its own TCP listener at cfg.BindAddr.
func openTransport(cfg Config) (networkTransport, error) {
	if cfg.StreamLayer == nil && cfg.Security != nil {
		layer, err := listenSecure(cfg.BindAddr, cfg.Security)
		if err != nil {
			return nil, fmt.Errorf("tcp transport: %w", err)
		}
		cfg.StreamLayer = layer
	}
	if len(cfg.PeerDialAddrs) > 0 {
		return openTransportDialing(cfg)
	}
	if cfg.StreamLayer != nil {
		return guarded(hraft.NewNetworkTransportWithLogger(cfg.StreamLayer, transportMaxPool, transportTimeout, raftLogger(cfg.logger()))), nil
	}
	t, err := hraft.NewTCPTransportWithLogger(cfg.BindAddr, nil, transportMaxPool, transportTimeout, raftLogger(cfg.logger()))
	if err != nil {
		return nil, fmt.Errorf("tcp transport: %w", err)
	}
	return guarded(t), nil
}

// openHearing is openTransport for a node that does not hear everybody.
func openHearing(cfg Config, h *hearing) (networkTransport, error) {
	if cfg.Waiting {
		if cfg.StreamLayer == nil {
			var err error
			if cfg.StreamLayer, err = listenTCP(cfg.BindAddr); err != nil {
				return nil, fmt.Errorf("tcp transport: %w", err)
			}
		}
		cfg.StreamLayer = waitingLayer{StreamLayer: cfg.StreamLayer, admitted: h.admitted}
	}
	t, err := openTransport(cfg)
	if err != nil || !cfg.Waiting && cfg.Since == 0 {
		return t, err
	}
	return newSieve(t, h.refuses), nil
}

// openTransportDialing is openTransport for a node that reaches its peers at
// cfg.PeerDialAddrs.
func openTransportDialing(cfg Config) (networkTransport, error) {
	dialer := newPeerDialer(cfg.SelfID, cfg.PeerDialAddrs)
	tc := &hraft.NetworkTransportConfig{
		ServerAddressProvider: dialer,
		Stream:                cfg.StreamLayer,
		MaxPool:               transportMaxPool,
		Timeout:               transportTimeout,
		Logger:                raftLogger(cfg.logger()),
	}
	var t *hraft.NetworkTransport
	if cfg.StreamLayer != nil {
		t = hraft.NewNetworkTransportWithConfig(tc)
	} else {
		var err error
		if t, err = hraft.NewTCPTransportWithConfig(cfg.BindAddr, nil, tc); err != nil {
			return nil, fmt.Errorf("tcp transport: %w", err)
		}
	}
	// The transport asks the provider for this node's own address too, when
	// it writes an RPC header. That answer must stay the advertised address,
	// which a TCP transport knows only once it listens. Raft is not running
	// yet, so nothing has asked.
	dialer.local = t.LocalAddr()
	return guarded(t), nil
}

// peerDialer is the hashicorp/raft ServerAddressProvider behind
// Config.PeerDialAddrs: for every outgoing RPC it replaces the peer's address
// from the replicated configuration with the address configured here.
type peerDialer struct {
	self  hraft.ServerID
	local hraft.ServerAddress
	peers map[hraft.ServerID]hraft.ServerAddress
}

func newPeerDialer(selfID string, dialAddrs map[string]string) *peerDialer {
	p := &peerDialer{self: hraft.ServerID(selfID), peers: make(map[hraft.ServerID]hraft.ServerAddress, len(dialAddrs))}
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
