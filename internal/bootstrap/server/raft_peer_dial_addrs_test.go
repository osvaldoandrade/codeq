package server

import (
	"io"
	"testing"

	raftpkg "github.com/osvaldoandrade/codeq/internal/raft"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

const (
	dialTestPeer     = "node-2"
	dialTestPeerAddr = "127.0.0.1:7100"
	dialTestDialAddr = "127.0.0.1:9100"
)

func dialTestConfig() *config.Config {
	return &config.Config{Raft: config.RaftConfig{
		SelfID:        "node-1",
		BindAddr:      "127.0.0.1:7000",
		Peers:         map[string]string{"node-1": "127.0.0.1:7000", dialTestPeer: dialTestPeerAddr},
		PeerDialAddrs: map[string]string{dialTestPeer: dialTestDialAddr},
	}}
}

// Without mux a shard listens on its peer's base port plus the shard index,
// so the address dialed for that shard moves by the same offset.
func TestApplyShardTransport_OffsetMovesPeerDialAddrsWithTheShard(t *testing.T) {
	var rc raftpkg.Config
	if err := applyShardTransport(dialTestConfig(), nil, 2, &rc); err != nil {
		t.Fatalf("applyShardTransport: %v", err)
	}
	if got := rc.PeerAddrs[dialTestPeer]; got != "127.0.0.1:7102" {
		t.Fatalf("shard 2 peer address = %q, want 127.0.0.1:7102", got)
	}
	if got := rc.PeerDialAddrs[dialTestPeer]; got != "127.0.0.1:9102" {
		t.Fatalf("shard 2 dial address = %q, want 127.0.0.1:9102", got)
	}
}

func TestApplyShardTransport_OffsetWithoutPeerDialAddrs(t *testing.T) {
	cfg := dialTestConfig()
	cfg.Raft.PeerDialAddrs = nil
	var rc raftpkg.Config
	if err := applyShardTransport(cfg, nil, 1, &rc); err != nil {
		t.Fatalf("applyShardTransport: %v", err)
	}
	if rc.PeerDialAddrs != nil {
		t.Fatalf("dial addresses = %v, want none", rc.PeerDialAddrs)
	}
}

func TestApplyShardTransport_OffsetRejectsMalformedPeerDialAddr(t *testing.T) {
	cfg := dialTestConfig()
	cfg.Raft.PeerDialAddrs[dialTestPeer] = "no-port"
	var rc raftpkg.Config
	if err := applyShardTransport(cfg, nil, 1, &rc); err == nil {
		t.Fatal("a dial address without a port was accepted")
	}
}

// With mux every shard of a peer shares one listener, so every shard dials
// the same address.
func TestApplyShardTransport_MuxKeepsPeerDialAddrs(t *testing.T) {
	mux, err := raftpkg.NewMuxAcceptor("127.0.0.1:0", io.Discard)
	if err != nil {
		t.Fatalf("NewMuxAcceptor: %v", err)
	}
	defer func() { _ = mux.Close() }()
	for _, shard := range []int{0, 3} {
		var rc raftpkg.Config
		if err := applyShardTransport(dialTestConfig(), mux, shard, &rc); err != nil {
			t.Fatalf("applyShardTransport(shard %d): %v", shard, err)
		}
		if got := rc.PeerDialAddrs[dialTestPeer]; got != dialTestDialAddr {
			t.Fatalf("shard %d dial address = %q, want %q", shard, got, dialTestDialAddr)
		}
	}
}
