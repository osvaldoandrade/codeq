package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// ADR 0020 through the production router: finished tasks are listed, and a task
// tells how its last attempts ended.

// finishedClient drives one node as an administrator who also produces and
// works.
type finishedClient struct {
	t    *testing.T
	url  string
	http *http.Client
	// follows is set for a node of a cluster. It can lose the lead at any time,
	// and then it shows a write a moment after the client had its answer.
	follows bool
}

func newFinishedClient(t *testing.T, base string) finishedClient {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 4}}
	t.Cleanup(client.CloseIdleConnections)
	return finishedClient{t: t, url: base + "/v1/codeq", http: client}
}

// call sends one request and decodes a successful answer into out. Like any
// client of a cluster it repeats a request that no leader took: nothing was
// written (docs/errors.md).
func (c finishedClient) call(want int, method, path, body string, out any) string {
	c.t.Helper()
	var status int
	var raw string
	wait.Until(c.t, 30*time.Second, "a leader for "+method+" "+path, func() bool { // a claim may wait for 20
		status, raw = c.send(method, path, body)
		return !strings.Contains(raw, `"error":"leader_unavailable"`)
	})
	if status != want {
		c.t.Fatalf("%s %s: %d %s, want %d", method, path, status, raw, want)
	}
	if out != nil {
		if err := json.Unmarshal([]byte(raw), out); err != nil {
			c.t.Fatalf("%s %s answered %s: %v", method, path, raw, err)
		}
	}
	return raw
}

func (c finishedClient) send(method, path, body string) (status int, answer string) {
	c.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, c.url+path, strings.NewReader(body))
	if err != nil {
		c.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer dev-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		c.t.Fatalf("%s %s: %d %s (%v)", method, path, resp.StatusCode, raw, err)
	}
	return resp.StatusCode, string(raw)
}

func (c finishedClient) create(id, command string, maxAttempts int) {
	c.t.Helper()
	c.call(http.StatusAccepted, http.MethodPost, "/tasks", fmt.Sprintf(`{"command":%q,"payload":{},"taskId":%q,"maxAttempts":%d}`, command, id, maxAttempts), nil)
}

// claim takes the task id. The worker gets it without the log of the attempts
// before.
func (c finishedClient) claim(id, command string, leaseSeconds int) {
	c.t.Helper()
	var task domain.Task
	raw := c.call(http.StatusOK, http.MethodPost, "/tasks/claim", fmt.Sprintf(`{"commands":[%q],"leaseSeconds":%d,"waitSeconds":20}`, command, leaseSeconds), &task)
	if task.ID != id || task.ClaimedAt == nil || strings.Contains(raw, "attemptLog") {
		c.t.Fatalf("claimed %s, want %s without its log", raw, id)
	}
}

func (c finishedClient) end(id, how, body string) {
	c.t.Helper()
	c.call(http.StatusOK, http.MethodPost, "/tasks/"+id+"/"+how, body, nil)
}

func (c finishedClient) task(id string) domain.Task {
	c.t.Helper()
	var task domain.Task
	c.call(http.StatusOK, http.MethodGet, "/tasks/"+id, "", &task)
	return task
}

// list follows the pages of a listing to the end. A filter is "<key>=<value>"
// of the metadata.
func (c finishedClient) list(command, state string, filters ...string) []*domain.Task {
	c.t.Helper()
	var tasks []*domain.Task
	for cursor, more := "", true; more; more = cursor != "" {
		q := url.Values{"state": {state}, "limit": {"2"}}
		for _, filter := range filters {
			key, value, _ := strings.Cut(filter, "=")
			q.Set("metadata."+key, value)
		}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		var page domain.TaskPage
		c.call(http.StatusOK, http.MethodGet, "/admin/queues/"+command+"/tasks?"+q.Encode(), "", &page)
		if len(page.Tasks) > 2 || page.NextCursor != "" && page.NextCursor == cursor {
			c.t.Fatalf("a page of %d tasks leads from %q to %q", len(page.Tasks), cursor, page.NextCursor)
		}
		tasks, cursor = append(tasks, page.Tasks...), page.NextCursor
	}
	return tasks
}

// idsInOrder returns the sorted IDs of tasks.
func idsInOrder(tasks []*domain.Task) []string {
	ids := make([]string, len(tasks))
	for i, task := range tasks {
		ids[i] = task.ID
	}
	slices.Sort(ids)
	return ids
}

// expect fails the test unless what a node shows equals want. A node that may
// not lead any more gets the time to catch up.
func (c finishedClient) expect(what string, want []string, shown func() []string) {
	c.t.Helper()
	var got []string
	equal := func() bool {
		got = shown()
		return slices.Equal(got, want)
	}
	if !equal() && (!c.follows || !wait.Poll(wait.DefaultTimeout, equal)) {
		c.t.Fatalf("%s is %q, want %q", what, got, want)
	}
}

// expectList compares a listing with the tasks it has to show, whatever their
// order, and checks that a listing of finished tasks begins with the last ones.
func (c finishedClient) expectList(command, state string, want ...string) {
	c.t.Helper()
	var tasks []*domain.Task
	slices.Sort(want)
	c.expect("state="+state+" of "+command, want, func() []string {
		tasks = c.list(command, state)
		return idsInOrder(tasks)
	})
	_, finished := domain.QueueState(state).FinishedStatus()
	for i := 1; finished && i < len(tasks); i++ {
		if tasks[i].FinishedAt.Unix() > tasks[i-1].FinishedAt.Unix() {
			c.t.Fatalf("state=%s lists %s of %s after %s of %s", state, tasks[i].ID, tasks[i].FinishedAt, tasks[i-1].ID, tasks[i-1].FinishedAt)
		}
	}
}

// expectLog compares the log of a task with "<n> <outcome> <error>" of each
// attempt, and checks who made them and when.
func (c finishedClient) expectLog(id string, want ...string) {
	c.t.Helper()
	var task domain.Task
	c.expect("the log of "+id, want, func() []string {
		task = c.task(id)
		var log []string
		for _, a := range task.AttemptLog {
			log = append(log, strings.TrimSpace(fmt.Sprintf("%d %s %s", a.N, a.Outcome, a.Error)))
		}
		return log
	})
	for i, a := range task.AttemptLog {
		if a.WorkerID != "worker-dev" || a.ClaimedAt == nil || a.EndedAt.Before(*a.ClaimedAt) || a.ClaimedAt.Before(task.CreatedAt) {
			c.t.Errorf("attempt %d of %s is %+v", i+1, id, a)
		}
	}
}

// finishedListings are the states that list finished tasks.
var finishedListings = []string{string(domain.QueueStateCompleted), string(domain.QueueStateFailed), string(domain.QueueStateCancelled)}

const (
	completedBody = `{"status":"COMPLETED","result":{"ok":true}}`
	failedBody    = `{"status":"FAILED","error":"the input has no rows"}`
)

func newFinishedServer(t *testing.T, numShards int) finishedClient {
	t.Helper()
	path := t.TempDir() + "/pebble"
	cfg := newTopicPebbleConfig(t, path)
	cfg.PersistenceConfig, _ = json.Marshal(map[string]any{topicPersistencePathKey: path, "numShards": numShards})
	app, err := NewApplication(cfg)
	if err != nil {
		t.Fatal(err)
	}
	SetupMappings(app)
	server := httptest.NewServer(openapi.Check(t, app.Engine))
	t.Cleanup(func() { server.Close(); _ = app.TracingShutdown(context.Background()) })
	return newFinishedClient(t, server.URL)
}

func TestFinishedTasksE2E(t *testing.T) {
	for _, shards := range []int{1, 3} {
		t.Run(fmt.Sprintf("%d shards", shards), func(t *testing.T) {
			c := newFinishedServer(t, shards)
			const command = "render"
			for _, state := range finishedListings {
				if raw := c.call(http.StatusOK, http.MethodGet, "/admin/queues/render/tasks?state="+state, "", nil); raw != `{"tasks":[]}` {
					t.Fatalf("an empty listing is %s", raw)
				}
			}

			c.create("retried", command, 5)
			c.claim("retried", command, 60)
			c.end("retried", "nack", `{"reason":"no disk"}`)
			c.claim("retried", command, 60)
			c.end("retried", "defer", `{"reason":"no free slot"}`)
			c.claim("retried", command, 60)
			c.end("retried", "abandon", `{}`)
			c.claim("retried", command, 60)
			if task := c.task("retried"); task.ClaimedAt == nil || task.FinishedAt != nil {
				t.Fatalf("a task in progress is %+v", task)
			}
			c.end("retried", "result", completedBody)
			c.expectLog("retried", "1 nack no disk", "2 deferred no free slot", "2 abandoned", "2 completed")
			if task := c.task("retried"); task.ClaimedAt != nil || task.FinishedAt == nil {
				t.Fatalf("a finished task is %+v", task)
			}

			done, failed := []string{"retried"}, []string{}
			for i := range 5 {
				id := fmt.Sprintf("task-%d", i)
				c.create(id, command, 1)
				c.claim(id, command, 60)
				switch i % 3 {
				case 0:
					c.end(id, "result", completedBody)
					done = append(done, id)
				case 1:
					c.end(id, "result", failedBody)
					failed = append(failed, id)
				case 2:
					c.end(id, "nack", `{"reason":"boom"}`)
					failed = append(failed, id)
				}
			}
			c.expectLog("task-1", "1 failed the input has no rows")
			c.expectLog("task-2", "1 nack boom")
			c.expectList(command, "completed", done...)
			c.expectList(command, "failed", failed...)
			c.expectList(command, string(domain.QueueStateCancelled))
			if got := idsInOrder(c.list(command, "dlq")); !slices.Equal(got, failed) {
				t.Fatalf("state=dlq lists %q and state=failed %q", got, failed)
			}

			// A requeued task is not failed any more and keeps its log.
			c.call(http.StatusOK, http.MethodPost, "/admin/tasks/task-1/requeue", "", nil)
			c.expectList(command, "failed", failed[1:]...)
			var batch struct{ Tasks []domain.Task }
			if raw := c.call(http.StatusOK, http.MethodPost, "/tasks/claim/batch", `{"commands":["render"],"count":2}`, &batch); len(batch.Tasks) != 1 || strings.Contains(raw, "attemptLog") {
				t.Fatalf("batch claim: %s", raw)
			}
			c.end("task-1", "result", completedBody)
			c.expectLog("task-1", "1 failed the input has no rows", "1 completed")
			c.expectList(command, "completed", append(done, "task-1")...)
			c.call(http.StatusNoContent, http.MethodDelete, "/admin/tasks/task-0", "", nil)
			c.expectList(command, "completed", "retried", "task-1", "task-3")

			for _, owner := range []string{"billing", "search", "billing"} {
				id := fmt.Sprintf("%s-%d", owner, len(c.list(command, "completed")))
				c.call(http.StatusAccepted, http.MethodPost, "/tasks", fmt.Sprintf(`{"command":%q,"payload":{},"taskId":%q,"metadata":{"owner":%q}}`, command, id, owner), nil)
				c.claim(id, command, 60)
				c.end(id, "result", completedBody)
			}
			if got := idsInOrder(c.list(command, "completed", "owner=billing")); !slices.Equal(got, []string{"billing-3", "billing-5"}) {
				t.Fatalf("the completed tasks of one owner are %q", got)
			}
			if got := c.list(command, "failed", "owner=billing"); len(got) != 0 {
				t.Fatalf("the failed tasks of one owner are %q, want none", idsInOrder(got))
			}

			c.call(http.StatusBadRequest, http.MethodGet, "/admin/queues/render/tasks?state=done", "", nil)
			c.call(http.StatusBadRequest, http.MethodGet, "/admin/queues/render/tasks?state=failed&cursor=bm9wZQ", "", nil)
		})
	}
}

// at returns the client for another node.
func (c finishedClient) at(n *versionNode) finishedClient {
	c.url, c.follows = n.server.URL+"/v1/codeq", true
	return c
}

// startUpgraded starts a cluster whose nodes all run this build, and waits until
// it uses everything that needs all of them to.
func startUpgraded(t *testing.T) *versionCluster {
	t.Helper()
	c := newVersionCluster(t)
	for _, i := range []int{1, 2, 0} { // the bootstrap node last: its peers listen already
		c.start(c.nodes[i], current, nil)
	}
	c.waitVersion(clusterversion.Build().Max)
	return c
}

// leader waits until a running node leads and accepts writes, and returns it.
func (c *versionCluster) leader() *versionNode {
	c.t.Helper()
	var leader *versionNode
	wait.Until(c.t, 20*time.Second, "a leader that accepts writes", func() bool {
		i := slices.IndexFunc(c.nodes, func(n *versionNode) bool { return n.app != nil && n.app.RaftGroups[0].IsLeader() })
		if i < 0 {
			return false
		}
		leader = c.nodes[i]
		status, _ := doJSON(c.t, context.Background(), http.MethodPost, leader.server.URL+pathTasks, fwdToken,
			map[string]any{keyCommand: fwdCommand, keyPayload: map[string]int{"n": 1}}, nil)
		return status == http.StatusAccepted
	})
	return leader
}

// The index and the log are replicated with the tasks: every node lists them,
// and the next leader goes on where the last one stopped.
func TestRaftFinishedTasksSurviveALeaderChange(t *testing.T) {
	parallelCluster(t)
	cluster := startUpgraded(t)
	leader := cluster.leader()
	c := newFinishedClient(t, "").at(leader)
	const command = "render"
	c.create("done", command, 5)
	c.claim("done", command, 60)
	c.end("done", "result", completedBody)
	c.create("lost", command, 5)
	c.claim("lost", command, 60)

	for _, node := range cluster.nodes {
		on := c.at(node)
		wait.Until(t, wait.DefaultTimeout, node.id+" to know both tasks", func() bool {
			return len(on.list(command, "completed")) == 1 && len(on.list(command, "inProgress")) == 1
		})
		on.expectList(command, "completed", "done")
		on.expectLog("done", "1 completed")
	}
	c.end("lost", "heartbeat", `{"extendSeconds":1}`) // the last one of its worker
	leader.stop()
	c = c.at(cluster.leader())
	c.claim("lost", command, 60) // waits until the lease has run out
	c.expectLog("lost", "1 lease_expired")
	c.end("lost", "result", completedBody)
	c.expectLog("lost", "1 lease_expired", "2 completed")
	c.expectList(command, "completed", "done", "lost")
}

// While a member of the cluster runs the release before, tasks are stored as it
// stores them, and the new states answer what the cluster waits for. Once that
// member is upgraded, the index and the log start by themselves.
func TestRaftFinishedTasksStartWithTheClusterVersion(t *testing.T) {
	if inOwnProcess(t) {
		return
	}
	cluster := newVersionCluster(t)
	last := cluster.nodes[2]
	cluster.start(cluster.nodes[1], current, nil)
	cluster.start(last, buildOnly, nil)
	cluster.start(cluster.nodes[0], current, nil)
	c := newFinishedClient(t, "").at(cluster.leader())
	const command, claim = "render", `{"commands":["render"]}`
	c.create("before", command, 1)
	raw := c.call(http.StatusOK, http.MethodPost, "/tasks/claim", claim, nil)
	c.end("before", "result", completedBody)
	raw += c.call(http.StatusOK, http.MethodGet, "/tasks/before", "", nil)
	c.create("across", command, 1)
	raw += c.call(http.StatusOK, http.MethodPost, "/tasks/claim", claim, nil)
	for _, field := range []string{"claimedAt", "finishedAt", "attemptLog"} {
		if strings.Contains(raw, field) {
			t.Errorf("the tasks have %s before every member knows it: %s", field, raw)
		}
	}
	for _, state := range finishedListings {
		raw := c.call(http.StatusServiceUnavailable, http.MethodGet, "/admin/queues/render/tasks?state="+state, "", nil)
		if !strings.Contains(raw, `"feature_unavailable"`) || !strings.Contains(raw, "finished-index needs cluster version 2 and the cluster is at 0") {
			t.Errorf("state=%s answers %s", state, raw)
		}
	}
	if tasks := c.list(command, "dlq"); len(tasks) != 0 {
		t.Errorf("state=dlq lists %q", idsInOrder(tasks))
	}

	cluster.restart(last, current, nil)
	cluster.waitVersion(clusterversion.Build().Max)
	c = c.at(cluster.leader())
	c.end("across", "result", completedBody)
	c.create("after", command, 1)
	c.claim("after", command, 60)
	c.end("after", "result", completedBody)
	for _, node := range cluster.nodes {
		on := c.at(node)
		wait.Until(t, wait.DefaultTimeout, node.id+" to know what finished since", func() bool { return len(on.list(command, "completed")) == 2 })
		on.expectList(command, "completed", "across", "after")
		on.expectLog("after", "1 completed")
		on.expectLog("before")
		// Its attempt began before the log did.
		if log := on.task("across").AttemptLog; len(log) != 1 || log[0].Outcome != domain.AttemptCompleted || log[0].ClaimedAt != nil {
			t.Errorf("%s: the log of the task that was in progress is %+v", node.id, log)
		}
	}
}
