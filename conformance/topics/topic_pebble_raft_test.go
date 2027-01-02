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

const topicAdminEndpoint = "/v1/codeq/admin/topics/events"

func TestPebbleTopicCatalogSurvivesApplicationRestart(t *testing.T) {
	t.Parallel()
	n := suite.StartWith(t, node.Basic(t.TempDir()+"/pebble"))
	created := putTopic(t, n, topicTestPolicy(20), http.StatusCreated)
	if created.Version != 1 {
		t.Fatalf("create = %#v", created)
	}
	n.Stop()
	n.Start()
	var got storedTopic
	status, body := suite.DoJSON(t, context.Background(), http.MethodGet, n.URL()+topicAdminEndpoint, "dev-token", nil, &got)
	if status != http.StatusOK || got.Version != 1 || got.Policy.MaxConsumers != 20 {
		t.Fatalf("after restart = %#v status=%d body=%s", got, status, body)
	}
}

// storedTopic is a topic with the ID that the server gives it.
type storedTopic struct {
	adminclient.Topic
	TopicID string `json:"topicId"`
}

func TestRaftTopicCatalogReplicationAndLeaderTransfer(t *testing.T) {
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
	created := putTopic(t, leader.Node, topicTestPolicy(20), http.StatusCreated)
	if created.Version != 1 || created.TopicID != "dev-tenant.events" {
		t.Fatalf("created = %#v", created)
	}
	replayed := putTopic(t, leader.Node, topicTestPolicy(20), http.StatusOK)
	if replayed.Version != 1 {
		t.Fatalf("replay version = %d", replayed.Version)
	}
	updated := putTopic(t, leader.Node, topicTestPolicy(40), http.StatusOK)
	if updated.Version != 2 {
		t.Fatalf("update version = %d", updated.Version)
	}

	for _, node := range nodes {
		waitTopicStatus(t, node, http.StatusOK, 2)
	}
	var follower *suite.Voter
	for _, node := range nodes {
		if node != leader {
			follower = node
			break
		}
	}
	putTopic(t, follower.Node, topicTestPolicy(80), http.StatusServiceUnavailable)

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
	waitTopicStatus(t, newLeader, http.StatusOK, 2)
	postTransfer := putTopic(t, newLeader.Node, topicTestPolicy(60), http.StatusOK)
	if postTransfer.Version != 3 {
		t.Fatalf("post-transfer version = %d", postTransfer.Version)
	}
	for _, node := range survivors {
		waitTopicStatus(t, node, http.StatusOK, 3)
	}

	status, body := suite.DoJSON(t, context.Background(), http.MethodDelete, newLeader.URL()+topicAdminEndpoint+"?deletionPolicy=Delete", "dev-token", nil, nil)
	if status != http.StatusNoContent {
		t.Fatalf("delete status=%d body=%s", status, body)
	}
	for _, node := range survivors {
		waitTopicStatus(t, node, http.StatusNotFound, 0)
	}
}

func topicTestPolicy(maxConsumers int) adminclient.TopicPolicy {
	return adminclient.TopicPolicy{
		PriorityTiers:      []int{0, 3},
		MaxAttempts:        5,
		DeadLetterTopicRef: "events-dlq",
		RetentionSeconds:   3600,
		MaxConsumers:       maxConsumers,
	}
}

func putTopic(t *testing.T, node *node.Node, policy adminclient.TopicPolicy, wantStatus int) storedTopic {
	t.Helper()
	var topic storedTopic
	status, body := suite.DoJSON(t, context.Background(), http.MethodPut, node.URL()+topicAdminEndpoint, "dev-token", policy, &topic)
	if status != wantStatus {
		t.Fatalf("PUT topic on %s status=%d want=%d body=%s", node.Address, status, wantStatus, body)
	}
	return topic
}

func waitTopicStatus(t *testing.T, node *suite.Voter, wantStatus int, wantVersion int64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		var topic adminclient.Topic
		status, _ := suite.DoJSON(t, context.Background(), http.MethodGet, node.URL()+topicAdminEndpoint, "dev-token", nil, &topic)
		if status == wantStatus && (wantVersion == 0 || topic.Version == wantVersion) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("node %s did not reach topic status=%d version=%d", node.ID, wantStatus, wantVersion)
}
