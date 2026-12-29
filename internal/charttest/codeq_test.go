//go:build helm

package charttest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	producerToken = "producer"
	workerToken   = "worker"
	command       = "RENDER"

	// The settings of the two tokens, which the tests give to the old chart as
	// variables and to the new one as values.
	producerAuth = `{"token":"producer","subject":"producer","raw":{"role":"ADMIN","tenantId":"acme"}}`
	workerAuth   = `{"token":"worker","subject":"worker","raw":{"tenantId":"acme"},"eventTypes":["*"],"scopes":["codeq:claim","codeq:heartbeat","codeq:abandon","codeq:nack","codeq:result"]}`

	// acknowledgedWithin bounds how long a producer repeats a request, and
	// finishedWithin how long the worker may take until it has finished its next task.
	// That is longer than a lease: a task comes again when the answer to its claim got lost.
	acknowledgedWithin = time.Minute
	finishedWithin     = 3 * time.Minute

	// pausedAtMost bounds how long a worker may go without a task while there are
	// some. A node that stops hands its shards over within a second, and an election
	// takes a few.
	pausedAtMost = 30 * time.Second
)

// codeq is a client of a server, or of whichever one a Service picks: a
// producer and a worker of one tenant.
type codeq struct {
	url     string
	http    http.Client
	pod     string // the name of the server, unless a Service picks one
	command string // of its tasks, and so the queue
}

func newCodeQ(address string) *codeq {
	return &codeq{url: "http://" + address, http: http.Client{Timeout: 10 * time.Second}, command: command}
}

// queue returns a client of the same server for the tasks with another command.
func (c *codeq) queue(command string) *codeq {
	other := *c
	other.command = command
	return &other
}

// connectingAgain returns a client of the same Service that opens a connection for
// every request, so that each one goes to a node that the Service picks.
func (c *codeq) connectingAgain() *codeq {
	other := *c
	other.http.Transport = &http.Transport{DisableKeepAlives: true}
	return &other
}

// call sends a request and decodes the answer into answer, if there is one. Any
// status but 2xx is an error.
func (c *codeq) call(method, path, token string, body, answer any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	request, err := http.NewRequest(method, c.url+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	response, err := c.http.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	text, err := io.ReadAll(response.Body)
	switch {
	case err != nil:
		return err
	case response.StatusCode/100 != 2:
		return fmt.Errorf("%s %s: status %d: %s", method, path, response.StatusCode, text)
	case len(text) == 0 || answer == nil:
		return nil
	}
	return json.Unmarshal(text, answer)
}

// create creates a task and returns its ID. Like any producer it repeats the
// request, under the same idempotency key, until a server acknowledges it. failures
// has the answers before that.
func (c *codeq) create(key string) (id string, failures []error, err error) {
	var task struct {
		ID string `json:"id"`
	}
	acknowledged := wait.Poll(acknowledgedWithin, func() bool {
		err := c.call(http.MethodPost, "/v1/codeq/tasks", producerToken,
			map[string]any{"command": c.command, "payload": map[string]string{"key": key}, "idempotencyKey": key}, &task)
		if err != nil {
			failures = append(failures, err)
		}
		return err == nil
	})
	if !acknowledged {
		return "", failures, fmt.Errorf("%s was not acknowledged within %s: %w", key, acknowledgedWithin, failures[len(failures)-1])
	}
	return task.ID, failures, nil
}

// createSome creates tasks, one after the other, and returns their IDs.
func (c *codeq) createSome(t *testing.T, name string, count int) []string {
	t.Helper()
	ids := make([]string, count)
	for i := range ids {
		var err error
		if ids[i], _, err = c.create(fmt.Sprintf("%s-%d", name, i)); err != nil {
			t.Fatal(err)
		}
	}
	return ids
}

// load is a producer that goes on creating tasks.
type load struct {
	name    string
	stop    chan struct{}
	stopped chan struct{}
	// ids are the tasks that were acknowledged, and slowest is the longest time
	// one of them took.
	ids     []string
	slowest time.Duration
	// again is how many of them failed at the first request, and twice says what
	// happened to those that failed at the second one too.
	again int
	twice []string
	err   error
}

// startLoad creates about ten tasks a second until finish is called.
func (c *codeq) startLoad(name string) *load {
	l := &load{name: name, stop: make(chan struct{}), stopped: make(chan struct{})}
	go func() {
		defer close(l.stopped)
		pace := time.NewTicker(100 * time.Millisecond)
		defer pace.Stop()
		for n := 0; ; n++ {
			started := time.Now()
			key := fmt.Sprintf("%s-%d", name, n)
			id, failures, err := c.create(key)
			if err != nil {
				l.err = err
				return
			}
			l.ids, l.slowest = append(l.ids, id), max(l.slowest, time.Since(started))
			if len(failures) > 0 {
				l.again++
			}
			if len(failures) > 1 {
				l.twice = append(l.twice, fmt.Sprintf("%s failed %d times, first with %q and then with %q", key, len(failures), failures[0], failures[1]))
			}
			select {
			case <-l.stop:
				return
			case <-pace.C:
			}
		}
	}()
	return l
}

// finish stops the producer and returns the tasks that were acknowledged.
func (l *load) finish(t *testing.T) []string {
	t.Helper()
	close(l.stop)
	<-l.stopped
	if l.err != nil {
		t.Fatal(l.err)
	}
	t.Logf("%s: %d tasks were acknowledged, the slowest one after %s; %d failed at first, and %d of them twice\n%s",
		l.name, len(l.ids), l.slowest.Round(time.Millisecond), l.again, len(l.twice), strings.Join(l.twice, "\n"))
	return l.ids
}

// expectNoneTwice requires that whoever repeated a request had to do it once. A node
// that stops hands its work over, and it goes on answering until nobody asks it any more.
func (l *load) expectNoneTwice(t *testing.T) {
	t.Helper()
	if len(l.twice) > 0 {
		t.Errorf("%s: %d creates failed twice while the nodes were replaced, want none", l.name, len(l.twice))
	}
}

// complete is a worker: it claims and finishes tasks until all of ids are done. It
// asks one server. In a cluster that has the tasks of every shard, because one node
// leads them all.
func complete(t *testing.T, ids []string, server *codeq) {
	t.Helper()
	open := make(map[string]bool, len(ids))
	for _, id := range ids {
		open[id] = true
	}
	for len(open) > 0 {
		var finished string
		var last error
		if !wait.Poll(finishedWithin, func() bool { finished, last = server.finishOne(); return finished != "" }) {
			t.Fatalf("%d of %d tasks are left, and the worker has finished none for %s (last answer: %v). The server has %s",
				len(open), len(ids), finishedWithin, last, server.states(open))
		}
		delete(open, finished)
	}
}

// finishOne claims a task and finishes it. It returns the ID of the task, or none when
// there is nothing to claim.
func (c *codeq) finishOne() (id string, err error) {
	var task struct {
		ID string `json:"id"`
	}
	if err := c.call(http.MethodPost, "/v1/codeq/tasks/claim", workerToken,
		map[string]any{"commands": []string{c.command}, "leaseSeconds": 60}, &task); err != nil || task.ID == "" {
		return "", err
	}
	// The server can have a result whose answer got lost, and then nobody gets the task
	// again. So the worker repeats it, and is refused if the first one was stored.
	if !wait.Poll(acknowledgedWithin, func() bool {
		err = c.call(http.MethodPost, "/v1/codeq/tasks/"+task.ID+"/result", workerToken,
			map[string]any{"status": "COMPLETED", "result": map[string]bool{"ok": true}}, nil)
		return err == nil || strings.Contains(err.Error(), domain.ErrTaskNotInProgress.Code)
	}) {
		return "", err
	}
	return task.ID, nil
}

// worker is a worker that goes on until finish is called.
type worker struct {
	stop    chan struct{}
	stopped chan struct{}
	// finished counts its tasks, and pause is the longest time that it took to the next
	// one.
	finished int
	pause    time.Duration
}

// startWorker claims and finishes tasks, one after the other.
func (c *codeq) startWorker() *worker {
	w := &worker{stop: make(chan struct{}), stopped: make(chan struct{})}
	go func() {
		defer close(w.stopped)
		pace := time.NewTicker(20 * time.Millisecond)
		defer pace.Stop()
		for last := time.Now(); ; {
			// No task and no answer are the same to a worker: it asks again.
			if id, _ := c.finishOne(); id != "" {
				w.finished++
				w.pause, last = max(w.pause, time.Since(last)), time.Now()
			}
			select {
			case <-w.stop:
				return
			case <-pace.C:
			}
		}
	}()
	return w
}

// finish stops the worker and requires that it went on all the time.
func (w *worker) finish(t *testing.T) {
	t.Helper()
	close(w.stop)
	<-w.stopped
	t.Logf("a worker has finished %d tasks, with a pause of %s at most", w.finished, w.pause.Round(time.Millisecond))
	if w.finished == 0 || w.pause > pausedAtMost {
		t.Errorf("a worker has finished %d tasks and waited %s for one of them, want some and %s at most", w.finished, w.pause, pausedAtMost)
	}
}

// expectVersion waits until the server reports a release, and a cluster that is at the
// highest version which that release knows. A cluster gets there within seconds, once
// all its nodes run the release.
func (c *codeq) expectVersion(t *testing.T, version string) {
	t.Helper()
	var reported struct {
		Version string `json:"version"`
		Highest int    `json:"maxClusterVersion"`
		Cluster int    `json:"clusterVersion"`
	}
	var err error
	if !wait.Poll(readyTimeout, func() bool {
		err = c.call(http.MethodGet, "/version", "", nil, &reported)
		return err == nil && reported.Version == version && reported.Cluster == reported.Highest
	}) {
		t.Fatalf("%s reports %+v, %v; want the version %s and a cluster at its highest version", c.pod, reported, err, version)
	}
	t.Logf("%s runs %s in a cluster at version %d", c.pod, version, reported.Cluster)
}

// state returns the state in which the server has a task.
func (c *codeq) state(id string) (string, error) {
	var task struct {
		Status string `json:"status"`
	}
	err := c.call(http.MethodGet, "/v1/codeq/tasks/"+id, producerToken, nil, &task)
	return task.Status, err
}

// states says in which state the server has some of the tasks.
func (c *codeq) states(ids map[string]bool) string {
	var said []string
	for id := range ids {
		if len(said) == 10 {
			return strings.Join(append(said, "and more"), ", ")
		}
		state, err := c.state(id)
		said = append(said, fmt.Sprintf("%s as %q (%v)", id, state, err))
	}
	return strings.Join(said, ", ")
}

// expectAll waits until the server holds every one of ids in a state.
func (c *codeq) expectAll(t *testing.T, ids []string, state string) {
	t.Helper()
	for _, id := range ids {
		var now string
		var err error
		if !wait.Poll(readyTimeout, func() bool { now, err = c.state(id); return err == nil && now == state }) {
			t.Fatalf("task %s is %q, %v; want %s", id, now, err, state)
		}
	}
}

// leaders returns the node that leads each shard, as this node knows it, and
// the shards that the node says it leads itself.
func (c *codeq) leaders() (known map[int]string, own []int, err error) {
	var status struct {
		Groups []struct {
			Shard    int    `json:"shardIdx"`
			IsLeader bool   `json:"isLeader"`
			LeaderID string `json:"leaderId"`
		} `json:"groups"`
	}
	if err := c.call(http.MethodGet, "/v1/codeq/raft/status", producerToken, nil, &status); err != nil {
		return nil, nil, err
	}
	known = map[int]string{}
	for _, group := range status.Groups {
		known[group.Shard] = group.LeaderID
		if group.IsLeader {
			own = append(own, group.Shard)
		}
	}
	return known, own, nil
}
