package dispatch

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// controlOn pauses or resumes the queue of fwdCommand through a node.
func controlOn(c *suite.Trio, node int, action string) suite.FwdResp {
	c.T.Helper()
	r := c.Call(node, http.MethodPost, pathQueue+"/"+action, "dev-token", nil, nil)
	c.Expect(r, http.StatusOK, "", action+" on "+c.Nodes[node].ID)
	return r
}

// waitPaused waits until a node shows the queue of fwdCommand as paused by
// pause, or as not paused when that is empty.
func waitPaused(c *suite.Trio, node int, pause map[string]any) {
	c.T.Helper()
	wait.Until(c.T, wait.DefaultTimeout, c.Nodes[node].ID+" to show the state of the queue", func() bool {
		r := c.Call(node, http.MethodGet, pathQueue, "dev-token", nil, nil)
		c.Expect(r, http.StatusOK, "", "read the queue")
		return r.Body["paused"] == (pause != nil) && r.Body["pausedAt"] == pause["pausedAt"]
	})
}

// A pause that a follower is asked for holds on every node, and the next leader
// goes on with it. The resume, through a follower too, wakes a claim that waits.
func TestPauseThroughAFollowerSurvivesALeaderChange(t *testing.T) {
	t.Parallel()
	c := suite.StartTrio(t, suite.TrioOptions{Shards: 1, HTTPPeers: true, Base: suite.OneToken})
	c.WaitFormed()
	leader := c.WaitLeaderOfAll(10 * time.Second)
	id := c.Create(leader, "dev-token", "GENERATE_MASTER")

	paused := controlOn(c, c.Others(leader)[0], "pause")
	for node := range c.Nodes {
		c.Expect(c.Claim(node, "dev-token", 0), http.StatusNoContent, "", "claim from the paused queue")
		waitPaused(c, node, paused.Body)
	}

	c.Nodes[leader].Close()
	next := c.WaitLeaderOfAll(20 * time.Second)
	follower := c.Others(next)[0]
	for _, node := range []int{next, follower} {
		c.Expect(c.Claim(node, "dev-token", 0), http.StatusNoContent, "", "claim after the change of the leader")
	}
	if again := controlOn(c, follower, "pause"); again.Raw != paused.Raw {
		t.Fatalf("the pause is %s for the new leader, it was %s", again.Raw, paused.Raw)
	}

	before := c.ClaimAttempts(t)
	answer := make(chan suite.FwdResp, 1)
	go func() { answer <- c.Claim(follower, "dev-token", 20) }()
	c.WaitForIdleClaims(t, before, 1)
	controlOn(c, follower, "resume")
	select {
	case r := <-answer:
		c.Expect(r, http.StatusOK, "", "long-poll after the resume")
		if r.Body["id"] != id {
			t.Fatalf("claimed %s, want %s", r.Raw, id)
		}
	case <-time.After(suite.WakeupFallback / 2):
		t.Fatal("the resume did not wake the claim")
	}
	waitPaused(c, follower, nil)
}

// The groups of a cluster with several shards can have different leaders, and
// each one hands out the tasks of the shards it leads. All of them stop once
// the pause has reached them, and all go on after the resume.
func TestPauseReachesTheLeadersOfAllShards(t *testing.T) {
	node.Parallel(t)
	c := suite.StartTrio(t, suite.TrioOptions{Shards: 4, HTTPPeers: true, Base: suite.OneToken})
	c.WaitFormed()
	first := c.WaitLeaderOfAll(15 * time.Second)
	waiting := map[string]bool{}
	for range 16 {
		waiting[c.Create(first, "dev-token", "GENERATE_MASTER")] = true
	}
	nodes, _ := c.StopLeaderOfAll(first)
	paused := controlOn(c, nodes[0], "pause")
	for _, node := range nodes {
		waitPaused(c, node, paused.Body)
	}
	// A node that leads no group while two others share them answers 503.
	noTask := []int{http.StatusNoContent, http.StatusServiceUnavailable}
	for range 3 {
		for _, node := range nodes {
			if r := c.Claim(node, "dev-token", 0); !slices.Contains(noTask, r.Status) {
				t.Fatalf("a claim on %s got %d %s", c.Nodes[node].ID, r.Status, r.Raw)
			}
			if r := c.Call(node, http.MethodPost, "/v1/codeq/tasks/claim/batch", "dev-token", map[string]any{"commands": []string{"GENERATE_MASTER"}, "count": 5}, nil); !slices.Contains(noTask, r.Status) {
				t.Fatalf("a batch claim on %s got %d %s", c.Nodes[node].ID, r.Status, r.Raw)
			}
		}
	}

	controlOn(c, nodes[1], "resume")
	wait.Until(t, suite.WakeupTimeout, "every task to be delivered", func() bool {
		for _, node := range nodes {
			r := c.Claim(node, "dev-token", 0)
			if r.Status != http.StatusOK {
				continue
			}
			id, _ := r.Body["id"].(string)
			if !waiting[id] {
				t.Fatalf("delivered %s, which does not wait", r.Raw)
			}
			delete(waiting, id)
		}
		return len(waiting) == 0
	})
}
