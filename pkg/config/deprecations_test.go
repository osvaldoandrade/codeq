package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// requireNotice fails unless msgs is exactly one message that names the key
// group, the release that removes it and the document that says what to do.
func requireNotice(t *testing.T, msgs []string, key string) {
	t.Helper()
	if len(msgs) != 1 {
		t.Fatalf("want one deprecation message for %s, got %d: %q", key, len(msgs), msgs)
	}
	for _, want := range []string{key, "v0.6.0", "UPGRADING.md"} {
		if !strings.Contains(msgs[0], want) {
			t.Errorf("message for %s does not mention %q: %s", key, want, msgs[0])
		}
	}
}

func TestDeprecations_CleanConfig(t *testing.T) {
	t.Parallel()
	configs := map[string]*Config{
		"zero": {},
		"single node on several Pebble shards": {
			PersistenceProvider: providerPebble,
			PersistenceConfig:   json.RawMessage(`{"path":"/var/lib/codeq/pebble","numShards":4}`),
		},
		"raft": {
			Raft: RaftConfig{
				Enabled:  true,
				SelfID:   "node-1",
				BindAddr: "node-1:7000",
				Peers:    map[string]string{"node-1": "node-1:7000", "node-2": "node-2:7000", "node-3": "node-3:7000"},
			},
		},
		"blank redis keys": {RedisAddr: "  ", RedisPassword: " "},
		"cluster and sharding blocks left at their zero values": {
			Cluster:  ClusterConfig{Enabled: false},
			Sharding: ShardingConfig{Enabled: false},
		},
	}
	for name, cfg := range configs {
		if msgs := cfg.Deprecations(); len(msgs) != 0 {
			t.Errorf("%s: want no deprecation message, got %q", name, msgs)
		}
	}
}

func TestDeprecations_ClusterEnabled(t *testing.T) {
	t.Parallel()
	cfg := &Config{Cluster: ClusterConfig{
		Enabled:  true,
		SelfID:   "node-a",
		GRPCAddr: ":9090",
		Nodes:    []ClusterNodeSpec{{ID: "node-a", GRPCAddr: "node-a:9090"}, {ID: "node-b", GRPCAddr: "node-b:9090"}},
	}}
	msgs := cfg.Deprecations()
	requireNotice(t, msgs, "cluster.*")
	for _, want := range []string{"CLUSTER_*", "Raft", "single node"} {
		if !strings.Contains(msgs[0], want) {
			t.Errorf("cluster message does not mention %q: %s", want, msgs[0])
		}
	}
}

// The next release refuses the cluster keys, not only the enabled mode, so a
// block that is present and disabled is reported too.
func TestDeprecations_ClusterBlockWithoutEnabled(t *testing.T) {
	t.Parallel()
	blocks := map[string]ClusterConfig{
		"cluster.selfId":   {SelfID: "node-a"},
		"cluster.grpcAddr": {GRPCAddr: ":9090"},
		"cluster.nodes":    {Nodes: []ClusterNodeSpec{{ID: "node-a", GRPCAddr: "node-a:9090"}}},
	}
	for key, block := range blocks {
		t.Run(key, func(t *testing.T) {
			t.Parallel()
			requireNotice(t, (&Config{Cluster: block}).Deprecations(), "cluster.*")
		})
	}
}

func TestDeprecations_Sharding(t *testing.T) {
	t.Parallel()
	blocks := map[string]ShardingConfig{
		"sharding.enabled":         {Enabled: true},
		"sharding.defaultShard":    {DefaultShard: "primary"},
		"sharding.commandMappings": {CommandMappings: map[string]string{"GENERATE_MASTER": "compute"}},
		"sharding.tenantOverrides": {TenantOverrides: map[string]string{"tenant-premium": "premium"}},
		"sharding.backends":        {Backends: map[string]ShardBackendConfig{"primary": {Address: "shard-primary:6379"}}},
	}
	for key, block := range blocks {
		t.Run(key, func(t *testing.T) {
			t.Parallel()
			msgs := (&Config{Sharding: block}).Deprecations()
			requireNotice(t, msgs, "sharding.*")
			if !strings.Contains(msgs[0], "numShards") {
				t.Errorf("sharding message does not say that Pebble shards stay: %s", msgs[0])
			}
		})
	}
}

func TestDeprecations_RedisAddr(t *testing.T) {
	t.Parallel()
	requireNotice(t, (&Config{RedisAddr: "localhost:6379"}).Deprecations(), "redisAddr")
}

func TestDeprecations_RedisPassword(t *testing.T) {
	t.Parallel()
	msgs := (&Config{RedisPassword: "secret"}).Deprecations()
	requireNotice(t, msgs, "redisPassword")
	if strings.Contains(msgs[0], "secret") {
		t.Errorf("message repeats the value of redisPassword: %s", msgs[0])
	}
}

func TestDeprecations_OneMessagePerKeyGroup(t *testing.T) {
	t.Parallel()
	cfg := &Config{
		RedisAddr:     "localhost:6379",
		RedisPassword: "secret",
		Cluster:       ClusterConfig{Enabled: true, SelfID: "node-a", GRPCAddr: ":9090"},
		Sharding:      ShardingConfig{Enabled: true, DefaultShard: "primary"},
	}
	msgs := cfg.Deprecations()
	wantOrder := []string{"cluster.*", "sharding.*", "redisAddr", "redisPassword"}
	if len(msgs) != len(wantOrder) {
		t.Fatalf("want %d messages, got %d: %q", len(wantOrder), len(msgs), msgs)
	}
	for i, key := range wantOrder {
		if !strings.HasPrefix(msgs[i], key+" ") {
			t.Errorf("message %d: want the one for %s, got %s", i, key, msgs[i])
		}
	}
}

// The keys reach Deprecations however the operator set them: in the file or,
// for the cluster mode, in the environment.
func TestDeprecations_FromFileAndEnvironment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "codeq.yml")
	file := "env: dev\ncluster:\n  enabled: true\n  selfId: node-a\n"
	if err := os.WriteFile(path, []byte(file), 0o600); err != nil {
		t.Fatal(err)
	}
	fromFile, err := LoadConfigOptional(path)
	if err != nil {
		t.Fatalf("LoadConfigOptional: %v", err)
	}
	requireNotice(t, fromFile.Deprecations(), "cluster.*")

	t.Setenv("CLUSTER_ENABLED", "true")
	fromEnv, err := LoadConfigOptional("")
	if err != nil {
		t.Fatalf("LoadConfigOptional: %v", err)
	}
	requireNotice(t, fromEnv.Deprecations(), "cluster.*")
}

// This release only warns: a configuration that sets every deprecated key
// still validates, as it did before.
func TestValidate_AcceptsDeprecatedKeys(t *testing.T) {
	t.Parallel()
	cfg := &Config{
		Env:            "dev",
		WorkerAudience: "codeq-worker",
		RedisAddr:      "localhost:6379",
		RedisPassword:  "secret",
		Cluster: ClusterConfig{
			Enabled:  true,
			SelfID:   "node-a",
			GRPCAddr: ":9090",
			Nodes:    []ClusterNodeSpec{{ID: "node-a", GRPCAddr: "node-a:9090"}},
		},
		Sharding: ShardingConfig{Enabled: true, DefaultShard: "primary"},
	}
	if len(cfg.Deprecations()) != 4 {
		t.Fatalf("want the four deprecated key groups reported, got %q", cfg.Deprecations())
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate rejects a configuration that is only deprecated: %v", err)
	}
}
