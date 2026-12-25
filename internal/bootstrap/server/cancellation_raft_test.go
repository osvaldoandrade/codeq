package server

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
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
	const id, command = "unwanted", "UPGRADE_CANCEL"
	post := func(n *versionNode, path string, body map[string]any) (int, string) {
		t.Helper()
		return doJSON(t, context.Background(), http.MethodPost, n.server.URL+path, fwdToken, body, nil)
	}
	if status, raw := post(old, pathTasks, map[string]any{keyCommand: command, keyPayload: 1, fwdTaskID: id}); status != http.StatusAccepted {
		t.Fatalf("create: %d %s", status, raw)
	}
	if status, raw := post(old, pathCancel(id), nil); status != http.StatusNotFound {
		t.Fatalf("the previous release answers a cancel with %d %s; the test proves nothing", status, raw)
	}
	for _, n := range upgraded {
		status, raw := post(n, pathCancel(id), nil)
		if status != http.StatusServiceUnavailable || !strings.Contains(raw, `"error":"`+domain.ErrFeatureUnavailable.Code+`"`) ||
			!strings.Contains(raw, "cancellation needs cluster version 2 and the cluster is at 0") {
			t.Fatalf("cancel on %s next to the previous release: %d %s, want 503 and what it waits for", n.id, status, raw)
		}
	}
	claim := map[string]any{keyCommands: []string{command}, fwdLease: 300}
	if status, raw := post(old, pathClaim, claim); status != http.StatusOK || !strings.Contains(raw, id) || strings.Contains(raw, keyCancelRequestedAt) {
		t.Fatalf("claim of the task that nobody could cancel: %d %s", status, raw)
	}

	c.restart(old, current, nil)
	c.waitVersion(clusterversion.Build().Max)
	c.waitWrites()
	for _, n := range c.nodes {
		if status, raw := post(n, pathCancel(id), nil); status != http.StatusOK || !strings.Contains(raw, keyCancelRequestedAt) {
			t.Fatalf("cancel on %s after the upgrade: %d %s", n.id, status, raw)
		}
	}
}

// TestACancelThroughAnyNode: with several Raft groups each node leads some tasks
// and lags behind on the others. A producer that cancels a task it has just
// created, on whatever node, reaches the leader of that task, and so does the
// worker that hears of the request and stops.
func TestACancelThroughAnyNode(t *testing.T) {
	c := startForwardCluster(t, fwdOptions{shards: 6, httpPeers: true, base: staticForwardConfig})
	c.waitClusterVersion(clusterversion.Build().Max)
	// The first node leads every group, and a request for any task goes there
	// before it is looked at. The two others share the groups.
	live := c.stopLeaderOfAll(c.waitLeaderOfAll(15 * time.Second))

	reason := map[string]any{keyReason: withdrawn}
	claim := func(id string) {
		t.Helper()
		// A node hands out the tasks of the groups it leads.
		for _, node := range live {
			if r := c.claim(node, fwdToken, 0); r.status == http.StatusOK && r.body[keyID] == id {
				return
			}
		}
		t.Fatalf("no node hands out task %s", id)
	}
	var ended []string
	for i := range 24 {
		here, there := live[i%2], live[(i+1)%2]
		// With an ID of its own the create goes to one group, whichever node
		// it is sent to.
		id := fmt.Sprintf("through-any-node-%d", i)
		r := c.call(here, http.MethodPost, pathTasks, fwdToken, map[string]any{keyCommand: fwdCommand, keyPayload: 1, fwdTaskID: id}, nil)
		c.expect(r, http.StatusAccepted, "", "create")
		ended = append(ended, id)
		if i%4 < 2 {
			r = c.call(there, http.MethodPost, pathCancel(id), fwdToken, reason, nil)
			if c.expect(r, http.StatusOK, "", "cancel of a waiting task"); r.body[keyStatus] != statusCancelled {
				t.Fatalf("cancel of a waiting task: %s", r.raw)
			}
			continue
		}
		claim(id)
		r = c.call(there, http.MethodPost, pathCancel(id), fwdToken, reason, nil)
		if c.expect(r, http.StatusOK, "", "cancel of a task in progress"); r.body[keyStatus] != statusInProgress {
			t.Fatalf("cancel of a task in progress: %s", r.raw)
		}
		r = c.call(here, http.MethodPost, pathTasks+"/"+id+"/heartbeat", fwdToken, map[string]any{fwdExtend: 60}, nil)
		if c.expect(r, http.StatusOK, "", "heartbeat"); r.body[keyCancelRequested] != true {
			t.Fatalf("the heartbeat says %s, want the cancel request", r.raw)
		}
		r = c.call(there, http.MethodPost, pathTasks+"/"+id+"/result", fwdToken, map[string]any{keyStatus: statusCancelled}, nil)
		c.expect(r, http.StatusOK, "", "CANCELLED result")
	}
	for _, node := range live {
		for _, id := range ended {
			wait.Until(t, wait.DefaultTimeout, c.nodes[node].id+" to show "+id+" cancelled", func() bool {
				task := c.call(node, http.MethodGet, pathTasks+"/"+id, fwdToken, nil, nil).body
				return task[keyStatus] == statusCancelled && task[keyError] == withdrawn
			})
		}
		if r := c.claim(node, fwdToken, 0); r.status != http.StatusNoContent {
			t.Fatalf("claim after the end: %d %s", r.status, r.raw)
		}
	}
}

// TestANewLeaderKeepsCancelRequests: the leader changes between the cancel and
// the end of the delivery. The new leader tells the worker, and ends the task the
// way the old one would have. What was cancelled while it waited stays so.
func TestANewLeaderKeepsCancelRequests(t *testing.T) {
	cluster := startUpgraded(t)
	old := cluster.leader()
	c := newFinishedClient(t, old.server.URL)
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
