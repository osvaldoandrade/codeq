package topics

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/adminclient"
)

// policyNode drives one node over HTTP as an administrator who is also the
// producer.
type policyNode struct {
	t   *testing.T
	url string
}

func (n policyNode) expect(want int, method, path string, body any) {
	n.t.Helper()
	if status, raw := suite.DoJSON(n.t, context.Background(), method, n.url+"/v1/codeq"+path, "dev-token", body, nil); status != want {
		n.t.Fatalf("%s %s: %d %s, want %d", method, path, status, raw, want)
	}
}

// topic stores the policy of the queue "events", whose tasks live for the
// given time at most.
func (n policyNode) topic(want int, lifetime time.Duration) {
	n.t.Helper()
	n.expect(want, http.MethodPut, "/admin/topics/events", adminclient.TopicPolicy{
		PriorityTiers: []int{0}, MaxAttempts: 5, DeadLetterTopicRef: "events-dlq", RetentionSeconds: int(lifetime.Seconds()), AbsoluteExpiry: true,
	})
}

// create asks for a task that lives for the given time, or for one without a
// deadline when that is zero.
func (n policyNode) create(want int, id string, lifetime time.Duration) {
	n.t.Helper()
	body := map[string]any{"command": "events", "payload": map[string]any{}, "taskId": id}
	if lifetime > 0 {
		body["expiresAt"] = time.Now().Add(lifetime).UTC().Format(time.RFC3339Nano)
	}
	n.expect(want, http.MethodPost, "/tasks", body)
}

// The server remembers the policy of a queue, and that a queue has none. The
// answer to a write of the topic ends that: the next create follows the new
// policy.
func TestTopicPolicyAppliesToTheNextCreate(t *testing.T) {
	t.Parallel()
	n := policyNode{t: t, url: suite.WithDeadlines(t, 0).URL()}
	n.create(http.StatusAccepted, "before-the-topic", 0)
	n.topic(http.StatusCreated, time.Hour)
	n.create(http.StatusBadRequest, "without-a-deadline", 0)
	n.create(http.StatusAccepted, "within-an-hour", 30*time.Minute)
	n.topic(http.StatusOK, 10*time.Minute)
	n.create(http.StatusBadRequest, "over-ten-minutes", 30*time.Minute)
	n.create(http.StatusAccepted, "within-ten-minutes", 5*time.Minute)
}

func TestDeletedTopicPolicyStopsApplying(t *testing.T) {
	t.Parallel()
	n := policyNode{t: t, url: suite.WithDeadlines(t, 0).URL()}
	n.topic(http.StatusCreated, time.Hour)
	n.create(http.StatusBadRequest, "under-the-topic", 0)
	n.expect(http.StatusNoContent, http.MethodDelete, "/admin/topics/events?deletionPolicy=Delete", nil)
	n.create(http.StatusAccepted, "after-the-topic", 0)
}

// Every node answers reads and so remembers policies. A change goes through
// the leader and reaches the others in the log. A follower must follow it, and
// must still do so when it is elected.
func TestRaftTopicPolicyIsCurrentOnEveryNode(t *testing.T) {
	node.Parallel(t)
	peers := suite.Peers(t)
	nodes := make([]*suite.Voter, 0, len(peers))
	for i, id := range []string{"node-1", "node-2", "node-3"} {
		nodes = append(nodes, suite.StartRaftNode(t, id, peers, i == 0, true))
	}
	t.Cleanup(func() {
		for _, node := range nodes {
			_ = node.Shutdown()
		}
	})
	leader, _ := suite.WaitForLeader(t, nodes, wait.DefaultTimeout)
	onLeader := policyNode{t: t, url: leader.URL()}
	onLeader.topic(http.StatusCreated, time.Hour)
	onLeader.create(http.StatusAccepted, "first", 30*time.Minute)
	for _, node := range nodes {
		// A task with a deadline is read under the policy of its queue, so
		// every node knows the policy from here on.
		wait.Until(t, wait.DefaultTimeout, node.ID+" to read the task", func() bool {
			status, _ := suite.DoJSON(t, context.Background(), http.MethodGet, node.URL()+"/v1/codeq/tasks/first", "dev-token", nil, nil)
			return status == http.StatusOK
		})
	}

	onLeader.topic(http.StatusOK, 10*time.Minute)
	followers := make([]*suite.Voter, 0, len(nodes)-1)
	for _, node := range nodes {
		waitTopicStatus(t, node, http.StatusOK, 2)
		if node != leader {
			followers = append(followers, node)
		}
	}
	if err := leader.Shutdown(); err != nil {
		t.Fatal(err)
	}
	next, _ := suite.WaitForLeader(t, followers, wait.DefaultTimeout)
	onNext := policyNode{t: t, url: next.URL()}
	onNext.create(http.StatusBadRequest, "over-ten-minutes", 30*time.Minute)
	onNext.create(http.StatusAccepted, "within-ten-minutes", 5*time.Minute)
}
