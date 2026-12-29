package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/buildinfo"
	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/readiness"
	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

const (
	bodyLive           = `{"status":"ok"}`
	bodyReadyStorage   = `{"status":"ok","checks":[{"name":"storage","status":"ok"}]}`
	bodyStorageFailed  = `{"checks":[{"name":"storage","status":"failed"}],"error":"not_ready","message":"the node cannot serve its role now","status":"unavailable"}`
	bodyReadyRaft      = `{"status":"ok","checks":[{"name":"storage","status":"ok"},{"name":"membership","status":"ok"},{"name":"raft","status":"ok"},{"name":"replication","status":"ok"}]}`
	bodyRaftLeaderLost = `{"checks":[{"name":"storage","status":"ok"},{"name":"membership","status":"ok"},{"name":"raft","status":"failed"},{"name":"replication","status":"ok"}],"error":"not_ready","message":"the node cannot serve its role now","status":"unavailable"}`
)

// bodyLacks is the answer of /readyz on a member that has not caught up with its
// cluster.
func bodyLacks(what string) string {
	return `{"checks":[{"name":"storage","status":"ok"},{"name":"membership","status":"ok"},{"name":"raft","status":"ok"},{"name":"replication","status":"failed","reason":"` +
		what + `"}],"error":"not_ready","message":"the node cannot serve its role now","status":"unavailable"}`
}

// waitNoMember polls /readyz until it says that a node is no member for a reason, and
// knows a leader or not. Whether the node has the log as well does not matter.
func waitNoMember(t *testing.T, baseURL string, reason error, leader bool) {
	t.Helper()
	want := []readiness.Result{
		{Name: checkStorage, Status: readiness.StatusOK},
		{Name: checkMembership, Status: readiness.StatusFailed, Reason: reason.Error()},
		{Name: checkRaft, Status: readiness.StatusFailed},
	}
	if leader {
		want[2].Status = readiness.StatusOK
	}
	var status int
	var body string
	if !wait.Poll(wait.DefaultTimeout, func() bool {
		status, body = healthGet(t, baseURL, "/readyz")
		var report readiness.Report
		return status == http.StatusServiceUnavailable && json.Unmarshal([]byte(body), &report) == nil &&
			len(report.Checks) == 4 && slices.Equal(report.Checks[:3], want)
	}) {
		t.Fatalf("GET /readyz = %d %s, want %+v", status, body, want)
	}
}

// healthGet calls an endpoint the way a probe does: without a token. It reads
// the body to its end and closes it, so the polling loops below reuse one
// connection per node instead of opening one per request.
func healthGet(t *testing.T, baseURL, path string) (int, string) {
	t.Helper()
	response, err := http.Get(baseURL + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("GET %s: read body: %v", path, err)
	}
	return response.StatusCode, string(body)
}

// expectLive checks the liveness answer, which depends on nothing.
func expectLive(t *testing.T, baseURL string) {
	t.Helper()
	if status, body := healthGet(t, baseURL, "/livez"); status != http.StatusOK || body != bodyLive {
		t.Fatalf("GET /livez = %d %s, want 200 %s", status, body, bodyLive)
	}
}

// waitReadiness polls a readiness endpoint until it gives the wanted answer.
// The server bounds a probe to one second, so on a stalled machine a single
// request may report a check as timeout; the wanted answer must still come.
func waitReadiness(t *testing.T, baseURL, path string, wantStatus int, wantBody string) {
	t.Helper()
	var status int
	var body string
	if !wait.Poll(wait.DefaultTimeout, func() bool {
		status, body = healthGet(t, baseURL, path)
		return status == wantStatus && body == wantBody
	}) {
		t.Fatalf("GET %s = %d %s, want %d %s", path, status, body, wantStatus, wantBody)
	}
}

// Without Raft a node is ready when its storage answers, whatever the number
// of shards. Once the store is closed the node is not ready and still live:
// a restart is the liveness probe's remedy, and it repairs no store.
func TestHealthEndpointsWithoutRaft(t *testing.T) {
	for name, shards := range map[string]int{"single node": 1, "two shards": 2} {
		t.Run(name, func(t *testing.T) {
			cfg := newTopicPebbleConfig(t, t.TempDir()+"/pebble")
			if shards > 1 {
				cfg.PersistenceConfig, _ = json.Marshal(map[string]any{topicPersistencePathKey: t.TempDir() + "/pebble", fwdNumShards: shards})
			}
			app, err := NewApplication(cfg)
			if err != nil {
				t.Fatalf("NewApplication: %v", err)
			}
			SetupMappings(app)
			server := httptest.NewServer(openapi.Check(t, app.Engine))
			t.Cleanup(server.Close)
			stopped := false
			stop := func() {
				if !stopped {
					stopped = true
					_ = app.TracingShutdown(context.Background())
				}
			}
			t.Cleanup(stop)

			expectLive(t, server.URL)
			waitReadiness(t, server.URL, "/readyz", http.StatusOK, bodyReadyStorage)
			waitReadiness(t, server.URL, "/healthz", http.StatusOK, bodyReadyStorage)
			// /readyz/raft keeps its meaning: never ready without Raft.
			if status, body := healthGet(t, server.URL, "/readyz/raft"); status != http.StatusServiceUnavailable || !strings.Contains(body, `"error":"not_ready"`) || !strings.Contains(body, `"numGroups":0`) {
				t.Fatalf("GET /readyz/raft without Raft = %d %s, want 503 not_ready with its view", status, body)
			}

			stop()
			waitReadiness(t, server.URL, "/readyz", http.StatusServiceUnavailable, bodyStorageFailed)
			waitReadiness(t, server.URL, "/healthz", http.StatusServiceUnavailable, bodyStorageFailed)
			expectLive(t, server.URL)
		})
	}
}

// The server reports the build its main package stamped, on /version and in
// the codeq_build_info metric.
func TestVersionEndpointAndMetricReportTheStampedBuild(t *testing.T) {
	buildinfo.Stamp("1.2.3", "0123abc", "2026-12-25T10:00:00Z")
	t.Cleanup(func() { buildinfo.Stamp("", "", "") })
	server := newListTasksServer(t, "ADMIN")

	status, body := healthGet(t, server.URL, "/version")
	if status != http.StatusOK {
		t.Fatalf("GET /version = %d %s", status, body)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("body %s: %v", body, err)
	}
	// A node without Raft is at the newest version its build supports, in a
	// cluster of its own.
	newest := float64(clusterversion.Build().Max)
	want := map[string]any{
		"version": "1.2.3", "commit": "0123abc", "builtAt": "2026-12-25T10:00:00Z", "goVersion": runtime.Version(),
		"minClusterVersion": float64(clusterversion.Min), "maxClusterVersion": newest, "clusterVersion": newest, "clusterId": got["clusterId"],
	}
	if id, _ := got["clusterId"].(string); len(got) != len(want) || id == "" {
		t.Fatalf("GET /version = %s, want exactly the keys of %v", body, want)
	}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("version[%q] = %v, want %v", key, got[key], value)
		}
	}

	_, metrics := healthGet(t, server.URL, "/metrics")
	sample := `codeq_build_info{commit="0123abc",go_version="` + runtime.Version() + `",version="1.2.3"} 1`
	if !strings.Contains(metrics, sample) {
		t.Fatalf("/metrics does not contain %s", sample)
	}
}

func startHealthCluster(t *testing.T) []*raftTestNode {
	t.Helper()
	ports := pickThreeFreePorts(t)
	ids := []string{topicNodeOne, topicNodeTwo, topicNodeThree}
	peers := map[string]string{}
	for i, id := range ids {
		peers[id] = "127.0.0.1:" + ports[i]
	}
	nodes := make([]*raftTestNode, len(ids))
	for i, id := range ids {
		nodes[i] = startRaftNode(t, id, peers, i == 0)
	}
	t.Cleanup(func() {
		for _, n := range nodes {
			_ = n.shutdown()
		}
	})
	return nodes
}

// In a Raft cluster the leader and the followers are all ready, because each
// of them knows the leader. /readyz/raft keeps its stricter meaning: only the
// node that leads and has verified its quorum answers 200.
func TestRaftLeaderAndFollowersAreReadyWhileOnlyTheLeaderVerifiesQuorum(t *testing.T) {
	nodes := startHealthCluster(t)
	waitForLeader(t, nodes, wait.DefaultTimeout)

	// Leadership may still move right after the first election, so the whole
	// cluster is observed in one pass until the pass is consistent.
	wait.Until(t, wait.DefaultTimeout, "three ready nodes, one of them the verified leader", func() bool {
		verified := 0
		for _, n := range nodes {
			if status, body := healthGet(t, n.server.URL, "/readyz"); status != http.StatusOK || body != bodyReadyRaft {
				return false
			}
			if status, body := healthGet(t, n.server.URL, "/healthz"); status != http.StatusOK || body != bodyReadyRaft {
				return false
			}
			leads := n.app.RaftGroups[0].IsLeader()
			switch status, _ := healthGet(t, n.server.URL, "/readyz/raft"); {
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
	parallelCluster(t)
	nodes := startHealthCluster(t)
	leader, _ := waitForLeader(t, nodes, wait.DefaultTimeout)
	var follower, other *raftTestNode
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
	if err := other.shutdown(); err != nil {
		t.Fatalf("stop %s: %v", other.id, err)
	}
	waitReadiness(t, follower.server.URL, "/readyz", http.StatusOK, bodyReadyRaft)

	if err := leader.shutdown(); err != nil {
		t.Fatalf("stop %s: %v", leader.id, err)
	}
	waitReadiness(t, follower.server.URL, "/readyz", http.StatusServiceUnavailable, bodyRaftLeaderLost)
	waitReadiness(t, follower.server.URL, "/healthz", http.StatusServiceUnavailable, bodyRaftLeaderLost)
	expectLive(t, follower.server.URL)
}
