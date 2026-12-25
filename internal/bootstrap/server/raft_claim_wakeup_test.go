package server

import (
	"net/http"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// Claims run on the leader only. A follower forwards a long-poll to it, where
// it waits like a local one, for as long as the caller asked and no longer.
func TestLongPollThroughAFollowerWaitsOnTheLeader(t *testing.T) {
	c := startForwardCluster(t, fwdOptions{shards: 1, httpPeers: true, base: staticForwardConfig})
	leader := c.waitLeaderOfAll(10 * time.Second)
	followers := c.others(leader)

	start := time.Now()
	c.expect(c.claim(followers[0], fwdToken, 2), http.StatusNoContent, "", "long-poll on an idle queue")
	if took := time.Since(start); took < 2*time.Second || took > 2*time.Second+wakeupFallback {
		t.Fatalf("a wait of 2 s took %s", took)
	}

	before := claimAttempts(t)
	answer := make(chan fwdResp, 1)
	go func() { answer <- c.claim(followers[0], fwdToken, 20) }()
	waitForIdleClaims(t, before, 1)
	id := c.create(followers[1], fwdToken, fwdCommand)
	select {
	case r := <-answer:
		c.expect(r, http.StatusOK, "", "long-poll with a new task")
		if r.body["id"] != id {
			t.Fatalf("claimed %v, want %s", r.body["id"], id)
		}
	case <-time.After(wakeupFallback / 2):
		t.Fatal("the new task did not wake the claim")
	}
}

// A node that stops being the leader answers the claims that wait on it at
// once. They would otherwise sleep on a node that hands out nothing.
func TestLeaderWithoutQuorumAnswersItsWaitingClaims(t *testing.T) {
	c := startForwardCluster(t, fwdOptions{shards: 1, httpPeers: true, base: staticForwardConfig})
	leader := c.waitLeaderOfAll(10 * time.Second)

	before := claimAttempts(t)
	const claims = 3
	answers := make(chan fwdResp, claims)
	for range claims {
		go func() { answers <- c.claim(leader, fwdToken, 30) }()
	}
	waitForIdleClaims(t, before, claims)
	for _, i := range c.others(leader) {
		c.nodes[i].stop()
	}
	wait.Until(t, wakeupTimeout, "the leader to step down", func() bool { return !c.nodes[leader].app.RaftGroups[0].IsLeader() })
	for range claims {
		select {
		case r := <-answers:
			c.expect(r, http.StatusServiceUnavailable, fwdUnavailable, "claim on a node that lost its quorum")
		case <-time.After(wakeupFallback / 2):
			t.Fatal("a claim still waits on a node that is not the leader")
		}
	}
}
