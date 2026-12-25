package server

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// ADR 0019 in a three-node Raft cluster.

// TestCancellationOpensWithTheLastUpgradedMember: a member that runs the previous
// release would, as the leader, drop a cancel request and hand the task out again.
// While there is one the other nodes refuse a cancel themselves, also when that
// member leads: it has no such route, and its 404 would say that there is no such
// task. The task goes its way. Once the last member is upgraded, every node takes
// the same cancel.
func TestCancellationOpensWithTheLastUpgradedMember(t *testing.T) {
	c, old, upgraded := startBehindAnOldLeader(t)
	on := newFinishedClient(t, "").at
	const id, command, cancel = "unwanted", "UPGRADE_CANCEL", "/tasks/unwanted/cancel"
	on(old).create(id, command, 5)
	on(old).call(http.StatusNotFound, http.MethodPost, cancel, "", nil) // otherwise the test proves nothing
	for _, n := range upgraded {
		raw := on(n).call(http.StatusServiceUnavailable, http.MethodPost, cancel, "", nil)
		if !strings.Contains(raw, `"error":"`+domain.ErrFeatureUnavailable.Code+`"`) ||
			!strings.Contains(raw, "cancellation needs cluster version 2 and the cluster is at 0") {
			t.Fatalf("cancel on %s next to the previous release: %s, want what it waits for", n.id, raw)
		}
	}
	raw := on(old).call(http.StatusOK, http.MethodPost, "/tasks/claim", fmt.Sprintf(`{"commands":[%q],"leaseSeconds":300}`, command), nil)
	if !strings.Contains(raw, id) || strings.Contains(raw, keyCancelRequestedAt) {
		t.Fatalf("claim of the task that nobody could cancel: %s", raw)
	}

	c.restart(old, current, nil)
	c.waitVersion(clusterversion.Build().Max)
	c.waitWrites()
	for _, n := range c.nodes {
		if raw := on(n).call(http.StatusOK, http.MethodPost, cancel, "", nil); !strings.Contains(raw, keyCancelRequestedAt) {
			t.Fatalf("cancel on %s after the upgrade: %s", n.id, raw)
		}
	}
}

// TestACancelThroughAnyNode: with several Raft groups each node leads some tasks
// and lags behind on the others. A producer that cancels a task it has just
// created, on whatever node, reaches the leader of that task, and so does the
// worker that hears of the request and stops.
func TestACancelThroughAnyNode(t *testing.T) {
	c := startForwardCluster(t, fwdOptions{
		shards: 6, httpPeers: true, base: staticForwardConfig,
		// A group keeps its leader, busy machine or not.
		raft: func(cfg *config.RaftConfig) {
			cfg.HeartbeatMS, cfg.ElectionMS, cfg.LeaderLeaseMS = 1000, 1000, 500
		},
	})
	c.waitClusterVersion(clusterversion.Build().Max)
	// The first node leads every group, and a request for any task goes there
	// before it is looked at. The two others share the groups.
	live := c.stopLeaderOfAll(c.waitLeaderOfAll(20 * time.Second))

	// post repeats a request that no leader took: nothing was written.
	post := func(node, want int, path string, body map[string]any) fwdResp {
		t.Helper()
		var r fwdResp
		wait.Until(t, 20*time.Second, "a leader for "+path, func() bool {
			r = c.call(node, http.MethodPost, path, fwdToken, body, nil)
			return r.body["error"] != fwdUnavailable
		})
		c.expect(r, want, "", path)
		return r
	}
	reason := map[string]any{keyReason: withdrawn}
	claim := func(id string) {
		t.Helper()
		// A node hands out the tasks of the groups it leads.
		wait.Until(t, wait.DefaultTimeout, "a node to hand out "+id, func() bool {
			return slices.ContainsFunc(live, func(node int) bool {
				r := c.claim(node, fwdToken, 0)
				if r.status == http.StatusOK && r.body[keyID] != id {
					t.Fatalf("%s hands out %s, want %s", c.nodes[node].id, r.raw, id)
				}
				return r.status == http.StatusOK
			})
		})
	}
	var ended []string
	for i := range 24 {
		here, there := live[i%2], live[(i+1)%2]
		// With an ID of its own the create goes to one group, whichever node
		// it is sent to.
		id := fmt.Sprintf("through-any-node-%d", i)
		post(here, http.StatusAccepted, pathTasks, map[string]any{keyCommand: fwdCommand, keyPayload: 1, fwdTaskID: id})
		ended = append(ended, id)
		if i%4 < 2 {
			if r := post(there, http.StatusOK, pathCancel(id), reason); r.body[keyStatus] != statusCancelled {
				t.Fatalf("cancel of a waiting task: %s", r.raw)
			}
			continue
		}
		claim(id)
		if r := post(there, http.StatusOK, pathCancel(id), reason); r.body[keyStatus] != statusInProgress {
			t.Fatalf("cancel of a task in progress: %s", r.raw)
		}
		if r := post(here, http.StatusOK, pathTasks+"/"+id+"/heartbeat", map[string]any{fwdExtend: 60}); r.body[keyCancelRequested] != true {
			t.Fatalf("the heartbeat says %s, want the cancel request", r.raw)
		}
		post(there, http.StatusOK, pathTasks+"/"+id+"/result", map[string]any{keyStatus: statusCancelled})
	}
	for _, node := range live {
		for _, id := range ended {
			wait.Until(t, wait.DefaultTimeout, c.nodes[node].id+" to show "+id+" cancelled", func() bool {
				task := c.call(node, http.MethodGet, pathTasks+"/"+id, fwdToken, nil, nil).body
				return task[keyStatus] == statusCancelled && task[keyError] == withdrawn
			})
		}
		post(node, http.StatusNoContent, pathClaim, map[string]any{keyCommands: []string{fwdCommand}}) // nothing is left
	}
}

// TestANewLeaderKeepsCancelRequests: the leader changes between the cancel and
// the end of the delivery. The new leader tells the worker, and ends the task the
// way the old one would have. What was cancelled while it waited stays so.
func TestANewLeaderKeepsCancelRequests(t *testing.T) {
	cluster := startUpgraded(t)
	old := cluster.leader()
	c := newFinishedClient(t, "").at(old)
	const (
		command, cancel  = "withdrawn", `{"reason":"` + withdrawn + `"}`
		done, cancelled  = string(domain.QueueStateCompleted), string(domain.QueueStateCancelled)
		stopped, waiting = "1 cancelled " + withdrawn, "waiting"
	)
	deliveries := map[string]struct{ how, body, state, log string }{
		"result":  {"result", `{"status":"CANCELLED"}`, cancelled, stopped},
		"done":    {"result", completedBody, done, "1 completed"},
		"nack":    {"nack", `{"reason":"busy"}`, cancelled, stopped},
		"defer":   {"defer", `{}`, cancelled, stopped},
		"abandon": {"abandon", "", cancelled, stopped},
		"expired": {"heartbeat", `{"extendSeconds":1}`, cancelled, stopped},
	}
	listed := map[string][]string{cancelled: {waiting}}
	for id, end := range deliveries {
		c.create(id, command, 5)
		c.claim(id, command, 300)
		c.end(id, "cancel", cancel)
		listed[end.state] = append(listed[end.state], id)
	}
	c.create(waiting, command, 5)
	c.end(waiting, "cancel", cancel)
	old.stop()

	c = c.at(cluster.leader())
	for id, end := range deliveries {
		if told := c.call(http.StatusOK, http.MethodPost, "/tasks/"+id+"/heartbeat", `{"extendSeconds":300}`, nil); !strings.Contains(told, `"cancelRequested":true`) {
			t.Errorf("%s: the new leader answers a heartbeat with %s, want the cancel request in it", id, told)
		}
		c.end(id, end.how, end.body)
	}
	wait.Until(t, wait.DefaultTimeout, "the lease to run out", func() bool { return c.task("expired").Status != domain.StatusInProgress })
	for state, ids := range listed {
		c.expectList(command, state, ids...)
	}
	for id, end := range deliveries {
		c.expectLog(id, end.log)
	}
	c.expectLog(waiting)
	c.call(http.StatusNoContent, http.MethodPost, "/tasks/claim", fmt.Sprintf(`{"commands":[%q]}`, command), nil)
}
