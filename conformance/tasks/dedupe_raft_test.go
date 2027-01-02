package tasks

import (
	"context"
	"net/http"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

const dedupeRaftCommand = "SYNC_CHANNEL"

// TestRaftDeduplicationSurvivesLeaderTransfer proves the deduplication
// mapping is replicated with the task: after the leader that wrote it stops,
// a create of the same key on the new leader still joins the waiting task.
func TestRaftDeduplicationSurvivesLeaderTransfer(t *testing.T) {
	node.Parallel(t)
	peers := suite.Peers(t)
	nodes := make([]*suite.Voter, 3)
	for i, id := range []string{"node-1", "node-2", "node-3"} {
		nodes[i] = suite.StartRaftNode(t, id, peers, i == 0)
	}
	t.Cleanup(func() {
		for _, node := range nodes {
			if node != nil && !node.Closed.Load() {
				_ = node.Shutdown()
			}
		}
	})

	leader, _ := suite.WaitForLeader(t, nodes, wait.DefaultTimeout)
	first := createDeduplicated(t, leader, "channel-7")
	if again := createDeduplicated(t, leader, "channel-7"); again != first {
		t.Fatalf("create on the leader returned %s, want waiting task %s", again, first)
	}

	if err := leader.Shutdown(); err != nil {
		t.Fatalf("leader shutdown: %v", err)
	}
	survivors := make([]*suite.Voter, 0, 2)
	for _, node := range nodes {
		if node != leader {
			survivors = append(survivors, node)
		}
	}
	newLeader, _ := suite.WaitForLeader(t, survivors, wait.DefaultTimeout)
	if got := createDeduplicated(t, newLeader, "channel-7"); got != first {
		t.Fatalf("create on the new leader returned %s, want replicated waiting task %s", got, first)
	}
	if other := createDeduplicated(t, newLeader, "channel-8"); other == first {
		t.Fatal("a different key joined the task of channel-7")
	}
}

func createDeduplicated(t *testing.T, node *suite.Voter, key string) string {
	t.Helper()
	var task struct {
		ID string `json:"id"`
	}
	body := map[string]any{"command": dedupeRaftCommand, "payload": map[string]string{"channel": key}, "deduplicationKey": key}
	status, raw := suite.DoJSON(t, context.Background(), http.MethodPost, node.URL()+"/v1/codeq/tasks", "dev-token", body, &task)
	if status != http.StatusAccepted || task.ID == "" {
		t.Fatalf("create %s on %s: status %d body %s", key, node.ID, status, raw)
	}
	return task.ID
}
