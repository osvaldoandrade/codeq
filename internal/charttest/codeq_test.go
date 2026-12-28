//go:build helm

package charttest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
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
	// finishedWithin how long the worker may take for all of its tasks.
	acknowledgedWithin = time.Minute
	finishedWithin     = 3 * time.Minute
)

// codeq is a client of a server, or of whichever one a Service picks: a
// producer and a worker of one tenant.
type codeq struct {
	url  string
	http http.Client
	pod  string // the name of the server, unless a Service picks one
}

func newCodeQ(address string) *codeq {
	return &codeq{url: "http://" + address, http: http.Client{Timeout: 10 * time.Second}}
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
// request, under the same idempotency key, until a server acknowledges it.
func (c *codeq) create(key string) (id string, err error) {
	var task struct {
		ID string `json:"id"`
	}
	acknowledged := wait.Poll(acknowledgedWithin, func() bool {
		err = c.call(http.MethodPost, "/v1/codeq/tasks", producerToken,
			map[string]any{"command": command, "payload": map[string]string{"key": key}, "idempotencyKey": key}, &task)
		return err == nil
	})
	if !acknowledged {
		return "", fmt.Errorf("%s was not acknowledged within %s: %w", key, acknowledgedWithin, err)
	}
	return task.ID, nil
}

// createSome creates tasks, one after the other, and returns their IDs.
func (c *codeq) createSome(t *testing.T, name string, count int) []string {
	t.Helper()
	ids := make([]string, count)
	for i := range ids {
		var err error
		if ids[i], err = c.create(fmt.Sprintf("%s-%d", name, i)); err != nil {
			t.Fatal(err)
		}
	}
	return ids
}

// load is a producer that goes on creating tasks.
type load struct {
	stop    chan struct{}
	stopped chan struct{}
	// ids are the tasks that were acknowledged, and slowest is the longest time
	// one of them took.
	ids     []string
	slowest time.Duration
	err     error
}

// startLoad creates about ten tasks a second until finish is called.
func (c *codeq) startLoad(name string) *load {
	l := &load{stop: make(chan struct{}), stopped: make(chan struct{})}
	go func() {
		defer close(l.stopped)
		pace := time.NewTicker(100 * time.Millisecond)
		defer pace.Stop()
		for n := 0; ; n++ {
			started := time.Now()
			id, err := c.create(fmt.Sprintf("%s-%d", name, n))
			if err != nil {
				l.err = err
				return
			}
			l.ids, l.slowest = append(l.ids, id), max(l.slowest, time.Since(started))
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
	t.Logf("%d tasks were acknowledged, the slowest one after %s", len(l.ids), l.slowest.Round(time.Millisecond))
	return l.ids
}

// complete is a worker: it claims and finishes tasks until all of ids are done. It
// asks the servers in turn, because a node of a cluster gives out only the tasks of
// the shards that it leads.
func complete(t *testing.T, ids []string, servers ...*codeq) {
	t.Helper()
	open := make(map[string]bool, len(ids))
	for _, id := range ids {
		open[id] = true
	}
	claims := 0
	var last error
	done := wait.Poll(finishedWithin, func() bool {
		if len(open) == 0 {
			return true
		}
		server := servers[claims%len(servers)]
		claims++
		var task struct {
			ID string `json:"id"`
		}
		if last = server.call(http.MethodPost, "/v1/codeq/tasks/claim", workerToken,
			map[string]any{"commands": []string{command}, "leaseSeconds": 60}, &task); last != nil || task.ID == "" {
			return false
		}
		if last = server.call(http.MethodPost, "/v1/codeq/tasks/"+task.ID+"/result", workerToken,
			map[string]any{"status": "COMPLETED", "result": map[string]bool{"ok": true}}, nil); last == nil {
			delete(open, task.ID)
		}
		return len(open) == 0
	})
	if !done {
		t.Fatalf("%d of %d tasks are not finished after %s (last answer: %v)", len(open), len(ids), finishedWithin, last)
	}
}

// expectAll waits until the server holds every one of ids in a state.
func (c *codeq) expectAll(t *testing.T, ids []string, state string) {
	t.Helper()
	for _, id := range ids {
		var task struct {
			Status string `json:"status"`
		}
		var err error
		if !wait.Poll(readyTimeout, func() bool {
			err = c.call(http.MethodGet, "/v1/codeq/tasks/"+id, producerToken, nil, &task)
			return err == nil && task.Status == state
		}) {
			t.Fatalf("task %s is %q, %v; want %s", id, task.Status, err, state)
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
