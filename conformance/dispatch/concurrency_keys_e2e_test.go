package dispatch

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/producerclient"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

const (
	keyConcurrencyLimit = "concurrencyLimit"
	keyHeld             = "held"
)

// fillKey creates n tasks of a queue with a concurrency key and returns their IDs
// in order.
func fillKey(s *suite.Server, t *testing.T, command, key string, limit, n int) []string {
	t.Helper()
	ids := make([]string, n)
	for i := range ids {
		ids[i] = s.Create(t, map[string]any{"command": command, "concurrencyKey": key, keyConcurrencyLimit: limit})
	}
	return ids
}

func TestKeyAtItsLimitHoldsBackOnlyItsTasks(t *testing.T) {
	t.Parallel()
	for name, shards := range suite.StoreSizes {
		t.Run(name, func(t *testing.T) {
			s := suite.Start(t, shards)
			a := fillKey(s, t, "limited", "a", 2, 6)
			b := fillKey(s, t, "limited", "b", 0, 3) // without a limit anywhere it is one at a time
			free := s.Fill(t, "limited", 4)
			suite.RequireSame(t, "the first claims", s.TakeAll(t, "limited"), slices.Concat(a[:2], b[:1], free))
			s.ExpectStats(t, "limited", map[string]any{"ready": 6, "inFlight": 7, "parked": 6, keyHeld: nil})

			// Each way to end a delivery makes room for the next task of the key, and
			// a claim that waits is woken for it.
			held := slices.Clone(a[:2])
			for i, end := range []struct {
				how  string
				body map[string]any
			}{
				{"result", map[string]any{"status": "COMPLETED", "result": suite.OkResult}},
				{"result", map[string]any{"status": "FAILED", "error": "no"}},
				{"nack", map[string]any{"delaySeconds": 3600}},
				{"defer", map[string]any{"delaySeconds": 3600}},
			} {
				waiting := s.LongPoll(t, 20, "limited")
				s.Settle(t, held[0], end.how, end.body)
				held = append(held[1:], suite.RequireDelivered(t, waiting, a[i+2]))
				if id := s.Take(t, "limited"); id != "" {
					t.Fatalf("took %s over the limit of its key after a %s", id, end.how)
				}
			}
			if s.Fill(t, "limited", 1); s.Take(t, "limited") == "" {
				t.Fatal("two keys at their limits hold back a task without a key")
			}

			// The policy gives the tasks without a limit of their own another one.
			s.LimitQueue(t, "limited", map[string]any{"maxInFlightPerKey": 3})
			suite.RequireSame(t, "with a limit of 3 for each key", s.TakeAll(t, "limited"), b[1:])
		})
	}
}

func TestOrderedQueueOverHTTP(t *testing.T) {
	t.Parallel()
	for name, shards := range suite.StoreSizes {
		t.Run(name, func(t *testing.T) {
			s := suite.Start(t, shards)
			s.LimitQueue(t, "limited", map[string]any{"ordered": true})
			a := fillKey(s, t, "limited", "a", 5, 4) // the order counts for more than a limit
			b := fillKey(s, t, "limited", "b", 0, 2)
			suite.RequireSame(t, "the first claims", s.TakeAll(t, "limited"), []string{a[0], b[0]})

			// A task that is given back comes again before the ones behind it.
			for _, how := range []string{"nack", "abandon"} {
				waiting := s.LongPoll(t, 20, "limited")
				s.Settle(t, a[0], how, nil)
				suite.RequireDelivered(t, waiting, a[0])
			}
			// So does one that waits before it is tried again.
			s.Settle(t, a[0], "nack", map[string]any{"delaySeconds": 1})
			takeWaiting(s, t, "limited", a[0])
			// Until then its key is taken, and no other.
			s.Settle(t, b[0], "nack", map[string]any{"delaySeconds": 3600})
			s.ExpectStats(t, "limited", map[string]any{"ready": 4, "delayed": 1, "inFlight": 1, "parked": 4, keyHeld: 1})
			if id := s.Take(t, "limited"); id != "" {
				t.Fatalf("took %s while the task before it waits", id)
			}
			c := fillKey(s, t, "limited", "c", 0, 1)
			if id := s.Take(t, "limited"); id != c[0] {
				t.Fatalf("took %q, want %s, whose key is free", id, c[0])
			}
			s.Complete(t, c[0])
			for i, id := range a[1:] {
				waiting := s.LongPoll(t, 20, "limited")
				s.Complete(t, a[i])
				suite.RequireDelivered(t, waiting, id)
			}
			s.ExpectStats(t, "limited", map[string]any{"ready": 1, "inFlight": 1, "parked": 1, keyHeld: 1})
		})
	}
}

// A create answers with the two fields, and so do a claim and a look at the task.
// What a producer repeats finds its task within the key.
func TestKeyedCreateOverHTTP(t *testing.T) {
	t.Parallel()
	for name, shards := range suite.StoreSizes {
		t.Run(name, func(t *testing.T) {
			s := suite.Start(t, shards)
			create := func(fields map[string]any) suite.ApiResult {
				t.Helper()
				body := map[string]any{"command": "limited", "payload": 1}
				for name, value := range fields {
					body[name] = value
				}
				return s.Call(t, http.MethodPost, "/v1/codeq/tasks", body)
			}
			expectFields := func(what string, r suite.ApiResult, status int) {
				t.Helper()
				if r.Status != status || r.Body["concurrencyKey"] != "a" || r.Body[keyConcurrencyLimit] != 2.0 {
					t.Fatalf("%s: status %d, %s", what, r.Status, r.Raw)
				}
			}
			order := map[string]any{"concurrencyKey": "a", keyConcurrencyLimit: 2, "idempotencyKey": "order-1"}
			first := create(order)
			expectFields("create", first, http.StatusAccepted)
			id, _ := first.Body["id"].(string)
			expectFields("task", s.Call(t, http.MethodGet, "/v1/codeq/tasks/"+id, nil), http.StatusOK)
			expectFields("claim", s.Call(t, http.MethodPost, "/v1/codeq/tasks/claim", map[string]any{"commands": []string{"limited"}, "leaseSeconds": 60}), http.StatusOK)
			if again := create(order); again.Status != http.StatusAccepted || again.Body["id"] != id {
				t.Fatalf("the repeated create: status %d, %s; want the task %s", again.Status, again.Raw, id)
			}
			order["concurrencyKey"] = "b"
			if other := create(order); other.Status != http.StatusAccepted || other.Body["id"] == id {
				t.Fatalf("the create with another concurrency key: status %d, %s; want another task", other.Status, other.Raw)
			}

			for name, fields := range map[string]map[string]any{
				"a limit without a key": {keyConcurrencyLimit: 2},
				"a limit too high":      {"concurrencyKey": "a", keyConcurrencyLimit: 10001},
				"a negative limit":      {"concurrencyKey": "a", keyConcurrencyLimit: -1},
				"a key with a slash":    {"concurrencyKey": "a/b"},
				"a long key":            {"concurrencyKey": strings.Repeat("a", 129)},
			} {
				if r := create(fields); r.Status != http.StatusBadRequest || r.Body["error"] != "invalid_request" {
					t.Errorf("%s: status %d, %s", name, r.Status, r.Raw)
				}
			}
			// The ID of a task and its key can both be chosen only where one shard holds
			// all of them.
			want := http.StatusAccepted
			if shards > 1 {
				want = http.StatusBadRequest
			}
			if r := create(map[string]any{"concurrencyKey": "a", "taskId": "invoice-7"}); r.Status != want {
				t.Fatalf("a named task with a key on %d shards: status %d, %s", shards, r.Status, r.Raw)
			}
			s.LimitQueue(t, "limited", map[string]any{"ordered": true})
			if r := create(map[string]any{"concurrencyKey": "a", "priority": 1}); r.Status != http.StatusBadRequest {
				t.Fatalf("a priority that the ordered queue does not have: status %d, %s", r.Status, r.Raw)
			}
		})
	}
}

// The tasks of a batch are created in the order of the batch, and an ordered queue
// delivers them in that order.
func TestBatchCreateKeepsTheOrder(t *testing.T) {
	t.Parallel()
	for name, shards := range suite.StoreSizes {
		t.Run(name, func(t *testing.T) {
			s := suite.Start(t, shards)
			s.LimitQueue(t, "limited", map[string]any{"ordered": true})
			const keys, each = 3, 8
			var items []map[string]any
			for i := range keys * each {
				items = append(items, map[string]any{"command": "limited", "payload": i, "concurrencyKey": fmt.Sprintf("key-%d", i%keys)})
			}
			r := s.Call(t, http.MethodPost, "/v1/codeq/tasks/batch", map[string]any{"tasks": items})
			results, _ := r.Body["results"].([]any)
			if r.Status != http.StatusOK || len(results) != len(items) {
				t.Fatalf("batch: status %d, %s", r.Status, r.Raw)
			}
			var want [keys][]string
			for i, result := range results {
				task, _ := result.(map[string]any)["task"].(map[string]any)
				id, _ := task["id"].(string)
				if id == "" {
					t.Fatalf("item %d: %v", i, result)
				}
				want[i%keys] = append(want[i%keys], id)
			}
			for turn := range each {
				var next []string
				for k := range want {
					next = append(next, want[k][turn])
				}
				got := s.TakeAll(t, "limited")
				suite.RequireSame(t, fmt.Sprintf("turn %d", turn), got, next)
				for _, id := range got {
					s.Complete(t, id)
				}
			}
		})
	}
}

// keyedHandler is a worker that knows what comes next for each key. It gives some
// tasks back the first time, and then the same task has to come again.
type keyedHandler struct {
	mu        sync.Mutex
	next      map[string]int // the number of the task that is not finished yet
	completed int
	problems  []string
}

func (h *keyedHandler) handle(_ context.Context, task workerclient.Task) workerclient.Result {
	h.mu.Lock()
	defer h.mu.Unlock()
	var number int
	if err := json.Unmarshal(task.Payload, &number); err != nil || number != h.next[task.ConcurrencyKey] || task.ConcurrencyLimit != 3 {
		h.problems = append(h.problems, fmt.Sprintf("got task %d of %q with limit %d, want task %d (%v)", number, task.ConcurrencyKey, task.ConcurrencyLimit, h.next[task.ConcurrencyKey], err))
	}
	switch first := task.Attempts == 1 && task.Deferrals == 0; {
	case first && number%4 == 0:
		return workerclient.Nack(0, "once more")
	case first && number%4 == 1:
		return workerclient.Defer(0, "not now")
	}
	h.next[task.ConcurrencyKey]++
	h.completed++
	return workerclient.Completed(nil)
}

// Over both streams with the Go clients: the tasks of a batch are created in its
// order, and an ordered queue delivers them so, however many tasks the worker takes
// at once.
func TestOrderedQueueOverTheStreams(t *testing.T) {
	t.Parallel()
	for name, shards := range suite.StoreSizes {
		t.Run(name, func(t *testing.T) {
			addr, stream := suite.WithProducerStream(t)
			s := suite.StartAt(t, t.TempDir(), shards, stream)
			s.LimitQueue(t, "limited", map[string]any{"ordered": true})
			ctx, cancel := context.WithTimeout(context.Background(), 2*suite.WakeupTimeout)
			defer cancel()

			const keys, each = 6, 10
			producer := suite.ProducerOn(t, addr)
			var batch []producerclient.CreateRequest
			for i := range keys * each {
				req := producerclient.CreateRequest{
					Command: "limited", Payload: []byte(strconv.Itoa(i / keys)),
					ConcurrencyKey: fmt.Sprintf("key-%d", i%keys), ConcurrencyLimit: 3, // the order counts for more
				}
				if i >= keys {
					batch = append(batch, req)
				} else if _, err := producer.Produce(ctx, req); err != nil {
					t.Fatal(err)
				}
			}
			results, err := producer.ProduceBatch(ctx, batch)
			if err != nil {
				t.Fatal(err)
			}
			for i, result := range results {
				if result.Err != nil {
					t.Fatalf("item %d: %v", i, result.Err)
				}
			}

			worker, err := workerclient.New(workerclient.Config{
				Addr: s.StreamAddr, Token: "dev-token", Commands: []string{"limited"}, Concurrency: 4, BatchSize: 3, LeaseSeconds: 60,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = worker.Close() }()
			h := &keyedHandler{next: map[string]int{}}
			go func() { _ = worker.Run(ctx, h.handle) }()
			wait.Until(t, suite.WakeupTimeout, "the worker to complete every task", func() bool {
				h.mu.Lock()
				defer h.mu.Unlock()
				if len(h.problems) > 0 {
					t.Fatalf("out of order: %s", strings.Join(h.problems, "; "))
				}
				return h.completed == keys*each
			})
		})
	}
}

// A restart loses neither the tasks that wait for their key nor the key that a
// delayed task holds.
func TestKeysHoldAfterARestart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := suite.StartAt(t, dir, 2)
	s.LimitQueue(t, "limited", map[string]any{"ordered": true})
	a, b := fillKey(s, t, "limited", "a", 0, 3), fillKey(s, t, "limited", "b", 0, 2)
	suite.RequireSame(t, "the first claims", s.TakeAll(t, "limited"), []string{a[0], b[0]})
	s.Settle(t, b[0], "nack", map[string]any{"delaySeconds": 3600})
	s.Stop()

	s = suite.StartAt(t, dir, 2)
	if got := s.TakeAll(t, "limited"); len(got) != 0 {
		t.Fatalf("took %v after the restart, although their keys are taken", got)
	}
	s.ExpectStats(t, "limited", map[string]any{"ready": 3, "delayed": 1, "inFlight": 1, "parked": 3, keyHeld: 1})
	for i, id := range a[1:] {
		waiting := s.LongPoll(t, 20, "limited")
		s.Complete(t, a[i])
		suite.RequireDelivered(t, waiting, id)
	}
}

// createKeyed creates n tasks of a queue with a concurrency key on a node.
func createKeyed(c *suite.Trio, node int, command, key string, n int) []string {
	c.T.Helper()
	ids := make([]string, n)
	for i := range ids {
		r := c.Call(node, http.MethodPost, "/v1/codeq/tasks", "dev-token", map[string]any{"command": command, "payload": i, "concurrencyKey": key}, nil)
		c.Expect(r, http.StatusAccepted, "", "create of a task with the key "+key)
		ids[i], _ = r.Body["id"].(string)
	}
	return ids
}

// A new leader keeps the keys: the tasks that waited in the memory of the old one
// wait again, the key of a task in progress and that of a delayed one stay taken,
// and the order goes on where it was.
func TestKeysHoldAfterAChangeOfLeader(t *testing.T) {
	node.Parallel(t)
	// One shard, because the leaders of two could end up on different nodes.
	c := suite.StartTrio(t, suite.TrioOptions{Shards: 1, HTTPPeers: true, Base: suite.OneToken})
	old := c.WaitLeaderOfAll(10 * time.Second)
	c.WaitFormed()
	limitQueue(c, old, "limited", map[string]any{"ordered": true})
	follower := c.Others(old)[0]
	a, b := createKeyed(c, old, "limited", "a", 3), createKeyed(c, follower, "limited", "b", 2)
	var held []string
	for id := c.Take(old, "limited"); id != ""; id = c.Take(old, "limited") {
		held = append(held, id)
	}
	suite.RequireSame(t, "the claims on the old leader", held, []string{a[0], b[0]})
	r := c.Call(old, http.MethodPost, "/v1/codeq/tasks/"+b[0]+"/nack", "dev-token", map[string]any{"delaySeconds": 3600}, nil)
	c.Expect(r, http.StatusOK, "", "nack of "+b[0])
	if r.Body["delaySeconds"] != 3600.0 {
		t.Fatalf("the nack of %s: %s, want a delay that outlasts the test", b[0], r.Raw)
	}

	c.Nodes[old].Close()
	next := c.WaitLeaderOfAll(20 * time.Second)
	if id := c.Take(next, "limited"); id != "" {
		t.Fatalf("the new leader handed out %s, and the keys are taken", id)
	}
	stats := c.Call(next, http.MethodGet, suite.QueuePath("limited"), "dev-token", nil, nil)
	c.Expect(stats, http.StatusOK, "", "statistics on the new leader")
	for field, want := range map[string]float64{"ready": 3, "delayed": 1, "inFlight": 1, "parked": 3, keyHeld: 1} {
		if stats.Body[field] != want {
			t.Fatalf("on the new leader %s is %v, want %v (all: %s)", field, stats.Body[field], want, stats.Raw)
		}
	}
	for i, id := range a[1:] {
		c.Complete(next, a[i])
		if got := c.Take(next, "limited"); got != id {
			t.Fatalf("the new leader handed out %q, want %s", got, id)
		}
	}
}
