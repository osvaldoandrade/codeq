package contract

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

const (
	bodyReadyStorage   = `{"status":"ok","checks":[{"name":"storage","status":"ok"}]}`
	bodyRaftLeaderLost = `{"checks":[{"name":"storage","status":"ok"},{"name":"membership","status":"ok"},{"name":"raft","status":"failed"},{"name":"replication","status":"ok"}],"error":"not_ready","message":"the node cannot serve its role now","status":"unavailable"}`
)

// Without Raft a node is ready when its storage answers, whatever the number of shards.
func TestHealthEndpointsWithoutRaft(t *testing.T) {
	t.Parallel()
	for name, shards := range map[string]int{"single node": 1, "two shards": 2} {
		t.Run(name, func(t *testing.T) {
			cfg := node.Basic(t.TempDir() + "/pebble")
			if shards > 1 {
				cfg.PersistenceConfig, _ = json.Marshal(map[string]any{"path": t.TempDir() + "/pebble", "numShards": shards})
			}
			server := suite.StartWith(t, cfg)
			suite.ExpectLive(t, server.URL())
			suite.WaitReadiness(t, server.URL(), "/readyz", http.StatusOK, bodyReadyStorage)
			suite.WaitReadiness(t, server.URL(), "/healthz", http.StatusOK, bodyReadyStorage)
			// /readyz/raft keeps its meaning: never ready without Raft.
			if status, body := suite.HealthGet(t, server.URL(), "/readyz/raft"); status != http.StatusServiceUnavailable || !strings.Contains(body, `"error":"not_ready"`) || !strings.Contains(body, `"numGroups":0`) {
				t.Fatalf("GET /readyz/raft without Raft = %d %s, want 503 not_ready with its view", status, body)
			}
		})
	}
}

// The server reports its build on /version, and the same in the metric codeq_build_info.
func TestVersionEndpointAndMetricReportTheSameBuild(t *testing.T) {
	t.Parallel()
	server := suite.WithRole(t, "ADMIN")

	status, body := suite.HealthGet(t, server.URL(), "/version")
	if status != http.StatusOK {
		t.Fatalf("GET /version = %d %s", status, body)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("body %s: %v", body, err)
	}
	for _, key := range []string{"version", "commit", "builtAt", "clusterId"} {
		if text, _ := got[key].(string); text == "" {
			t.Errorf("version[%q] = %v, want a text", key, got[key])
		}
	}
	// The server in Rust has a data format of its own (ADR 0033).
	format := 4
	if server.InGo() {
		format = 3
	}
	// A node without Raft is a cluster of its own.
	if got["dataFormatVersion"] != float64(format) || got["formed"] != true {
		t.Errorf("GET /version = %s, want the data format %d and formed", body, format)
	}
	const info = "codeq_build_info"
	labels := map[string]string{"version": fmt.Sprint(got["version"]), "commit": fmt.Sprint(got["commit"])}
	if n := server.Metrics(info).Total(info, labels); n != 1 {
		t.Errorf("%s with %v is %v, want 1", info, labels, n)
	}
}

func startHealthCluster(t *testing.T) []*suite.Voter {
	t.Helper()
	ids, peers := []string{"node-1", "node-2", "node-3"}, suite.Peers(t)
	nodes := make([]*suite.Voter, len(ids))
	for i, id := range ids {
		nodes[i] = suite.StartRaftNode(t, id, peers, i == 0)
	}
	t.Cleanup(func() {
		for _, n := range nodes {
			_ = n.Shutdown()
		}
	})
	return nodes
}

// In a Raft cluster the leader and the followers are all ready, because each
// of them knows the leader. /readyz/raft keeps its stricter meaning: only the
// node that leads and has verified its quorum answers 200.
func TestRaftLeaderAndFollowersAreReadyWhileOnlyTheLeaderVerifiesQuorum(t *testing.T) {
	t.Parallel()
	nodes := startHealthCluster(t)
	suite.WaitForLeader(t, nodes, suite.Patience)

	// Leadership may still move right after the first election, so the whole
	// cluster is observed in one pass until the pass is consistent.
	wait.Until(t, suite.Patience, "three ready nodes, one of them the verified leader", func() bool {
		verified := 0
		for _, n := range nodes {
			if status, body := suite.HealthGet(t, n.URL(), "/readyz"); status != http.StatusOK || body != "{\"status\":\"ok\",\"checks\":[{\"name\":\"storage\",\"status\":\"ok\"},{\"name\":\"membership\",\"status\":\"ok\"},{\"name\":\"raft\",\"status\":\"ok\"},{\"name\":\"replication\",\"status\":\"ok\"}]}" {
				return false
			}
			if status, body := suite.HealthGet(t, n.URL(), "/healthz"); status != http.StatusOK || body != "{\"status\":\"ok\",\"checks\":[{\"name\":\"storage\",\"status\":\"ok\"},{\"name\":\"membership\",\"status\":\"ok\"},{\"name\":\"raft\",\"status\":\"ok\"},{\"name\":\"replication\",\"status\":\"ok\"}]}" {
				return false
			}
			leads := n.Groups()[0].IsLeader()
			switch status, _ := suite.HealthGet(t, n.URL(), "/readyz/raft"); {
			case status == http.StatusOK && leads:
				verified++
			case status == http.StatusServiceUnavailable && !leads:
			default:
				return false
			}
		}
		return verified == 1
	})
}

// A follower that can reach no leader cannot serve its role: it is not ready.
// It is still live, so the liveness probe does not restart it.
func TestFollowerThatLosesItsLeaderIsNotReadyButLive(t *testing.T) {
	node.Parallel(t)
	nodes := startHealthCluster(t)
	leader, _ := suite.WaitForLeader(t, nodes, suite.Patience)
	var follower, other *suite.Voter
	for _, n := range nodes {
		switch {
		case n == leader:
		case follower == nil:
			follower = n
		default:
			other = n
		}
	}

	// Two of three nodes are a quorum: the follower still has a leader.
	if err := other.Shutdown(); err != nil {
		t.Fatalf("stop %s: %v", other.ID, err)
	}
	suite.WaitReadiness(t, follower.URL(), "/readyz", http.StatusOK, "{\"status\":\"ok\",\"checks\":[{\"name\":\"storage\",\"status\":\"ok\"},{\"name\":\"membership\",\"status\":\"ok\"},{\"name\":\"raft\",\"status\":\"ok\"},{\"name\":\"replication\",\"status\":\"ok\"}]}")

	if err := leader.Shutdown(); err != nil {
		t.Fatalf("stop %s: %v", leader.ID, err)
	}
	suite.WaitReadiness(t, follower.URL(), "/readyz", http.StatusServiceUnavailable, bodyRaftLeaderLost)
	suite.WaitReadiness(t, follower.URL(), "/healthz", http.StatusServiceUnavailable, bodyRaftLeaderLost)
	suite.ExpectLive(t, follower.URL())
}
