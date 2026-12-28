package config

import (
	"errors"
	"strconv"
	"strings"
	"testing"
)

func TestLoadConfigOptional_RaftEnvOverrides(t *testing.T) {
	t.Setenv("RAFT_ENABLED", "true")
	t.Setenv("RAFT_SELF_ID", "node-7")
	t.Setenv("RAFT_BIND_ADDR", ":7100")
	t.Setenv("RAFT_BOOTSTRAP", "true")
	t.Setenv("RAFT_PEERS", "node-1=host1:7000,node-2=host2:7000,node-7=host7:7100")
	t.Setenv("RAFT_HEARTBEAT_MS", "250")
	t.Setenv("RAFT_ELECTION_MS", "500")
	t.Setenv("RAFT_LEADER_LEASE_MS", "200")
	t.Setenv("RAFT_COMMIT_MS", "20")
	t.Setenv("RAFT_APPLY_TIMEOUT_SECONDS", "8")
	t.Setenv("RAFT_TOPIC_CATALOG_PROTOCOL", "v1")

	cfg, err := LoadConfigOptional("")
	if err != nil {
		t.Fatalf("LoadConfigOptional: %v", err)
	}
	if !cfg.Raft.Enabled {
		t.Errorf("Raft.Enabled: want true, got false")
	}
	if cfg.Raft.SelfID != "node-7" {
		t.Errorf("Raft.SelfID: want node-7, got %q", cfg.Raft.SelfID)
	}
	if cfg.Raft.BindAddr != ":7100" {
		t.Errorf("Raft.BindAddr: want :7100, got %q", cfg.Raft.BindAddr)
	}
	if !cfg.Raft.Bootstrap {
		t.Errorf("Raft.Bootstrap: want true, got false")
	}
	wantPeers := map[string]string{
		"node-1": "host1:7000",
		"node-2": "host2:7000",
		"node-7": "host7:7100",
	}
	if len(cfg.Raft.Peers) != len(wantPeers) {
		t.Fatalf("Raft.Peers: want %d entries, got %d (%+v)", len(wantPeers), len(cfg.Raft.Peers), cfg.Raft.Peers)
	}
	for id, addr := range wantPeers {
		if got := cfg.Raft.Peers[id]; got != addr {
			t.Errorf("Raft.Peers[%s]: want %q, got %q", id, addr, got)
		}
	}
	if cfg.Raft.HeartbeatMS != 250 {
		t.Errorf("Raft.HeartbeatMS: want 250, got %d", cfg.Raft.HeartbeatMS)
	}
	if cfg.Raft.ElectionMS != 500 {
		t.Errorf("Raft.ElectionMS: want 500, got %d", cfg.Raft.ElectionMS)
	}
	if cfg.Raft.LeaderLeaseMS != 200 {
		t.Errorf("Raft.LeaderLeaseMS: want 200, got %d", cfg.Raft.LeaderLeaseMS)
	}
	if cfg.Raft.CommitMS != 20 {
		t.Errorf("Raft.CommitMS: want 20, got %d", cfg.Raft.CommitMS)
	}
	if cfg.Raft.ApplyTimeoutSeconds != 8 {
		t.Errorf("Raft.ApplyTimeoutSeconds: want 8, got %d", cfg.Raft.ApplyTimeoutSeconds)
	}
	if cfg.Raft.TopicCatalogProtocol != "v1" {
		t.Errorf("Raft.TopicCatalogProtocol: want v1, got %q", cfg.Raft.TopicCatalogProtocol)
	}
}

func TestLoadConfigOptional_RaftDisabledByDefault(t *testing.T) {
	cfg, err := LoadConfigOptional("")
	if err != nil {
		t.Fatalf("LoadConfigOptional: %v", err)
	}
	if cfg.Raft.Enabled {
		t.Errorf("default Raft.Enabled: want false, got true")
	}
}

func TestLoadConfigOptional_RaftPeerHTTPAddrs(t *testing.T) {
	t.Setenv("RAFT_PEER_HTTP_ADDRS", "node-1=http://host1:8080,node-2=http://host2:8080,node-3=http://host3:8080")
	cfg, err := LoadConfigOptional("")
	if err != nil {
		t.Fatalf("LoadConfigOptional: %v", err)
	}
	want := map[string]string{
		"node-1": "http://host1:8080",
		"node-2": "http://host2:8080",
		"node-3": "http://host3:8080",
	}
	for id, url := range want {
		if got := cfg.Raft.PeerHTTPAddrs[id]; got != url {
			t.Errorf("PeerHTTPAddrs[%s]: want %q, got %q", id, url, got)
		}
	}
}

// A peer that is dropped leaves a smaller group than the operator wrote, with
// another quorum, so an entry that cannot be read fails the load.
func TestLoadConfigOptional_RaftPeersRefusesMalformed(t *testing.T) {
	for name, value := range map[string]string{
		"no equals sign": "node-1=ok:7000,malformed-no-equals",
		"no id":          "node-1=ok:7000,=missing-id",
		"no address":     "node-1=ok:7000,trailing-empty=",
	} {
		t.Setenv("RAFT_PEERS", value)
		_, err := LoadConfigOptional("")
		var invalid *EnvError
		if !errors.As(err, &invalid) || invalid.Name != "RAFT_PEERS" || !strings.Contains(invalid.Problem, "entry 2") {
			t.Errorf("%s: error = %v, want an EnvError for the second entry of RAFT_PEERS", name, err)
		}
	}
}

func TestLoadConfigOptional_RaftPeersSkipsBlankEntries(t *testing.T) {
	t.Setenv("RAFT_PEERS", " node-1 = ok:7000 ,, node-2=ok:7001,")
	cfg, err := LoadConfigOptional("")
	if err != nil {
		t.Fatalf("LoadConfigOptional: %v", err)
	}
	if len(cfg.Raft.Peers) != 2 || cfg.Raft.Peers["node-1"] != "ok:7000" || cfg.Raft.Peers["node-2"] != "ok:7001" {
		t.Errorf("Peers = %v, want the two entries", cfg.Raft.Peers)
	}

	// Blanks only are no list: they do not empty the one of the file.
	t.Setenv("RAFT_PEERS", " , ")
	cfg, err = LoadConfig(writeConfig(t, "raft:\n  peers: {node-7: \"ok:7007\"}\n"))
	if err != nil || cfg.Raft.Peers["node-7"] != "ok:7007" {
		t.Errorf("Peers = %v, %v; want the peers of the file", cfg, err)
	}
}

// 0 pins the cluster version and an absent key does not, so the two must not
// look alike, in the file or in the environment.
func TestLoadConfig_RaftMaxClusterVersionTellsZeroFromUnset(t *testing.T) {
	const pinned = "raft:\n  maxClusterVersion: 0\n"
	for name, c := range map[string]struct {
		file, env string
		want      string
	}{
		"nowhere":                       {"raft:\n  enabled: false\n", "", "no pin"},
		"in the file":                   {pinned, "", "0"},
		"the environment over the file": {pinned, " 3 ", "3"},
		"in the environment":            {"env: dev\n", "0", "0"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("RAFT_MAX_CLUSTER_VERSION", c.env)
			cfg, err := LoadConfig(writeConfig(t, c.file))
			if err != nil {
				t.Fatal(err)
			}
			got := "no pin"
			if pin := cfg.Raft.MaxClusterVersion; pin != nil {
				got = strconv.Itoa(*pin)
			}
			if got != c.want {
				t.Errorf("maxClusterVersion = %s, want %s", got, c.want)
			}
		})
	}
}

// The leaders of the shards are kept together until somebody turns that off, and
// whoever reads the setting can tell a default from a choice.
func TestLoadConfig_RaftKeepLeadersTogetherIsOnUnlessTurnedOff(t *testing.T) {
	const off = "raft:\n  keepLeadersTogether: false\n"
	for name, c := range map[string]struct {
		file, env        string
		together, chosen bool
	}{
		"nowhere":                       {"env: dev\n", "", true, false},
		"off in the file":               {off, "", false, true},
		"on in the file":                {"raft:\n  keepLeadersTogether: true\n", "", true, true},
		"the environment over the file": {off, "true", true, true},
		"off in the environment":        {"env: dev\n", "no", false, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("RAFT_KEEP_LEADERS_TOGETHER", c.env)
			cfg, err := LoadConfig(writeConfig(t, c.file))
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.Raft.LeadersTogether(); got != c.together {
				t.Errorf("together = %v, want %v", got, c.together)
			}
			if chosen := cfg.Raft.KeepLeadersTogether != nil; chosen != c.chosen {
				t.Errorf("somebody has set it = %v, want %v", chosen, c.chosen)
			}
		})
	}
}
