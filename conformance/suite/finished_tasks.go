package suite

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// FinishedClient drives one node as an administrator who also produces and
// works.
type FinishedClient struct {
	T    *testing.T
	URL  string
	HTTP *http.Client
	// follows is set for a node of a cluster. It can lose the lead at any time,
	// and then it shows a write a moment after the client had its answer.
	Follows bool
}

// NewFinishedClient returns a client of the server at a URL.
func NewFinishedClient(t *testing.T, base string) FinishedClient {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 4}, Timeout: node.RequestTimeout}
	t.Cleanup(client.CloseIdleConnections)
	return FinishedClient{T: t, URL: base + "/v1/codeq", HTTP: client}
}

// Call sends one request and decodes a successful answer into out. Like any
// client of a cluster it repeats a request that no leader took: nothing was
// written (docs/errors.md).
func (c FinishedClient) Call(want int, method, path, body string, out any) string {
	c.T.Helper()
	var status int
	var raw string
	wait.Until(c.T, 30*time.Second, "a leader for "+method+" "+path, func() bool { // a claim may wait for 20
		status, raw = c.Send(method, path, body)
		return !strings.Contains(raw, `"error":"leader_unavailable"`)
	})
	if status != want {
		c.T.Fatalf("%s %s: %d %s, want %d", method, path, status, raw, want)
	}
	if out != nil {
		if err := json.Unmarshal([]byte(raw), out); err != nil {
			c.T.Fatalf("%s %s answered %s: %v", method, path, raw, err)
		}
	}
	return raw
}

// Send sends a request and returns whatever comes back.
func (c FinishedClient) Send(method, path, body string) (status int, answer string) {
	c.T.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, c.URL+path, strings.NewReader(body))
	if err != nil {
		c.T.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer dev-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		c.T.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		c.T.Fatalf("%s %s: %d %s (%v)", method, path, resp.StatusCode, raw, err)
	}
	return resp.StatusCode, string(raw)
}

// Create creates a task with an ID of its own choice.
func (c FinishedClient) Create(id, command string, maxAttempts int) {
	c.T.Helper()
	c.Call(http.StatusAccepted, http.MethodPost, "/tasks", fmt.Sprintf(`{"command":%q,"payload":{},"taskId":%q,"maxAttempts":%d}`, command, id, maxAttempts), nil)
}

// Claim takes the task id. The worker gets it without the log of the attempts
// before.
func (c FinishedClient) Claim(id, command string, leaseSeconds int) {
	c.T.Helper()
	var task domain.Task
	raw := c.Call(http.StatusOK, http.MethodPost, "/tasks/claim", fmt.Sprintf(`{"commands":[%q],"leaseSeconds":%d,"waitSeconds":20}`, command, leaseSeconds), &task)
	if task.ID != id || task.ClaimedAt == nil || strings.Contains(raw, "attemptLog") {
		c.T.Fatalf("claimed %s, want %s without its log", raw, id)
	}
}

// End lets the worker end a task: how is the last part of the route.
func (c FinishedClient) End(id, how, body string) {
	c.T.Helper()
	c.Call(http.StatusOK, http.MethodPost, "/tasks/"+id+"/"+how, body, nil)
}

// Task reads a task.
func (c FinishedClient) Task(id string) domain.Task {
	c.T.Helper()
	var task domain.Task
	c.Call(http.StatusOK, http.MethodGet, "/tasks/"+id, "", &task)
	return task
}

// List follows the pages of a listing to the end. A filter is "<key>=<value>"
// of the metadata.
func (c FinishedClient) List(command, state string, filters ...string) []*domain.Task {
	c.T.Helper()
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
		c.Call(http.StatusOK, http.MethodGet, "/admin/queues/"+command+"/tasks?"+q.Encode(), "", &page)
		if len(page.Tasks) > 2 || page.NextCursor != "" && page.NextCursor == cursor {
			c.T.Fatalf("a page of %d tasks leads from %q to %q", len(page.Tasks), cursor, page.NextCursor)
		}
		tasks, cursor = append(tasks, page.Tasks...), page.NextCursor
	}
	return tasks
}

// IDsInOrder returns the sorted IDs of tasks.
func IDsInOrder(tasks []*domain.Task) []string {
	ids := make([]string, len(tasks))
	for i, task := range tasks {
		ids[i] = task.ID
	}
	slices.Sort(ids)
	return ids
}

// Expect fails the test unless what a node shows equals want. A node that may
// not lead any more gets the time to catch up.
func (c FinishedClient) Expect(what string, want []string, shown func() []string) {
	c.T.Helper()
	var got []string
	equal := func() bool {
		got = shown()
		return slices.Equal(got, want)
	}
	if !equal() && (!c.Follows || !wait.Poll(wait.DefaultTimeout, equal)) {
		c.T.Fatalf("%s is %q, want %q", what, got, want)
	}
}

// ExpectList compares a listing with the tasks it has to show, whatever their
// order, and checks that a listing of finished tasks begins with the last ones.
func (c FinishedClient) ExpectList(command, state string, want ...string) {
	c.T.Helper()
	var tasks []*domain.Task
	slices.Sort(want)
	c.Expect("state="+state+" of "+command, want, func() []string {
		tasks = c.List(command, state)
		return IDsInOrder(tasks)
	})
	_, finished := domain.QueueState(state).FinishedStatus()
	for i := 1; finished && i < len(tasks); i++ {
		if tasks[i].FinishedAt.Unix() > tasks[i-1].FinishedAt.Unix() {
			c.T.Fatalf("state=%s lists %s of %s after %s of %s", state, tasks[i].ID, tasks[i].FinishedAt, tasks[i-1].ID, tasks[i-1].FinishedAt)
		}
	}
}

// ExpectLog compares the log of a task with "<n> <outcome> <error>" of each
// attempt, and checks who made them and when.
func (c FinishedClient) ExpectLog(id string, want ...string) {
	c.T.Helper()
	var task domain.Task
	c.Expect("the log of "+id, want, func() []string {
		task = c.Task(id)
		log := make([]string, 0, len(task.AttemptLog))
		for _, a := range task.AttemptLog {
			log = append(log, strings.TrimSpace(fmt.Sprintf("%d %s %s", a.N, a.Outcome, a.Error)))
		}
		return log
	})
	for i, a := range task.AttemptLog {
		if a.WorkerID != "worker-dev" || a.ClaimedAt == nil || a.EndedAt.Before(*a.ClaimedAt) || a.ClaimedAt.Before(task.CreatedAt) {
			c.T.Errorf("attempt %d of %s is %+v", i+1, id, a)
		}
	}
}

// FinishedListings are the states that list finished tasks.
var FinishedListings = []string{string(domain.QueueStateCompleted), string(domain.QueueStateFailed), string(domain.QueueStateCancelled)}

// At returns the client for another node.
func (c FinishedClient) At(n *Member) FinishedClient {
	c.URL, c.Follows = n.URL()+"/v1/codeq", true
	return c
}

// StartUpgraded starts a cluster whose nodes all run this build, and waits until
// it uses everything that needs all of them to.
func StartUpgraded(t *testing.T) *Cluster {
	t.Helper()
	c := NewCluster(t)
	for _, i := range []int{1, 2, 0} { // the bootstrap node last: its peers listen already
		c.Start(c.Nodes[i], nil)
	}
	c.WaitFormed()
	return c
}
