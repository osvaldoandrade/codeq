package dispatch

import (
	"net/http"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

const (
	limitedOtherQueue = "limited-too"
	keyMaxDispatch    = "maxDispatchPerSecond"
	keyDispatchBurst  = "dispatchBurst"
)

// takeWaiting claims one task of a queue and waits for it, though less long than
// a claim that nobody wakes.
func takeWaiting(t *testing.T, s *suite.Server, command string, ids ...string) string {
	t.Helper()
	got := make(chan suite.Delivery, 1)
	go func() {
		status, id := s.Post(t, "/v1/codeq/tasks/claim", map[string]any{"commands": []string{command}, "leaseSeconds": 60, "waitSeconds": 20})
		got <- suite.Delivery{Status: status, ID: id, At: time.Now()}
	}()
	return suite.RequireDelivered(t, got, ids...)
}

func TestCapOfThreeHoldsTheFourthClaim(t *testing.T) {
	t.Parallel()
	for name, shards := range map[string]int{"one shard": 1, "four shards": 4} {
		t.Run(name, func(t *testing.T) {
			s := suite.Start(t, shards)
			s.LimitQueue(t, "limited", map[string]any{"maxConsumers": 3})
			all := s.Fill(t, "limited", 6)
			held := s.TakeAll(t, "limited")
			if len(held) != 3 {
				t.Fatalf("took %d of %d tasks with a limit of 3", len(held), len(all))
			}
			s.ExpectStats(t, "limited", map[string]any{
				"ready": 3, "inProgress": 3, "inFlight": 3, "maxInFlight": 3, "tenantInFlight": nil, "tenantMaxInFlight": nil,
			})
			// Each way to end a delivery makes room for one claim, which is
			// woken for it.
			for _, end := range []struct {
				how  string
				body map[string]any
			}{
				{"result", map[string]any{"status": "COMPLETED", "result": suite.OkResult}},
				{"result", map[string]any{"status": "FAILED", "error": "no"}},
				{"nack", map[string]any{"delaySeconds": 3600}},
			} {
				waiting := s.LongPoll(t, 20, "limited")
				s.Settle(t, held[0], end.how, end.body)
				held = append(held[1:], suite.RequireDelivered(t, waiting, all...))
				if id := s.Take(t, "limited"); id != "" {
					t.Fatalf("took %s over the limit after a %s", id, end.how)
				}
			}
			s.ExpectStats(t, "limited", map[string]any{"ready": 0, "delayed": 1, "inFlight": 3})

			s.LimitQueue(t, "limited", map[string]any{"maxConsumers": 0})
			s.Fill(t, "limited", 2)
			if got := s.TakeAll(t, "limited"); len(got) != 2 {
				t.Fatalf("took %d of 2 tasks without a limit", len(got))
			}
			s.ExpectStats(t, "limited", map[string]any{"inFlight": 5, "maxInFlight": nil})
		})
	}
}

// A batch on the worker stream gets what the limit leaves, and a Ready that got
// nothing is answered when a task ends.
func TestStreamStaysWithinTheCap(t *testing.T) {
	t.Parallel()
	s := suite.Start(t, 1)
	s.LimitQueue(t, "limited", map[string]any{"maxConsumers": 3})
	s.Fill(t, "limited", 5)
	stream := s.OpenStream(t)
	readyFor(t, stream, 5, "limited")
	held := stream.Next(t, suite.WakeupTimeout).GetTaskBatch().GetTasks()
	if len(held) != 3 {
		t.Fatalf("a Ready for five tasks got %d with a limit of 3", len(held))
	}
	before := s.ClaimAttempts(t)
	readyFor(t, stream, 5, "limited")
	s.WaitForIdleClaims(t, before, 1)
	s.Complete(t, held[0].GetId())
	if got := stream.Next(t, suite.WakeupFallback/2).GetTaskBatch().GetTasks(); len(got) != 1 {
		t.Fatalf("one task ended and the Ready that waits got %d", len(got))
	}
}

// limits.tenantMaxInFlight bounds the queues of a tenant together, with and
// without a topic, and the end of a task in one of them wakes a claim that waits
// for another.
func TestTenantCapSpansItsQueues(t *testing.T) {
	t.Parallel()
	s := suite.StartAt(t, t.TempDir(), 2, func(cfg *node.Settings) { cfg.Limits.TenantMaxInFlight = 4 })
	s.LimitQueue(t, "limited", map[string]any{"maxConsumers": 3})
	s.Fill(t, "limited", 5)
	others := s.Fill(t, limitedOtherQueue, 5)
	capped := s.TakeAll(t, "limited")
	if len(capped) != 3 {
		t.Fatalf("took %d tasks of a queue with a limit of 3", len(capped))
	}
	if got := s.TakeAll(t, limitedOtherQueue); len(got) != 1 {
		t.Fatalf("took %d tasks of another queue; the tenant had room for 1", len(got))
	}
	s.ExpectStats(t, "limited", map[string]any{"inFlight": 3, "maxInFlight": 3, "tenantInFlight": 4, "tenantMaxInFlight": 4})
	s.ExpectStats(t, limitedOtherQueue, map[string]any{"inFlight": 1, "maxInFlight": nil, "tenantInFlight": 4, "tenantMaxInFlight": 4})
	waiting := s.LongPoll(t, 20, limitedOtherQueue)
	s.Complete(t, capped[0])
	suite.RequireDelivered(t, waiting, others...)
}

// The limit counts the tasks that were in progress when the server stopped.
func TestCapHoldsAfterARestart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	open := func() *suite.Server {
		return suite.StartAt(t, dir, 2, func(cfg *node.Settings) { cfg.Limits.TenantMaxInFlight = 3 })
	}
	s := open()
	s.LimitQueue(t, "limited", map[string]any{"maxConsumers": 2})
	all := append(s.Fill(t, "limited", 4), s.Fill(t, limitedOtherQueue, 4)...)
	held := append(s.TakeAll(t, "limited"), s.TakeAll(t, limitedOtherQueue)...)
	if len(held) != 3 {
		t.Fatalf("setup: %d tasks in progress, want 3", len(held))
	}
	s.Stop()

	s = open()
	if got := s.TakeAll(t, "limited", limitedOtherQueue); len(got) != 0 {
		t.Fatalf("took %v over the limits after a restart", got)
	}
	s.ExpectStats(t, "limited", map[string]any{"inFlight": 2, "maxInFlight": 2, "tenantInFlight": 3})
	waiting := s.LongPoll(t, 20, "limited")
	s.Complete(t, held[0]) // one of the queue with the limit of 2
	suite.RequireDelivered(t, waiting, all...)
}

// limitQueue stores a policy for a queue and waits until every node has it.
func limitQueue(c *suite.Trio, leader int, command string, limits map[string]any) {
	c.T.Helper()
	r := c.Call(leader, http.MethodPut, suite.PathTopic(command), "dev-token", suite.LimitedPolicy(limits), nil)
	c.Expect(r, http.StatusCreated, "", "policy of "+command)
	for _, node := range c.Others(leader) {
		wait.Until(c.T, suite.WakeupTimeout, "the policy on "+c.Nodes[node].ID, func() bool {
			return c.Call(node, http.MethodGet, suite.PathTopic(command), "dev-token", nil, nil).Status == http.StatusOK
		})
	}
}

// A new leader counts what the old one handed out. The nodes that do not lead
// say nothing about it.
func TestCapHoldsAfterAChangeOfLeader(t *testing.T) {
	node.Parallel(t)
	// One shard, because the leaders of two could end up on different nodes.
	c := suite.StartTrio(t, suite.TrioOptions{Shards: 1, HTTPPeers: true, Base: suite.OneToken})
	old := c.WaitLeaderOfAll(10 * time.Second)
	c.WaitFormed()
	limitQueue(c, old, "limited", map[string]any{"maxConsumers": 3})
	for range 8 {
		c.Create(old, "dev-token", "limited")
	}
	var held []string
	for id := c.Take(old, "limited"); id != ""; id = c.Take(old, "limited") {
		held = append(held, id)
	}
	if len(held) != 3 {
		t.Fatalf("%d tasks in progress with a limit of 3", len(held))
	}
	stats := func(node int) map[string]any {
		r := c.Call(node, http.MethodGet, suite.QueuePath("limited"), "dev-token", nil, nil)
		c.Expect(r, http.StatusOK, "", "statistics on "+c.Nodes[node].ID)
		return r.Body
	}
	if got := stats(old); got["inFlight"] != 3.0 || got["maxInFlight"] != 3.0 {
		t.Fatalf("statistics on the leader: %v", got)
	}
	for _, node := range c.Others(old) {
		if got := stats(node); got["inFlight"] != nil || got["maxInFlight"] != nil {
			t.Fatalf("statistics on a node that does not lead: %v", got)
		}
	}

	c.Nodes[old].Close()
	next := c.WaitLeaderOfAll(20 * time.Second)
	if id := c.Take(next, "limited"); id != "" {
		t.Fatalf("the new leader handed out %s over the limit", id)
	}
	if got := stats(next); got["inFlight"] != 3.0 || got["inProgress"] != 3.0 {
		t.Fatalf("statistics on the new leader: %v", got)
	}
	for _, id := range held {
		c.Complete(next, id)
		if c.Take(next, "limited") == "" {
			t.Fatal("a task ended and the new leader hands out no other")
		}
		if id := c.Take(next, "limited"); id != "" {
			t.Fatalf("the new leader handed out %s over the limit", id)
		}
	}
}

// A claim over the rate waits and gets its task when the next token comes, not
// when it looks again on its own. The deliveries stay at the rate and the burst.
func TestThrottleSpacesOutDeliveries(t *testing.T) {
	t.Parallel()
	const rate, burst = 4, 3
	s := suite.Start(t, 2)
	s.LimitQueue(t, "limited", map[string]any{keyMaxDispatch: rate, keyDispatchBurst: burst})
	ids := s.Fill(t, "limited", 12)
	start := time.Now()
	delivered := func(n int) {
		t.Helper()
		if allowed := burst + rate*time.Since(start).Seconds(); float64(n) > allowed {
			t.Fatalf("%d deliveries, and %.2f are allowed after %s", n, allowed, time.Since(start))
		}
	}
	for n := range 7 {
		takeWaiting(t, s, "limited", ids...)
		delivered(n + 1)
	}
	stream := s.OpenStream(t)
	for n := 7; n < len(ids); {
		readyFor(t, stream, 10, "limited")
		got := stream.Next(t, suite.WakeupFallback/2).GetTaskBatch().GetTasks()
		if len(got) == 0 {
			t.Fatal("the stream was answered without a task")
		}
		n += len(got)
		delivered(n)
	}
}

// The statistics say that a queue waits for its rate, and the metric counts the
// claims that did.
func TestThrottlingIsReported(t *testing.T) {
	t.Parallel()
	const command, series = "limited-rate", `codeq_dispatch_throttled_total{command="limited-rate"}`
	s := suite.Start(t, 2)
	before := s.Metric(t, series)
	// The next token is a quarter of an hour away.
	s.LimitQueue(t, command, map[string]any{keyMaxDispatch: 0.001})
	s.ExpectStats(t, command, map[string]any{keyMaxDispatch: 0.001, "throttled": nil})
	s.Fill(t, command, 2)
	s.ExpectStats(t, command, map[string]any{"throttled": nil})
	if len(s.TakeAll(t, command)) != 1 {
		t.Fatal("a burst of one task did not deliver one")
	}
	if got := s.Metric(t, series) - before; got != 1 {
		t.Fatalf("%s rose by %v with one claim that found no token", series, got)
	}
	s.ExpectStats(t, command, map[string]any{"inFlight": 1, "throttled": true})
	s.LimitQueue(t, command, nil)
	if len(s.TakeAll(t, command)) != 1 {
		t.Fatal("the queue is throttled without a rate")
	}
	s.ExpectStats(t, command, map[string]any{keyMaxDispatch: nil, "throttled": nil})
}

// The metric counts the tasks in progress per command.
func TestInFlightMetricIsExposed(t *testing.T) {
	t.Parallel()
	const command, series = "limited-metric", `codeq_queue_inflight{command="limited-metric"}`
	s := suite.Start(t, 2)
	s.LimitQueue(t, command, map[string]any{"maxConsumers": 2})
	s.Fill(t, command, 3)
	held := s.TakeAll(t, command)
	if got := s.Metric(t, series); got != 2 {
		t.Fatalf("%s is %v with two tasks in progress", series, got)
	}
	for _, id := range held {
		s.Complete(t, id)
	}
	if got := s.Metric(t, series); got != 0 {
		t.Fatalf("%s is %v with no task in progress", series, got)
	}
}
