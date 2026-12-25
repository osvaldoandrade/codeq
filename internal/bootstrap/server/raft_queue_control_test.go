package server

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/testutil/hold"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// waitPauses waits until every node knows that all members can hold a pause.
func (c *fwdCluster) waitPauses() {
	c.t.Helper()
	wait.Until(c.t, 20*time.Second, "every node to reach the cluster version of a pause", func() bool {
		return !slices.ContainsFunc(c.nodes, func(n *fwdNode) bool {
			return n.app.ClusterReport().Current < clusterversion.QueueState.Since()
		})
	})
}

// control pauses or resumes the queue of fwdCommand through a node.
func (c *fwdCluster) control(node int, action string) fwdResp {
	c.t.Helper()
	r := c.call(node, http.MethodPost, pathQueue+"/"+action, fwdToken, nil, nil)
	c.expect(r, http.StatusOK, "", action+" on "+c.nodes[node].id)
	return r
}

// waitPaused waits until a node shows the queue of fwdCommand as paused by
// pause, or as not paused when that is empty.
func (c *fwdCluster) waitPaused(node int, pause map[string]any) {
	c.t.Helper()
	wait.Until(c.t, wait.DefaultTimeout, c.nodes[node].id+" to show the state of the queue", func() bool {
		r := c.call(node, http.MethodGet, pathQueue, fwdToken, nil, nil)
		c.expect(r, http.StatusOK, "", "read the queue")
		return r.body[keyPaused] == (pause != nil) && r.body["pausedAt"] == pause["pausedAt"]
	})
}

// A pause that a follower is asked for holds on every node, and the next leader
// goes on with it. The resume, through a follower too, wakes a claim that waits.
func TestPauseThroughAFollowerSurvivesALeaderChange(t *testing.T) {
	c := startForwardCluster(t, fwdOptions{shards: 1, httpPeers: true, base: staticForwardConfig})
	c.waitPauses()
	leader := c.waitLeaderOfAll(10 * time.Second)
	id := c.create(leader, fwdToken, fwdCommand)

	paused := c.control(c.others(leader)[0], pauseAction)
	for node := range c.nodes {
		c.expect(c.claim(node, fwdToken, 0), http.StatusNoContent, "", "claim from the paused queue")
		c.waitPaused(node, paused.body)
	}

	c.nodes[leader].stop()
	next := c.waitLeaderOfAll(20 * time.Second)
	follower := c.others(next)[0]
	for _, node := range []int{next, follower} {
		c.expect(c.claim(node, fwdToken, 0), http.StatusNoContent, "", "claim after the change of the leader")
	}
	if again := c.control(follower, pauseAction); again.raw != paused.raw {
		t.Fatalf("the pause is %s for the new leader, it was %s", again.raw, paused.raw)
	}

	before := claimAttempts(t)
	answer := make(chan fwdResp, 1)
	go func() { answer <- c.claim(follower, fwdToken, 20) }()
	waitForIdleClaims(t, before, 1)
	c.control(follower, endOfPause)
	select {
	case r := <-answer:
		c.expect(r, http.StatusOK, "", "long-poll after the resume")
		if r.body[keyID] != id {
			t.Fatalf("claimed %s, want %s", r.raw, id)
		}
	case <-time.After(wakeupFallback / 2):
		t.Fatal("the resume did not wake the claim")
	}
	c.waitPaused(follower, nil)
}

// A node that has just won an election may not have applied the pause that the
// previous leader acknowledged. It hands out nothing before it has.
func TestNewLeaderHoldsBackAQueueWhosePauseItHasNotApplied(t *testing.T) {
	apply := map[string]*hold.Gate{topicNodeOne: {}, topicNodeTwo: {}, topicNodeThree: {}}
	raftBeforeApply = func(id string, _ uint64) { apply[id].Wait() }
	t.Cleanup(func() { raftBeforeApply = nil })
	c := startForwardCluster(t, fwdOptions{shards: 1, httpPeers: true, base: staticForwardConfig})
	release := func() {
		for _, gate := range apply {
			gate.Open()
		}
	}
	t.Cleanup(release)
	c.waitPauses()
	old := c.waitLeaderOfAll(10 * time.Second)
	id := c.create(old, fwdToken, fwdCommand)
	for _, f := range c.others(old) {
		wait.Until(t, wait.DefaultTimeout, c.nodes[f].id+" to apply the create", func() bool {
			return c.call(f, http.MethodGet, pathTasks+"/"+id, fwdToken, nil, nil).status == http.StatusOK
		})
		apply[c.nodes[f].id].Close()
	}
	paused := c.control(old, pauseAction)
	c.nodes[old].stop()

	next := c.waitLeaderOfAll(20 * time.Second)
	wait.Until(t, wait.DefaultTimeout, "the state machine of the new leader to be held", func() bool { return apply[c.nodes[next].id].Waiting() == 1 })
	if state := c.call(next, http.MethodGet, pathQueue, fwdToken, nil, nil); state.status != http.StatusOK || state.body[keyPaused] != false {
		t.Fatalf("the new leader shows %d %s; it knows the pause already and the test proves nothing", state.status, state.raw)
	}
	answers := make(chan fwdResp, 2)
	for path, body := range map[string]map[string]any{
		pathClaim:     {keyCommands: []string{fwdCommand}},
		fwdBatchClaim: {keyCommands: []string{fwdCommand}, "count": 5},
	} {
		go func() { answers <- c.call(next, http.MethodPost, path, fwdToken, body, nil) }()
	}
	// The wait gives a server that decides too early the time to do it; one
	// that does not passes however long it is.
	wait.Poll(300*time.Millisecond, func() bool { return len(answers) > 0 })
	if len(answers) > 0 {
		t.Fatalf("a claim was answered before the new leader had applied its log: %s", (<-answers).raw)
	}
	release()
	for range 2 {
		c.expect(<-answers, http.StatusNoContent, "", "claim of the paused queue")
	}
	if again := c.control(next, pauseAction); again.raw != paused.raw {
		t.Fatalf("the pause is %s for the new leader, it was %s", again.raw, paused.raw)
	}
	c.control(next, endOfPause)
	if r := c.claim(next, fwdToken, 0); r.status != http.StatusOK || r.body[keyID] != id {
		t.Fatalf("claim after the resume: %d %s, want %s", r.status, r.raw, id)
	}
}

// The groups of a cluster with several shards can have different leaders, and
// each one hands out the tasks of the shards it leads. All of them stop once
// the pause has reached them, and all go on after the resume.
func TestPauseReachesTheLeadersOfAllShards(t *testing.T) {
	c := startForwardCluster(t, fwdOptions{shards: 4, httpPeers: true, base: staticForwardConfig})
	c.waitPauses()
	first := c.waitLeaderOfAll(15 * time.Second)
	waiting := map[string]bool{}
	for range 16 {
		waiting[c.create(first, fwdToken, fwdCommand)] = true
	}
	// One node leads every group after the start. The two that are left when it
	// stops usually share them.
	c.nodes[first].stop()
	nodes := c.others(first)
	var leads []int
	wait.Until(t, 20*time.Second, "both to know the new leader of every group", func() bool {
		var known bool
		leads, known = c.settled()
		for _, node := range nodes {
			for _, group := range c.nodes[node].app.RaftGroups {
				if id, _ := group.LeaderInfo(); id == c.nodes[first].id {
					return false
				}
			}
		}
		return known
	})
	t.Logf("groups led by each node: %v", leads)

	paused := c.control(nodes[0], pauseAction)
	for _, node := range nodes {
		c.waitPaused(node, paused.body)
	}
	// A node that leads no group while two others share them answers 503.
	noTask := []int{http.StatusNoContent, http.StatusServiceUnavailable}
	for range 3 {
		for _, node := range nodes {
			if r := c.claim(node, fwdToken, 0); !slices.Contains(noTask, r.status) {
				t.Fatalf("a claim on %s got %d %s", c.nodes[node].id, r.status, r.raw)
			}
			if r := c.call(node, http.MethodPost, fwdBatchClaim, fwdToken, map[string]any{keyCommands: []string{fwdCommand}, "count": 5}, nil); !slices.Contains(noTask, r.status) {
				t.Fatalf("a batch claim on %s got %d %s", c.nodes[node].id, r.status, r.raw)
			}
		}
	}

	c.control(nodes[1], endOfPause)
	wait.Until(t, wakeupTimeout, "every task to be delivered", func() bool {
		for _, node := range nodes {
			r := c.claim(node, fwdToken, 0)
			if r.status != http.StatusOK {
				continue
			}
			id, _ := r.body[keyID].(string)
			if !waiting[id] {
				t.Fatalf("delivered %s, which does not wait", r.raw)
			}
			delete(waiting, id)
		}
		return len(waiting) == 0
	})
}

// While one member runs the previous release no node pauses a queue: as the
// leader that member would ignore the record. It does not have the routes
// either, so the other nodes refuse the request themselves instead of passing
// its 404 on. Once the last member has the new build, every node takes it.
func TestQueueControlOpensWithTheLastUpgradedMember(t *testing.T) {
	c := newVersionCluster(t)
	old, upgraded := c.nodes[0], c.nodes[1:]
	for _, n := range upgraded {
		c.start(n, current, nil)
	}
	c.start(old, buildOnly, nil) // it bootstraps the cluster, so it leads first
	c.waitWrites()
	for !old.app.RaftGroups[0].IsLeader() {
		for _, n := range upgraded {
			if n.app.RaftGroups[0].IsLeader() {
				c.restart(n, current, nil)
			}
		}
		c.waitWrites()
	}
	control := func(n *versionNode, action string) (int, string) {
		return doJSON(t, context.Background(), http.MethodPost, n.server.URL+pathQueue+"/"+action, fwdToken, nil, nil)
	}
	if status, body := control(old, pauseAction); status != http.StatusNotFound {
		t.Fatalf("the previous release answers a pause with %d %s; the test proves nothing", status, body)
	}
	for _, n := range upgraded {
		for _, action := range []string{pauseAction, endOfPause, purgeAction + "?state=ready"} {
			status, body := control(n, action)
			if status != http.StatusServiceUnavailable || !strings.Contains(body, `"error":"`+domain.ErrFeatureUnavailable.Code+`"`) {
				t.Fatalf("%s on %s next to the previous release: %d %s, want 503 %s", action, n.id, status, body, domain.ErrFeatureUnavailable.Code)
			}
		}
	}

	c.restart(old, current, nil)
	c.waitVersion(clusterversion.Build().Max)
	c.waitWrites()
	for _, n := range c.nodes {
		for _, action := range []string{pauseAction, endOfPause, purgeAction + "?state=ready"} {
			if status, body := control(n, action); status != http.StatusOK {
				t.Fatalf("%s on %s after the upgrade: %d %s", action, n.id, status, body)
			}
		}
	}
}
