package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/producerclient"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

// Concurrency keys over HTTP, the streams and Raft (ADR 0021): a key at its limit
// holds back its own tasks and no others, and an ordered queue delivers the tasks
// of a key one at a time in their order.

const (
	keyConcurrencyKey   = "concurrencyKey"
	keyConcurrencyLimit = "concurrencyLimit"
	keyPerKey           = "maxInFlightPerKey"
	keyOrdered          = "ordered"
	keyDelayed          = "delayed"
	keyParked           = "parked"
	keyHeld             = "held"
)

// storeSizes are the two stores a server can have: with one shard and with several.
var storeSizes = map[string]int{"one shard": 1, "four shards": 4}

// fillKey creates n tasks of a queue with a concurrency key and returns their IDs
// in order.
func (s *wakeupServer) fillKey(t *testing.T, command, key string, limit, n int) []string {
	t.Helper()
	ids := make([]string, n)
	for i := range ids {
		ids[i] = s.create(t, map[string]any{keyCommand: command, keyConcurrencyKey: key, keyConcurrencyLimit: limit})
	}
	return ids
}

// requireSame compares tasks without their order.
func requireSame(t *testing.T, what string, got, want []string) {
	t.Helper()
	if !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want))) {
		t.Fatalf("%s: %v, want %v", what, got, want)
	}
}

func TestKeyAtItsLimitHoldsBackOnlyItsTasks(t *testing.T) {
	for name, shards := range storeSizes {
		t.Run(name, func(t *testing.T) {
			s := startWakeupServer(t, shards)
			a := s.fillKey(t, limitedQueue, "a", 2, 6)
			b := s.fillKey(t, limitedQueue, "b", 0, 3) // without a limit anywhere it is one at a time
			free := s.fill(t, limitedQueue, 4)
			requireSame(t, "the first claims", s.takeAll(t, limitedQueue), slices.Concat(a[:2], b[:1], free))
			s.expectStats(t, limitedQueue, map[string]any{keyReady: 6, keyInFlight: 7, keyParked: 6, keyHeld: nil})

			// Each way to end a delivery makes room for the next task of the key, and
			// a claim that waits is woken for it.
			held := slices.Clone(a[:2])
			for i, end := range []struct {
				how  string
				body map[string]any
			}{
				{"result", map[string]any{keyStatus: statusCompleted, keyResult: okResult}},
				{"result", map[string]any{keyStatus: "FAILED", "error": "no"}},
				{"nack", map[string]any{fwdDelay: 3600}},
				{"defer", map[string]any{fwdDelay: 3600}},
			} {
				waiting := s.longPoll(t, 20, limitedQueue)
				s.settle(t, held[0], end.how, end.body)
				held = append(held[1:], requireDelivered(t, waiting, a[i+2]))
				if id := s.take(t, limitedQueue); id != "" {
					t.Fatalf("took %s over the limit of its key after a %s", id, end.how)
				}
			}
			if s.fill(t, limitedQueue, 1); s.take(t, limitedQueue) == "" {
				t.Fatal("two keys at their limits hold back a task without a key")
			}

			// The policy gives the tasks without a limit of their own another one.
			s.limitQueue(t, limitedQueue, map[string]any{keyPerKey: 3})
			requireSame(t, "with a limit of 3 for each key", s.takeAll(t, limitedQueue), b[1:])
		})
	}
}

func TestOrderedQueueOverHTTP(t *testing.T) {
	for name, shards := range storeSizes {
		t.Run(name, func(t *testing.T) {
			s := startWakeupServer(t, shards)
			s.limitQueue(t, limitedQueue, map[string]any{keyOrdered: true})
			a := s.fillKey(t, limitedQueue, "a", 5, 4) // the order counts for more than a limit
			b := s.fillKey(t, limitedQueue, "b", 0, 2)
			requireSame(t, "the first claims", s.takeAll(t, limitedQueue), []string{a[0], b[0]})

			// A task that is given back comes again before the ones behind it.
			for _, how := range []string{"nack", "abandon"} {
				waiting := s.longPoll(t, 20, limitedQueue)
				s.settle(t, a[0], how, nil)
				requireDelivered(t, waiting, a[0])
			}
			// So does one that waits before it is tried again.
			s.settle(t, a[0], "nack", map[string]any{fwdDelay: 1})
			s.takeWaiting(t, limitedQueue, a[0])
			// Until then its key is taken, and no other.
			s.settle(t, b[0], "nack", map[string]any{fwdDelay: 3600})
			s.expectStats(t, limitedQueue, map[string]any{keyReady: 4, keyDelayed: 1, keyInFlight: 1, keyParked: 4, keyHeld: 1})
			if id := s.take(t, limitedQueue); id != "" {
				t.Fatalf("took %s while the task before it waits", id)
			}
			c := s.fillKey(t, limitedQueue, "c", 0, 1)
			if id := s.take(t, limitedQueue); id != c[0] {
				t.Fatalf("took %q, want %s, whose key is free", id, c[0])
			}
			s.complete(t, c[0])
			for i, id := range a[1:] {
				waiting := s.longPoll(t, 20, limitedQueue)
				s.complete(t, a[i])
				requireDelivered(t, waiting, id)
			}
			s.expectStats(t, limitedQueue, map[string]any{keyReady: 1, keyInFlight: 1, keyParked: 1, keyHeld: 1})
		})
	}
}

// A create answers with the two fields, and so do a claim and a look at the task.
// What a producer repeats finds its task within the key.
func TestKeyedCreateOverHTTP(t *testing.T) {
	for name, shards := range storeSizes {
		t.Run(name, func(t *testing.T) {
			s := startWakeupServer(t, shards)
			create := func(fields map[string]any) apiResult {
				t.Helper()
				body := map[string]any{keyCommand: limitedQueue, keyPayload: 1}
				for name, value := range fields {
					body[name] = value
				}
				return s.call(t, http.MethodPost, pathTasks, body)
			}
			expectFields := func(what string, r apiResult, status int) {
				t.Helper()
				if r.status != status || r.body[keyConcurrencyKey] != "a" || r.body[keyConcurrencyLimit] != 2.0 {
					t.Fatalf("%s: status %d, %s", what, r.status, r.raw)
				}
			}
			order := map[string]any{keyConcurrencyKey: "a", keyConcurrencyLimit: 2, "idempotencyKey": "order-1"}
			first := create(order)
			expectFields("create", first, http.StatusAccepted)
			id, _ := first.body[keyID].(string)
			expectFields("task", s.call(t, http.MethodGet, pathTasks+"/"+id, nil), http.StatusOK)
			expectFields("claim", s.call(t, http.MethodPost, pathClaim, map[string]any{keyCommands: []string{limitedQueue}, fwdLease: 60}), http.StatusOK)
			if again := create(order); again.status != http.StatusAccepted || again.body[keyID] != id {
				t.Fatalf("the repeated create: status %d, %s; want the task %s", again.status, again.raw, id)
			}
			order[keyConcurrencyKey] = "b"
			if other := create(order); other.status != http.StatusAccepted || other.body[keyID] == id {
				t.Fatalf("the create with another concurrency key: status %d, %s; want another task", other.status, other.raw)
			}

			for name, fields := range map[string]map[string]any{
				"a limit without a key": {keyConcurrencyLimit: 2},
				"a limit too high":      {keyConcurrencyKey: "a", keyConcurrencyLimit: 10001},
				"a negative limit":      {keyConcurrencyKey: "a", keyConcurrencyLimit: -1},
				"a key with a slash":    {keyConcurrencyKey: "a/b"},
				"a long key":            {keyConcurrencyKey: strings.Repeat("a", 129)},
			} {
				if r := create(fields); r.status != http.StatusBadRequest || r.body["error"] != "invalid_request" {
					t.Errorf("%s: status %d, %s", name, r.status, r.raw)
				}
			}
			// The ID of a task and its key can both be chosen only where one shard holds
			// all of them.
			want := http.StatusAccepted
			if shards > 1 {
				want = http.StatusBadRequest
			}
			if r := create(map[string]any{keyConcurrencyKey: "a", "taskId": "invoice-7"}); r.status != want {
				t.Fatalf("a named task with a key on %d shards: status %d, %s", shards, r.status, r.raw)
			}
			s.limitQueue(t, limitedQueue, map[string]any{keyOrdered: true})
			if r := create(map[string]any{keyConcurrencyKey: "a", "priority": 1}); r.status != http.StatusBadRequest {
				t.Fatalf("a priority that the ordered queue does not have: status %d, %s", r.status, r.raw)
			}
		})
	}
}

// The tasks of a batch are created in the order of the batch, and an ordered queue
// delivers them in that order.
func TestBatchCreateKeepsTheOrder(t *testing.T) {
	for name, shards := range storeSizes {
		t.Run(name, func(t *testing.T) {
			s := startWakeupServer(t, shards)
			s.limitQueue(t, limitedQueue, map[string]any{keyOrdered: true})
			const keys, each = 3, 8
			var items []map[string]any
			for i := range keys * each {
				items = append(items, map[string]any{keyCommand: limitedQueue, keyPayload: i, keyConcurrencyKey: fmt.Sprintf("key-%d", i%keys)})
			}
			r := s.call(t, http.MethodPost, pathTasks+"/batch", map[string]any{"tasks": items})
			results, _ := r.body["results"].([]any)
			if r.status != http.StatusOK || len(results) != len(items) {
				t.Fatalf("batch: status %d, %s", r.status, r.raw)
			}
			var want [keys][]string
			for i, result := range results {
				task, _ := result.(map[string]any)["task"].(map[string]any)
				id, _ := task[keyID].(string)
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
				got := s.takeAll(t, limitedQueue)
				requireSame(t, fmt.Sprintf("turn %d", turn), got, next)
				for _, id := range got {
					s.complete(t, id)
				}
			}
		})
	}
}

// withProducerStream gives a server a producer stream and returns its address.
func withProducerStream(t *testing.T) (string, func(*config.Config)) {
	t.Helper()
	addr := freeAddr(t)
	return addr, func(cfg *config.Config) { cfg.ProducerStreamAddr = addr }
}

// producerSession opens a session with the producer client.
func producerSession(ctx context.Context, t *testing.T, addr string) *producerclient.Session {
	t.Helper()
	wait.Listening(t, addr)
	client, err := producerclient.New(producerclient.Config{Addr: addr, Token: fwdToken})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	session, err := client.Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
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
	case first && number%4 == 2:
		return workerclient.Abandon()
	}
	h.next[task.ConcurrencyKey]++
	h.completed++
	return workerclient.Completed(nil)
}

// Over both streams with the Go clients: the tasks of a batch are created in its
// order, and an ordered queue delivers them so, however many tasks the worker takes
// at once.
func TestOrderedQueueOverTheStreams(t *testing.T) {
	for name, shards := range storeSizes {
		t.Run(name, func(t *testing.T) {
			addr, stream := withProducerStream(t)
			s := startWakeupServerAt(t, t.TempDir(), shards, stream)
			s.limitQueue(t, limitedQueue, map[string]any{keyOrdered: true})
			ctx, cancel := context.WithTimeout(context.Background(), 2*wakeupTimeout)
			defer cancel()

			const keys, each = 6, 10
			session := producerSession(ctx, t, addr)
			var batch []producerclient.CreateRequest
			for i := range keys * each {
				req := producerclient.CreateRequest{
					Command: limitedQueue, Payload: []byte(strconv.Itoa(i / keys)),
					ConcurrencyKey: fmt.Sprintf("key-%d", i%keys), ConcurrencyLimit: 3, // the order counts for more
				}
				if i >= keys {
					batch = append(batch, req)
				} else if _, err := session.Produce(ctx, req); err != nil {
					t.Fatal(err)
				}
			}
			results, err := session.ProduceBatch(ctx, batch)
			if err != nil {
				t.Fatal(err)
			}
			for i, result := range results {
				if result.Err != nil {
					t.Fatalf("item %d: %v", i, result.Err)
				}
			}

			worker, err := workerclient.New(workerclient.Config{
				Addr: s.streamAddr, Token: fwdToken, Commands: []string{limitedQueue}, Concurrency: 4, BatchSize: 3, LeaseSeconds: 60,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = worker.Close() }()
			h := &keyedHandler{next: map[string]int{}}
			go func() { _ = worker.Run(ctx, h.handle) }()
			wait.Until(t, wakeupTimeout, "the worker to complete every task", func() bool {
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
	dir := t.TempDir()
	s := startWakeupServerAt(t, dir, 2)
	s.limitQueue(t, limitedQueue, map[string]any{keyOrdered: true})
	a, b := s.fillKey(t, limitedQueue, "a", 0, 3), s.fillKey(t, limitedQueue, "b", 0, 2)
	requireSame(t, "the first claims", s.takeAll(t, limitedQueue), []string{a[0], b[0]})
	s.settle(t, b[0], "nack", map[string]any{fwdDelay: 3600})
	s.stop()

	s = startWakeupServerAt(t, dir, 2)
	if got := s.takeAll(t, limitedQueue); len(got) != 0 {
		t.Fatalf("took %v after the restart, although their keys are taken", got)
	}
	s.expectStats(t, limitedQueue, map[string]any{keyReady: 3, keyDelayed: 1, keyInFlight: 1, keyParked: 3, keyHeld: 1})
	for i, id := range a[1:] {
		waiting := s.longPoll(t, 20, limitedQueue)
		s.complete(t, a[i])
		requireDelivered(t, waiting, id)
	}
}

// A server whose version is pinned below the keys, to be able to go back, refuses
// what the previous release would not understand. Everything else works as before.
func TestKeysWaitForTheClusterVersion(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	previous := int(clusterversion.ConcurrencyKeys.Since()) - 1
	addr, stream := withProducerStream(t)
	s := startWakeupServerAt(t, dir, 1, stream, func(cfg *config.Config) { cfg.Raft.MaxClusterVersion = &previous })
	requireUnavailable := func(what string, r apiResult) {
		t.Helper()
		message, _ := r.body["message"].(string)
		if r.status != http.StatusServiceUnavailable || r.body["error"] != "feature_unavailable" || !strings.Contains(message, "concurrency-keys") {
			t.Fatalf("%s at version %d: status %d, %s", what, previous, r.status, r.raw)
		}
	}
	keyed := map[string]any{keyCommand: limitedQueue, keyPayload: 1, keyConcurrencyKey: "a"}
	requireUnavailable("a create with a key", s.call(t, http.MethodPost, pathTasks, keyed))
	for field, value := range map[string]any{keyOrdered: true, keyPerKey: 2} {
		requireUnavailable(field, s.call(t, http.MethodPut, pathTopic(limitedQueue), limitedPolicy(map[string]any{field: value})))
	}
	batch := s.call(t, http.MethodPost, pathTasks+"/batch", map[string]any{"tasks": []map[string]any{keyed, {keyCommand: limitedQueue, keyPayload: 1}}})
	results, _ := batch.body["results"].([]any)
	if batch.status != http.StatusOK || len(results) != 2 || results[0].(map[string]any)["error"] != "feature_unavailable" || results[1].(map[string]any)["task"] == nil {
		t.Fatalf("batch at version %d: status %d, %s", previous, batch.status, batch.raw)
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait.DefaultTimeout)
	defer cancel()
	_, err := producerSession(ctx, t, addr).Produce(ctx, producerclient.CreateRequest{Command: limitedQueue, ConcurrencyKey: "a"})
	if refused := (*domain.Error)(nil); !errors.As(err, &refused) || refused.Code != "feature_unavailable" {
		t.Fatalf("a create on the stream at version %d: %v", previous, err)
	}
	if got := s.takeAll(t, limitedQueue); len(got) != 1 {
		t.Fatalf("took %v, want the one task without a key", got)
	}
	s.stop()

	s = startWakeupServerAt(t, dir, 1)
	s.limitQueue(t, limitedQueue, map[string]any{keyOrdered: true})
	a := s.fillKey(t, limitedQueue, "a", 0, 2)
	requireSame(t, "after the pin is gone", s.takeAll(t, limitedQueue), a[:1])
}

// createKeyed creates n tasks of a queue with a concurrency key on a node.
func (c *fwdCluster) createKeyed(node int, command, key string, n int) []string {
	c.t.Helper()
	ids := make([]string, n)
	for i := range ids {
		r := c.call(node, http.MethodPost, pathTasks, fwdToken, map[string]any{keyCommand: command, keyPayload: i, keyConcurrencyKey: key}, nil)
		c.expect(r, http.StatusAccepted, "", "create of a task with the key "+key)
		ids[i], _ = r.body[keyID].(string)
	}
	return ids
}

// A new leader keeps the keys: the tasks that waited in the memory of the old one
// wait again, the key of a task in progress and that of a delayed one stay taken,
// and the order goes on where it was.
func TestKeysHoldAfterAChangeOfLeader(t *testing.T) {
	parallelCluster(t)
	// One shard, because the leaders of two could end up on different nodes.
	c := startForwardCluster(t, fwdOptions{shards: 1, httpPeers: true, base: staticForwardConfig})
	old := c.waitLeaderOfAll(10 * time.Second)
	c.waitClusterVersion(clusterversion.ConcurrencyKeys.Since())
	c.limitQueue(old, limitedQueue, map[string]any{keyOrdered: true})
	follower := c.others(old)[0]
	a, b := c.createKeyed(old, limitedQueue, "a", 3), c.createKeyed(follower, limitedQueue, "b", 2)
	var held []string
	for id := c.take(old, limitedQueue); id != ""; id = c.take(old, limitedQueue) {
		held = append(held, id)
	}
	requireSame(t, "the claims on the old leader", held, []string{a[0], b[0]})
	r := c.call(old, http.MethodPost, pathTasks+"/"+b[0]+"/nack", fwdToken, map[string]any{fwdDelay: 3600}, nil)
	c.expect(r, http.StatusOK, "", "nack of "+b[0])
	if r.body[fwdDelay] != 3600.0 {
		t.Fatalf("the nack of %s: %s, want a delay that outlasts the test", b[0], r.raw)
	}

	c.nodes[old].stop()
	next := c.waitLeaderOfAll(20 * time.Second)
	if id := c.take(next, limitedQueue); id != "" {
		t.Fatalf("the new leader handed out %s, and the keys are taken", id)
	}
	stats := c.call(next, http.MethodGet, queuePath(limitedQueue), fwdToken, nil, nil)
	c.expect(stats, http.StatusOK, "", "statistics on the new leader")
	for field, want := range map[string]float64{keyReady: 3, keyDelayed: 1, keyInFlight: 1, keyParked: 3, keyHeld: 1} {
		if stats.body[field] != want {
			t.Fatalf("on the new leader %s is %v, want %v (all: %s)", field, stats.body[field], want, stats.raw)
		}
	}
	for i, id := range a[1:] {
		c.complete(next, a[i])
		if got := c.take(next, limitedQueue); got != id {
			t.Fatalf("the new leader handed out %q, want %s", got, id)
		}
	}
}
