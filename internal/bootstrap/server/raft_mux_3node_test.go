package server

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	_ "github.com/osvaldoandrade/codeq/pkg/auth/static"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// TestRaft_Mux_3Node_4Shard verifies the M2.T3 end-state: every Pebble
// shard's raft group shares a single TCP port per node. 3 nodes × 4
// shards = 12 raft groups across just 3 listeners (one per node).
// Same correctness checks as TestRaft_MultiShard_3Node — writes
// replicate, kill node, failover, all 60 tasks consistent on
// survivors — but with the mux transport.
func TestRaft_Mux_3Node_4Shard(t *testing.T) {
	parallelCluster(t)
	const numShards = 4
	const numNodes = 3

	// Mux mode needs only one port per node — no contiguous range.
	// Pre-grab 3 free ports (any free ports, not contiguous).
	ports := pickThreeFreePorts(t)
	peers := map[string]string{
		"node-1": "127.0.0.1:" + ports[0],
		"node-2": "127.0.0.1:" + ports[1],
		"node-3": "127.0.0.1:" + ports[2],
	}

	nodes := make([]*raftTestNode, numNodes)
	for i, id := range []string{"node-2", "node-3"} {
		nodes[i+1] = startMuxRaftNode(t, id, peers, numShards, false)
	}
	nodes[0] = startMuxRaftNode(t, "node-1", peers, numShards, true)
	t.Cleanup(func() {
		for _, n := range nodes {
			if n != nil && !n.closed.Load() {
				_ = n.shutdown()
			}
		}
	})

	survivors := func() []*raftTestNode {
		out := make([]*raftTestNode, 0, len(nodes))
		for _, n := range nodes {
			if !n.closed.Load() {
				out = append(out, n)
			}
		}
		return out
	}

	ids := submitTasksAcrossNodes(t, survivors(), 40, wait.DefaultTimeout)
	for _, n := range survivors() {
		for _, id := range ids {
			body := getTask(t, n, id)
			if !strings.Contains(body, id) {
				t.Fatalf("node %s missing task %s after initial writes", n.id, id)
			}
		}
	}

	t.Logf("killing %s", nodes[0].id)
	if err := nodes[0].shutdown(); err != nil {
		t.Fatalf("shutdown node-1: %v", err)
	}

	moreIDs := submitTasksAcrossNodes(t, survivors(), 20, wait.DefaultTimeout)
	ids = append(ids, moreIDs...)

	for _, n := range survivors() {
		for _, id := range ids {
			body := getTask(t, n, id)
			if !strings.Contains(body, id) {
				t.Errorf("survivor %s missing task %s after failover", n.id, id)
			}
		}
	}
}

func startMuxRaftNode(t *testing.T, id string, peers map[string]string, numShards int, bootstrap bool) *raftTestNode {
	t.Helper()
	return startMuxRaftNodeBound(t, id, peers[id], peers, numShards, bootstrap)
}

// startMuxRaftNodeBound is startMuxRaftNode listening on bindAddr instead
// of the node's own peer address (production binds the wildcard ":7000").
// Other machines reach such an address, and the nodes of a test have no
// certificates, so the node says that plaintext is meant there.
func startMuxRaftNodeBound(t *testing.T, id, bindAddr string, peers map[string]string, numShards int, bootstrap bool) *raftTestNode {
	t.Helper()
	pcfg := raftStorage(t.TempDir()+"/pebble", numShards, false)
	cfg := &config.Config{
		Port:                            0,
		Timezone:                        "UTC",
		LogLevel:                        "error",
		LogFormat:                       "json",
		Env:                             "dev",
		DefaultLeaseSeconds:             60,
		RequeueInspectLimit:             50,
		LocalArtifactsDir:               t.TempDir(),
		MaxAttemptsDefault:              5,
		BackoffPolicy:                   "fixed",
		BackoffBaseSeconds:              1,
		BackoffMaxSeconds:               3,
		WebhookHmacSecret:               "secret",
		WorkerAudience:                  "codeq-worker",
		ResultWebhookMaxAttempts:        3,
		ResultWebhookBaseBackoffSeconds: 1,
		ResultWebhookMaxBackoffSeconds:  2,
		ProducerAuthProvider:            "static",
		ProducerAuthConfig:              json.RawMessage(`{"token":"dev-token","subject":"producer-dev","email":"dev@codeq.local","raw":{"role":"ADMIN","tenantId":"dev-tenant"}}`),
		WorkerAuthProvider:              "static",
		WorkerAuthConfig:                json.RawMessage(`{"token":"dev-token","subject":"worker-dev","scopes":["codeq:claim","codeq:heartbeat","codeq:abandon","codeq:nack","codeq:result"],"eventTypes":["*"],"raw":{"tenantId":"dev-tenant"}}`),
		PersistenceProvider:             "pebble",
		PersistenceConfig:               pcfg,
		Raft: config.RaftConfig{
			Enabled:             true,
			SelfID:              id,
			BindAddr:            bindAddr,
			Bootstrap:           bootstrap,
			Peers:               peers,
			MuxEnabled:          true,
			AllowInsecure:       bindAddr != peers[id],
			CommitMS:            10,
			ApplyTimeoutSeconds: 3,
		},
	}
	steadyTimeouts(&cfg.Raft)
	if err := cfg.Validate(); err != nil {
		t.Fatalf("[%s] validate: %v", id, err)
	}
	app, err := NewApplication(cfg)
	if err != nil {
		t.Fatalf("[%s] NewApplication: %v", id, err)
	}
	SetupMappings(app)
	server := httptest.NewServer(openapi.Check(t, app.Engine))
	return &raftTestNode{
		id:       id,
		app:      app,
		server:   server,
		bindAddr: bindAddr,
	}
}
