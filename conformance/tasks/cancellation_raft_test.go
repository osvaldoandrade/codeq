package tasks

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// TestACancelThroughAnyNode: with several Raft groups each node leads some tasks
// and lags behind on the others. A producer that cancels a task it has just
// created, on whatever node, reaches the leader of that task, and so does the
// worker that hears of the request and stops.
func TestACancelThroughAnyNode(t *testing.T) {
	node.Parallel(t)
	c := suite.StartTrio(t, suite.TrioOptions{Shards: 6, HTTPPeers: true, Base: suite.OneToken})
	c.WaitFormed()
	// The first node leads every group, and a request for any task goes there
	// before it is looked at. The two others share the groups.
	live, _ := c.StopLeaderOfAll(c.WaitLeaderOfAll(20 * time.Second))

	// post repeats a request that no leader took: nothing was written.
	post := func(node, want int, path string, body map[string]any) suite.FwdResp {
		t.Helper()
		var r suite.FwdResp
		wait.Until(t, 20*time.Second, "a leader for "+path, func() bool {
			r = c.Call(node, http.MethodPost, path, "dev-token", body, nil)
			return r.Body["error"] != "leader_unavailable"
		})
		c.Expect(r, want, "", path)
		return r
	}
	reason := map[string]any{"reason": "the user closed the export"}
	claim := func(id string) {
		t.Helper()
		// A node hands out the tasks of the groups it leads.
		wait.Until(t, wait.DefaultTimeout, "a node to hand out "+id, func() bool {
			return slices.ContainsFunc(live, func(node int) bool {
				r := c.Claim(node, "dev-token", 0)
				if r.Status == http.StatusOK && r.Body["id"] != id {
					t.Fatalf("%s hands out %s, want %s", c.Nodes[node].ID, r.Raw, id)
				}
				return r.Status == http.StatusOK
			})
		})
	}
	var ended []string
	for i := range 24 {
		here, there := live[i%2], live[(i+1)%2]
		// With an ID of its own the create goes to one group, whichever node
		// it is sent to.
		id := fmt.Sprintf("through-any-node-%d", i)
		post(here, http.StatusAccepted, "/v1/codeq/tasks", map[string]any{"command": "GENERATE_MASTER", "payload": 1, "taskId": id})
		ended = append(ended, id)
		if i%4 < 2 {
			if r := post(there, http.StatusOK, suite.PathCancel(id), reason); r.Body["status"] != "CANCELLED" {
				t.Fatalf("cancel of a waiting task: %s", r.Raw)
			}
			continue
		}
		claim(id)
		if r := post(there, http.StatusOK, suite.PathCancel(id), reason); r.Body["status"] != "IN_PROGRESS" {
			t.Fatalf("cancel of a task in progress: %s", r.Raw)
		}
		if r := post(here, http.StatusOK, "/v1/codeq/tasks/"+id+"/heartbeat", map[string]any{"extendSeconds": 60}); r.Body[keyCancelRequested] != true {
			t.Fatalf("the heartbeat says %s, want the cancel request", r.Raw)
		}
		post(there, http.StatusOK, "/v1/codeq/tasks/"+id+"/result", map[string]any{"status": "CANCELLED"})
	}
	for _, node := range live {
		for _, id := range ended {
			wait.Until(t, wait.DefaultTimeout, c.Nodes[node].ID+" to show "+id+" cancelled", func() bool {
				task := c.Call(node, http.MethodGet, "/v1/codeq/tasks/"+id, "dev-token", nil, nil).Body
				return task["status"] == "CANCELLED" && task["error"] == "the user closed the export"
			})
		}
		post(node, http.StatusNoContent, "/v1/codeq/tasks/claim", map[string]any{"commands": []string{"GENERATE_MASTER"}}) // nothing is left
	}
}

// TestANewLeaderKeepsCancelRequests: the leader changes between the cancel and
// the end of the delivery. The new leader tells the worker, and ends the task the
// way the old one would have. What was cancelled while it waited stays so.
func TestANewLeaderKeepsCancelRequests(t *testing.T) {
	node.Parallel(t)
	cluster := suite.StartUpgraded(t)
	old := cluster.WritableLeader()
	c := suite.NewFinishedClient(t, "").At(old)
	const (
		command, cancel  = "withdrawn", `{"reason":"` + "the user closed the export" + `"}`
		done, cancelled  = string(domain.QueueStateCompleted), string(domain.QueueStateCancelled)
		stopped, waiting = "1 cancelled the user closed the export", "waiting"
	)
	deliveries := map[string]struct{ how, body, state, log string }{
		"result":  {"result", `{"status":"CANCELLED"}`, cancelled, stopped},
		"done":    {"result", "{\"status\":\"COMPLETED\",\"result\":{\"ok\":true}}", done, "1 completed"},
		"nack":    {"nack", `{"reason":"busy"}`, cancelled, "1 cancelled busy"},
		"defer":   {"defer", `{}`, cancelled, stopped},
		"abandon": {"abandon", "", cancelled, stopped},
		"expired": {"heartbeat", `{"extendSeconds":1}`, cancelled, stopped},
	}
	listed := map[string][]string{cancelled: {waiting}}
	for id, end := range deliveries {
		c.Create(id, command, 5)
		c.Claim(id, command, 300)
		c.End(id, "cancel", cancel)
		listed[end.state] = append(listed[end.state], id)
	}
	c.Create(waiting, command, 5)
	c.End(waiting, "cancel", cancel)
	old.Stop()

	c = c.At(cluster.WritableLeader())
	for id, end := range deliveries {
		if told := c.Call(http.StatusOK, http.MethodPost, "/tasks/"+id+"/heartbeat", `{"extendSeconds":300}`, nil); !strings.Contains(told, `"cancelRequested":true`) {
			t.Errorf("%s: the new leader answers a heartbeat with %s, want the cancel request in it", id, told)
		}
		c.End(id, end.how, end.body)
	}
	wait.Until(t, wait.DefaultTimeout, "the lease to run out", func() bool { return c.Task("expired").Status != domain.StatusInProgress })
	for state, ids := range listed {
		c.ExpectList(command, state, ids...)
	}
	for id, end := range deliveries {
		c.ExpectLog(id, end.log)
	}
	c.ExpectLog(waiting)
	c.Call(http.StatusNoContent, http.MethodPost, "/tasks/claim", fmt.Sprintf(`{"commands":[%q]}`, command), nil)
}
