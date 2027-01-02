package leader

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// TestRaftClaimAfterLeaderLoss is the dispatch contract for a 3-voter
// cluster: a task committed on the old leader must be claimable on the
// leader that replaces it, without restarting that process.
func TestRaftClaimAfterLeaderLoss(t *testing.T) {
	node.Parallel(t)
	peers := suite.Peers(t)
	nodes := make([]*suite.Voter, 3)
	for i, id := range []string{"node-1", "node-2", "node-3"} {
		nodes[i] = suite.StartRaftNode(t, id, peers, i == 0)
	}
	t.Cleanup(func() {
		for _, n := range nodes {
			if n != nil && !n.Closed.Load() {
				_ = n.Shutdown()
			}
		}
	})

	leader, probeID := suite.WaitForLeader(t, nodes, wait.DefaultTimeout)
	taskID := createTaskOnLeader(t, leader, `{"k":"before-failover"}`)
	for _, n := range nodes {
		if n == leader {
			continue
		}
		body := getTask(t, n, taskID)
		if !strings.Contains(body, taskID) {
			t.Fatalf("follower %s missing replicated task %s: %s", n.ID, taskID, body)
		}
	}

	if err := leader.Shutdown(); err != nil {
		t.Fatalf("leader shutdown: %v", err)
	}
	survivors := make([]*suite.Voter, 0, 2)
	for _, n := range nodes {
		if n != leader {
			survivors = append(survivors, n)
		}
	}
	newLeader, freshID := suite.WaitForLeader(t, survivors, wait.DefaultTimeout)
	if newLeader.ID == leader.ID {
		t.Fatalf("election returned the dead leader %s", leader.ID)
	}

	got := claimTaskIDs(t, newLeader, 8)
	for _, id := range []string{probeID, taskID} {
		if _, ok := got[id]; !ok {
			t.Fatalf("new leader %s did not deliver pre-failover task %s; claimed %v (post-failover create %s)", newLeader.ID, id, got, freshID)
		}
	}
	if _, ok := got[freshID]; !ok {
		t.Fatalf("new leader %s did not deliver a task it created after election: %s (claimed %v)", newLeader.ID, freshID, got)
	}
}

func claimTaskIDs(t *testing.T, n *suite.Voter, max int) map[string]struct{} {
	t.Helper()
	out := make(map[string]struct{})
	for range max {
		req, err := http.NewRequest(http.MethodPost, n.URL()+"/v1/codeq/tasks/claim", strings.NewReader(`{"commands":["GENERATE_MASTER"],"leaseSeconds":30}`))
		if err != nil {
			t.Fatalf("claim request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer dev-token")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("claim on %s: %v", n.ID, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode == http.StatusNoContent {
			return out
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("claim on %s: status %d body=%s", n.ID, resp.StatusCode, body)
		}
		out[taskIDFromBody(string(body))] = struct{}{}
	}
	return out
}

func taskIDFromBody(body string) string {
	const key = `"id":"`
	i := strings.Index(body, key)
	if i < 0 {
		return ""
	}
	rest := body[i+len(key):]
	j := strings.IndexByte(rest, '"')
	if j < 0 {
		return ""
	}
	return rest[:j]
}
