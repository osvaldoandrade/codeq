package config

import (
	"strings"
	"testing"
)

const (
	dialTestThird     = "codeq-2"
	dialTestThirdAddr = "codeq-2.ns:7000"
	dialTestProxyA    = "127.0.0.1:17001"
	dialTestProxyB    = "127.0.0.1:17002"
)

func raftDialConfig(dial map[string]string) *Config {
	cfg := raftPeersConfig(map[string]string{
		peerTestSelf:  "codeq-0.ns:7000",
		peerTestOther: peerTestOtherAddr,
		dialTestThird: dialTestThirdAddr,
	})
	cfg.Raft.PeerDialAddrs = dial
	return cfg
}

func TestLoadConfigOptional_RaftPeerDialAddrs(t *testing.T) {
	t.Setenv("RAFT_PEER_DIAL_ADDRS", " codeq-1 = 127.0.0.1:17001 ,codeq-2=127.0.0.1:17002,")
	cfg, err := LoadConfigOptional("")
	if err != nil {
		t.Fatalf("LoadConfigOptional: %v", err)
	}
	want := map[string]string{peerTestOther: dialTestProxyA, dialTestThird: dialTestProxyB}
	if len(cfg.Raft.PeerDialAddrs) != len(want) {
		t.Fatalf("PeerDialAddrs = %v, want %v", cfg.Raft.PeerDialAddrs, want)
	}
	for id, addr := range want {
		if got := cfg.Raft.PeerDialAddrs[id]; got != addr {
			t.Errorf("PeerDialAddrs[%s] = %q, want %q", id, got, addr)
		}
	}
}

func TestLoadConfigOptional_RaftPeerDialAddrsRefusesMalformed(t *testing.T) {
	for _, value := range []string{"codeq-1=127.0.0.1:17001,broken", "codeq-1=127.0.0.1:17001,=nokey", "codeq-1=127.0.0.1:17001,noaddr="} {
		t.Setenv("RAFT_PEER_DIAL_ADDRS", value)
		_, err := LoadConfigOptional("")
		if invalid := errorsOf[*EnvError](err); len(invalid) != 1 || invalid[0].Name != "RAFT_PEER_DIAL_ADDRS" {
			t.Errorf("%q: error = %v, want one for RAFT_PEER_DIAL_ADDRS", value, err)
		}
	}
}

func TestLoadConfigOptional_RaftPeerDialAddrsUnsetByDefault(t *testing.T) {
	cfg, err := LoadConfigOptional("")
	if err != nil {
		t.Fatalf("LoadConfigOptional: %v", err)
	}
	if cfg.Raft.PeerDialAddrs != nil {
		t.Fatalf("PeerDialAddrs = %v, want nil", cfg.Raft.PeerDialAddrs)
	}
}

func TestValidate_RaftPeerDialAddrsAcceptsEveryOtherPeer(t *testing.T) {
	cfg := raftDialConfig(map[string]string{peerTestOther: dialTestProxyA, dialTestThird: dialTestProxyB})
	if err := cfg.Validate(); err != nil {
		t.Fatalf("complete dial map rejected: %v", err)
	}
	if err := raftDialConfig(nil).Validate(); err != nil {
		t.Fatalf("absent dial map rejected: %v", err)
	}
}

func TestValidate_RaftPeerDialAddrsRejectsBadMaps(t *testing.T) {
	cases := map[string]struct {
		dial map[string]string
		want string
	}{
		"names self":      {map[string]string{peerTestSelf: dialTestProxyA, peerTestOther: dialTestProxyA, dialTestThird: dialTestProxyB}, "names this node"},
		"unknown peer":    {map[string]string{peerTestOther: dialTestProxyA, dialTestThird: dialTestProxyB, "codeq-9": dialTestProxyB}, "is not a peer"},
		"missing peer":    {map[string]string{peerTestOther: dialTestProxyA}, "no address for peer " + dialTestThird},
		"not host:port":   {map[string]string{peerTestOther: "127.0.0.1", dialTestThird: dialTestProxyB}, "host:port"},
		"wildcard":        {map[string]string{peerTestOther: "0.0.0.0:17001", dialTestThird: dialTestProxyB}, peerTestWildcard},
		"invalid port":    {map[string]string{peerTestOther: "127.0.0.1:0", dialTestThird: dialTestProxyB}, "invalid port"},
		"empty host":      {map[string]string{peerTestOther: ":17001", dialTestThird: dialTestProxyB}, "no host"},
		"no peers at all": {map[string]string{peerTestOther: dialTestProxyA}, "is not a peer"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := raftDialConfig(tc.dial)
			if name == "no peers at all" {
				cfg.Raft.Peers = nil
			}
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() = %v, want an error containing %q", err, tc.want)
			}
		})
	}
}

// The setting only matters with Raft; a leftover value on a node without
// Raft must not stop it from starting.
func TestValidate_RaftPeerDialAddrsIgnoredWithoutRaft(t *testing.T) {
	cfg := raftDialConfig(map[string]string{"codeq-9": "nonsense"})
	cfg.Raft.Enabled = false
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() = %v, want nil when raft is disabled", err)
	}
}
