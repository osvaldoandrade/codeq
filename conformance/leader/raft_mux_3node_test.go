package leader

import (
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// TestRaft_Mux_3Node_4Shard verifies the M2.T3 end-state: every Pebble
// shard's raft group shares a single TCP port per node. 3 nodes × 4
// shards = 12 raft groups across just 3 listeners (one per node).
// Same correctness checks as TestRaft_MultiShard_3Node — writes
// replicate, kill node, failover, all 60 tasks consistent on
// survivors — but with the mux transport.
func TestRaft_Mux_3Node_4Shard(t *testing.T) {
	node.Parallel(t)
	const numShards = 4
	const numNodes = 3

	// Mux mode needs only one port per node — no contiguous range.
	// Pre-grab 3 free ports (any free ports, not contiguous).
	peers := suite.Peers(t)

	nodes := make([]*suite.Voter, numNodes)
	for i, id := range []string{"node-2", "node-3"} {
		nodes[i+1] = startMuxRaftNode(t, id, peers, numShards, false)
	}
	nodes[0] = startMuxRaftNode(t, "node-1", peers, numShards, true)
	t.Cleanup(func() {
		for _, n := range nodes {
			if n != nil && !n.Closed.Load() {
				_ = n.Shutdown()
			}
		}
	})

	survivors := func() []*suite.Voter {
		out := make([]*suite.Voter, 0, len(nodes))
		for _, n := range nodes {
			if !n.Closed.Load() {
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
				t.Fatalf("node %s missing task %s after initial writes", n.ID, id)
			}
		}
	}

	t.Logf("killing %s", nodes[0].ID)
	if err := nodes[0].Shutdown(); err != nil {
		t.Fatalf("shutdown node-1: %v", err)
	}

	moreIDs := submitTasksAcrossNodes(t, survivors(), 20, wait.DefaultTimeout)
	ids = append(ids, moreIDs...)

	for _, n := range survivors() {
		for _, id := range ids {
			body := getTask(t, n, id)
			if !strings.Contains(body, id) {
				t.Errorf("survivor %s missing task %s after failover", n.ID, id)
			}
		}
	}
}

func startMuxRaftNode(t *testing.T, id string, peers map[string]string, numShards int, bootstrap bool) *suite.Voter {
	t.Helper()
	return startMuxRaftNodeBound(t, id, peers[id], peers, numShards, bootstrap)
}

// startMuxRaftNodeBound is startMuxRaftNode listening on bindAddr instead
// of the node's own peer address (production binds the wildcard ":7000").
// Other machines reach such an address, and the nodes of a test have no
// certificates, so the node says that plaintext is meant there.
func startMuxRaftNodeBound(t *testing.T, id, bindAddr string, peers map[string]string, numShards int, bootstrap bool) *suite.Voter {
	t.Helper()
	pcfg := suite.Storage(t.TempDir()+"/pebble", numShards, false)
	cfg := node.Basic(t.TempDir() + "/pebble")
	cfg.PersistenceConfig = pcfg
	cfg.ResultWebhookMaxAttempts = 3
	cfg.Raft = node.RaftSettings{
		Enabled:             true,
		SelfID:              id,
		BindAddr:            bindAddr,
		Bootstrap:           bootstrap,
		Peers:               peers,
		MuxEnabled:          true,
		AllowInsecure:       bindAddr != peers[id],
		CommitMS:            10,
		ApplyTimeoutSeconds: 3,
	}
	suite.SteadyTimeouts(&cfg.Raft)
	return &suite.Voter{Node: suite.Launched(t, cfg), ID: id, BindAddr: bindAddr}
}
