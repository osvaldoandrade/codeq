package dispatch

import (
	"net/http"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// Claims run on the leader only. A follower forwards a long-poll to it, where
// it waits like a local one, for as long as the caller asked and no longer.
func TestLongPollThroughAFollowerWaitsOnTheLeader(t *testing.T) {
	t.Parallel()
	c := suite.StartTrio(t, suite.TrioOptions{Shards: 1, HTTPPeers: true, Base: suite.OneToken})
	leader := c.WaitLeaderOfAll(10 * time.Second)
	followers := c.Others(leader)

	start := time.Now()
	c.Expect(c.Claim(followers[0], "dev-token", 2), http.StatusNoContent, "", "long-poll on an idle queue")
	if took := time.Since(start); took < 2*time.Second || took > 2*time.Second+suite.WakeupFallback {
		t.Fatalf("a wait of 2 s took %s", took)
	}

	before := c.ClaimAttempts(t)
	answer := make(chan suite.FwdResp, 1)
	go func() { answer <- c.Claim(followers[0], "dev-token", 20) }()
	c.WaitForIdleClaims(t, before, 1)
	id := c.Create(followers[1], "dev-token", "GENERATE_MASTER")
	select {
	case r := <-answer:
		c.Expect(r, http.StatusOK, "", "long-poll with a new task")
		if r.Body["id"] != id {
			t.Fatalf("claimed %v, want %s", r.Body["id"], id)
		}
	case <-time.After(suite.WakeupFallback / 2):
		t.Fatal("the new task did not wake the claim")
	}
}

// A node that stops being the leader answers the claims that wait on it at
// once. They would otherwise sleep on a node that hands out nothing.
func TestLeaderWithoutQuorumAnswersItsWaitingClaims(t *testing.T) {
	t.Parallel()
	c := suite.StartTrio(t, suite.TrioOptions{Shards: 1, HTTPPeers: true, Base: suite.OneToken})
	leader := c.WaitLeaderOfAll(10 * time.Second)

	before := c.ClaimAttempts(t)
	const claims = 3
	answers := make(chan suite.FwdResp, claims)
	for range claims {
		go func() { answers <- c.Claim(leader, "dev-token", 30) }()
	}
	c.WaitForIdleClaims(t, before, claims)
	for _, i := range c.Others(leader) {
		c.Nodes[i].Close()
	}
	wait.Until(t, suite.WakeupTimeout, "the leader to step down", func() bool { return !c.Nodes[leader].Groups()[0].IsLeader() })
	for range claims {
		select {
		case r := <-answers:
			c.Expect(r, http.StatusServiceUnavailable, "leader_unavailable", "claim on a node that lost its quorum")
		case <-time.After(suite.WakeupFallback / 2):
			t.Fatal("a claim still waits on a node that is not the leader")
		}
	}
}
