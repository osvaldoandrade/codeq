package tasks

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func newFinishedServer(t *testing.T, numShards int) suite.FinishedClient {
	t.Helper()
	path := t.TempDir() + "/pebble"
	cfg := node.Basic(path)
	cfg.PersistenceConfig, _ = json.Marshal(map[string]any{"path": path, "numShards": numShards})
	server := suite.StartWith(t, cfg)
	return suite.NewFinishedClient(t, server.URL())
}

func TestFinishedTasksE2E(t *testing.T) {
	t.Parallel()
	for _, shards := range []int{1, 3} {
		t.Run(fmt.Sprintf("%d shards", shards), func(t *testing.T) {
			c := newFinishedServer(t, shards)
			const command = "render"
			for _, state := range suite.FinishedListings {
				if raw := c.Call(http.StatusOK, http.MethodGet, "/admin/queues/render/tasks?state="+state, "", nil); raw != `{"tasks":[]}` {
					t.Fatalf("an empty listing is %s", raw)
				}
			}

			c.Create("retried", command, 5)
			c.Claim("retried", command, 60)
			c.End("retried", "nack", `{"reason":"no disk"}`)
			c.Claim("retried", command, 60)
			c.End("retried", "defer", `{"reason":"no free slot"}`)
			c.Claim("retried", command, 60)
			c.End("retried", "abandon", `{}`)
			c.Claim("retried", command, 60)
			if task := c.Task("retried"); task.ClaimedAt == nil || task.FinishedAt != nil {
				t.Fatalf("a task in progress is %+v", task)
			}
			c.End("retried", "result", "{\"status\":\"COMPLETED\",\"result\":{\"ok\":true}}")
			c.ExpectLog("retried", "1 nack no disk", "2 deferred no free slot", "2 abandoned", "2 completed")
			if task := c.Task("retried"); task.ClaimedAt != nil || task.FinishedAt == nil {
				t.Fatalf("a finished task is %+v", task)
			}

			done, failed := []string{"retried"}, []string{}
			for i := range 5 {
				id := fmt.Sprintf("task-%d", i)
				c.Create(id, command, 1)
				c.Claim(id, command, 60)
				switch i % 3 {
				case 0:
					c.End(id, "result", "{\"status\":\"COMPLETED\",\"result\":{\"ok\":true}}")
					done = append(done, id)
				case 1:
					c.End(id, "result", "{\"status\":\"FAILED\",\"error\":\"the input has no rows\"}")
					failed = append(failed, id)
				case 2:
					c.End(id, "nack", `{"reason":"boom"}`)
					failed = append(failed, id)
				}
			}
			c.ExpectLog("task-1", "1 failed the input has no rows")
			c.ExpectLog("task-2", "1 nack boom")
			c.ExpectList(command, "completed", done...)
			c.ExpectList(command, "failed", failed...)
			c.ExpectList(command, string(domain.QueueStateCancelled))
			if got := suite.IDsInOrder(c.List(command, "dlq")); !slices.Equal(got, failed) {
				t.Fatalf("state=dlq lists %q and state=failed %q", got, failed)
			}

			// A requeued task is not failed any more and keeps its log.
			c.Call(http.StatusOK, http.MethodPost, "/admin/tasks/task-1/requeue", "", nil)
			c.ExpectList(command, "failed", failed[1:]...)
			var batch struct{ Tasks []domain.Task }
			if raw := c.Call(http.StatusOK, http.MethodPost, "/tasks/claim/batch", `{"commands":["render"],"count":2}`, &batch); len(batch.Tasks) != 1 || strings.Contains(raw, "attemptLog") {
				t.Fatalf("batch claim: %s", raw)
			}
			c.End("task-1", "result", "{\"status\":\"COMPLETED\",\"result\":{\"ok\":true}}")
			c.ExpectLog("task-1", "1 failed the input has no rows", "1 completed")
			c.ExpectList(command, "completed", append(done, "task-1")...)
			c.Call(http.StatusNoContent, http.MethodDelete, "/admin/tasks/task-0", "", nil)
			c.ExpectList(command, "completed", "retried", "task-1", "task-3")

			for _, owner := range []string{"billing", "search", "billing"} {
				id := fmt.Sprintf("%s-%d", owner, len(c.List(command, "completed")))
				c.Call(http.StatusAccepted, http.MethodPost, "/tasks", fmt.Sprintf(`{"command":%q,"payload":{},"taskId":%q,"metadata":{"owner":%q}}`, command, id, owner), nil)
				c.Claim(id, command, 60)
				c.End(id, "result", "{\"status\":\"COMPLETED\",\"result\":{\"ok\":true}}")
			}
			if got := suite.IDsInOrder(c.List(command, "completed", "owner=billing")); !slices.Equal(got, []string{"billing-3", "billing-5"}) {
				t.Fatalf("the completed tasks of one owner are %q", got)
			}
			if got := c.List(command, "failed", "owner=billing"); len(got) != 0 {
				t.Fatalf("the failed tasks of one owner are %q, want none", suite.IDsInOrder(got))
			}

			c.Call(http.StatusBadRequest, http.MethodGet, "/admin/queues/render/tasks?state=done", "", nil)
			c.Call(http.StatusBadRequest, http.MethodGet, "/admin/queues/render/tasks?state=failed&cursor=bm9wZQ", "", nil)
		})
	}
}

// The index and the log are replicated with the tasks: every node lists them,
// and the next leader goes on where the last one stopped.
func TestRaftFinishedTasksSurviveALeaderChange(t *testing.T) {
	node.Parallel(t)
	cluster := suite.StartUpgraded(t)
	leader := cluster.WritableLeader()
	c := suite.NewFinishedClient(t, "").At(leader)
	const command = "render"
	c.Create("done", command, 5)
	c.Claim("done", command, 60)
	c.End("done", "result", "{\"status\":\"COMPLETED\",\"result\":{\"ok\":true}}")
	c.Create("lost", command, 5)
	c.Claim("lost", command, 60)

	for _, node := range cluster.Nodes {
		on := c.At(node)
		wait.Until(t, wait.DefaultTimeout, node.ID+" to know both tasks", func() bool {
			return len(on.List(command, "completed")) == 1 && len(on.List(command, "inProgress")) == 1
		})
		on.ExpectList(command, "completed", "done")
		on.ExpectLog("done", "1 completed")
	}
	c.End("lost", "heartbeat", `{"extendSeconds":1}`) // the last one of its worker
	leader.Stop()
	c = c.At(cluster.WritableLeader())
	c.Claim("lost", command, 60) // waits until the lease has run out
	c.ExpectLog("lost", "1 lease_expired")
	c.End("lost", "result", "{\"status\":\"COMPLETED\",\"result\":{\"ok\":true}}")
	c.ExpectLog("lost", "1 lease_expired", "2 completed")
	c.ExpectList(command, "completed", "done", "lost")
}
