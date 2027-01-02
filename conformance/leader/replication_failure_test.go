package leader

import (
	"net/http"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// TestLeaderThatLosesItsQuorumE2E writes to a real leader while both followers
// stop. The write that was in the log when the quorum went has an unknown
// outcome, and nothing invites a blind retry of it. The writes after it are
// refused before they are written, with a Retry-After.
func TestLeaderThatLosesItsQuorumE2E(t *testing.T) {
	node.Parallel(t)
	// The leader keeps its lease for four seconds after the last contact, so it
	// still takes the write that no follower confirms, also on a machine that is
	// busy. It loses the lead before it is tired of waiting for that write.
	c := suite.StartTrio(t, suite.TrioOptions{Shards: 1, HTTPPeers: true, Base: suite.OneToken, Raft: func(cfg *node.RaftSettings) {
		cfg.HeartbeatMS, cfg.ElectionMS, cfg.LeaderLeaseMS = 4000, 4000, 4000
		cfg.ApplyTimeoutSeconds = 20
	}})
	leader := c.WaitLeaderOfAll(30 * time.Second)
	create := func() suite.FwdResp {
		return c.Call(leader, http.MethodPost, "/v1/codeq/tasks", "dev-token", map[string]any{"command": "GENERATE_MASTER", "payload": 1}, nil)
	}
	c.Expect(create(), http.StatusAccepted, "", "create with a quorum")

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for _, node := range c.Others(leader) {
			c.Nodes[node].Close()
		}
	}()
	var first suite.FwdResp
	if !wait.Poll(30*time.Second, func() bool {
		first = create()
		return first.Status != http.StatusAccepted
	}) {
		t.Fatal("the leader still accepts creates without a quorum")
	}
	<-stopped
	c.Expect(first, http.StatusGatewayTimeout, "outcome_unknown", "the create in the log when the quorum went")
	if got := first.Header.Get("Retry-After"); got != "" {
		t.Fatalf("outcome_unknown carries Retry-After %q", got)
	}
	// expect checks the Retry-After of leader_unavailable.
	c.Expect(create(), http.StatusServiceUnavailable, "leader_unavailable", "a create without a leader")
}
