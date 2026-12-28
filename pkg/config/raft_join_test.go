package config

import (
	"slices"
	"strings"
	"testing"
)

func joiningConfig(change func(*RaftConfig)) *Config {
	cfg := raftPeersConfig(map[string]string{peerTestSelf: "codeq-0.ns:7000"})
	cfg.Raft.Join = []string{"http://codeq-1:8080", "https://codeq-2.example.com"}
	if change != nil {
		change(&cfg.Raft)
	}
	return cfg
}

func TestLoadConfigOptional_RaftJoin(t *testing.T) {
	t.Setenv("RAFT_JOIN", " http://codeq-1:8080 ,http://codeq-2:8080,")
	cfg, err := LoadConfigOptional("")
	if err != nil {
		t.Fatalf("LoadConfigOptional: %v", err)
	}
	if want := []string{"http://codeq-1:8080", "http://codeq-2:8080"}; !slices.Equal(cfg.Raft.Join, want) {
		t.Errorf("Join = %q, want %q", cfg.Raft.Join, want)
	}
}

// A node that joins has no peers of its own: it needs an address the members
// can dial, and that is all. One without raft.muxEnabled announces the address
// it listens on.
func TestValidate_RaftJoinAccepts(t *testing.T) {
	for name, change := range map[string]func(*RaftConfig){
		"its own entry beside a wildcard listener": func(r *RaftConfig) { r.BindAddr = "[::]:7000" },
		"an address it listens on":                 func(r *RaftConfig) { r.Peers, r.BindAddr = nil, "codeq-0.ns:7000" },
		"no shared listener":                       func(r *RaftConfig) { r.MuxEnabled, r.BindAddr = false, "10.0.0.5:7000" },
		"the peers of the whole cluster": func(r *RaftConfig) {
			r.Peers = map[string]string{peerTestSelf: "codeq-0.ns:7000", peerTestOther: peerTestOtherAddr}
		},
	} {
		if err := joiningConfig(change).Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestValidate_RaftJoinRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*RaftConfig)
		key    string
		want   string
	}{
		"a node that forms a cluster": {func(r *RaftConfig) { r.Bootstrap = true }, "raft.join", "excludes raft.bootstrap"},
		"a member without a scheme":   {func(r *RaftConfig) { r.Join = []string{"http://codeq-1:8080", "codeq-2:8080"} }, "raft.join[1]", "HTTP base URL"},
		"a member with a password":    {func(r *RaftConfig) { r.Join = []string{"http://ops:SECRET@codeq-1:8080"} }, "raft.join[0]", "without a user or password"},
		"a wildcard listener alone":   {func(r *RaftConfig) { r.Peers, r.BindAddr = nil, ":7000" }, "raft.bindAddr", "the members can dial"},
		"a wildcard entry":            {func(r *RaftConfig) { r.Peers = map[string]string{peerTestSelf: "0.0.0.0:7000"} }, "raft.peers[" + peerTestSelf + "]", "wildcard"},
		"an entry that is not announced": {func(r *RaftConfig) {
			r.MuxEnabled, r.BindAddr = false, "0.0.0.0:7000"
		}, "raft.bindAddr", "wildcard"},
	} {
		t.Run(name, func(t *testing.T) {
			invalid := errorsOf[*ValueError](joiningConfig(tc.change).Validate())
			if len(invalid) != 1 || invalid[0].Key != tc.key || !strings.Contains(invalid[0].Problem, tc.want) || strings.Contains(invalid[0].Problem, "SECRET") {
				t.Fatalf("errors = %v, want one for %s that says %q", invalid, tc.key, tc.want)
			}
		})
	}
	// Without Raft nothing reads it.
	if err := joiningConfig(func(r *RaftConfig) { r.Enabled, r.Bootstrap = false, true }).Validate(); err != nil {
		t.Errorf("without Raft: %v", err)
	}
}
