package leader

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// TestRaft3NodeFailover spins up three in-process codeq instances
// joined into a raft cluster, exercises the write path against the
// leader, kills the leader, and verifies the survivors elect a new
// one and see consistent state.
//
// This is the M1 proof: replication actually works, failover actually
// recovers, and the rest of codeq stays oblivious to which node is
// leader at any moment.
func TestRaft3NodeFailover(t *testing.T) {
	node.Parallel(t)
	// 1. Pre-grab three free loopback ports so the bootstrap
	//    configuration can reference them by their final address.
	peers := suite.Peers(t)

	// 2. Spawn all three nodes. Only node-1 bootstraps; the others
	//    start as fresh followers and pick up the configuration from
	//    the leader via raft replication.
	nodes := make([]*suite.Voter, 3)
	for i, id := range []string{"node-1", "node-2", "node-3"} {
		nodes[i] = suite.StartRaftNode(t, id, peers, i == 0 /* bootstrap */)
	}
	t.Cleanup(func() {
		for _, n := range nodes {
			if n != nil && !n.Closed.Load() {
				_ = n.Shutdown()
			}
		}
	})

	// 3. Wait for a leader to emerge. A single-shard cluster should
	//    elect one within two seconds (steadyTimeouts).
	leader, _ := suite.WaitForLeader(t, nodes, wait.DefaultTimeout)
	t.Logf("first leader elected: %s", leader.ID)

	// 4. Submit tasks against the current leader. Each create call
	//    travels: REST → leader → raft.Apply → FSM Apply on all 3
	//    nodes → response.
	taskIDs := make([]string, 0, 20)
	for i := range 20 {
		id := createTaskOnLeader(t, leader, fmt.Sprintf(`{"i":%d}`, i))
		taskIDs = append(taskIDs, id)
	}

	// 5. Every node — leader and followers — must answer GET /tasks/:id
	//    consistently. Followers serve reads from their local Pebble.
	for _, n := range nodes {
		for _, id := range taskIDs {
			body := getTask(t, n, id)
			if !strings.Contains(body, id) {
				t.Fatalf("node %s missing task %s: body=%s", n.ID, id, body)
			}
		}
	}

	// 6. Kill the leader. The two survivors must elect a new leader
	//    within an election timeout window.
	t.Logf("killing leader %s", leader.ID)
	if err := leader.Shutdown(); err != nil {
		t.Fatalf("leader shutdown: %v", err)
	}

	survivors := make([]*suite.Voter, 0, 2)
	for _, n := range nodes {
		if n != leader {
			survivors = append(survivors, n)
		}
	}

	newLeader, _ := suite.WaitForLeader(t, survivors, wait.DefaultTimeout)
	if newLeader.ID == leader.ID {
		t.Fatalf("election returned the dead leader %s", leader.ID)
	}
	t.Logf("new leader elected: %s", newLeader.ID)

	// 7. Writes must continue to work against the new leader.
	for i := 20; i < 30; i++ {
		id := createTaskOnLeader(t, newLeader, fmt.Sprintf(`{"i":%d}`, i))
		taskIDs = append(taskIDs, id)
	}

	// 8. Both survivors must see ALL 30 tasks. The follower's view
	//    confirms replication caught up.
	for _, n := range survivors {
		for _, id := range taskIDs {
			body := getTask(t, n, id)
			if !strings.Contains(body, id) {
				t.Errorf("survivor %s missing task %s after failover", n.ID, id)
			}
		}
	}
}

func createTaskOnLeader(t *testing.T, leader *suite.Voter, payload string) string {
	t.Helper()
	body := `{"command":"GENERATE_MASTER","payload":` + payload + `,"priority":5}`
	req, _ := http.NewRequest(http.MethodPost, leader.URL()+"/v1/codeq/tasks", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer dev-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("create on leader %s: %v", leader.ID, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("create on leader %s: status %d body=%s", leader.ID, resp.StatusCode, suite.ReadAll(resp.Body))
	}
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	id, _ := out["id"].(string)
	if id == "" {
		t.Fatalf("create on leader %s returned no id", leader.ID)
	}
	return id
}

func getTask(t *testing.T, n *suite.Voter, id string) string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		req, _ := http.NewRequest(http.MethodGet, n.URL()+"/v1/codeq/tasks/"+id, nil)
		req.Header.Set("Authorization", "Bearer dev-token")
		resp, err := http.DefaultClient.Do(req)
		if err == nil && resp.StatusCode == http.StatusOK {
			b := suite.ReadAll(resp.Body)
			resp.Body.Close()
			return b
		}
		if resp != nil {
			resp.Body.Close()
		}
		// Follower may be a few ms behind the leader's apply; retry.
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("[%s] GET /tasks/%s never returned 200", n.ID, id)
	return ""
}
