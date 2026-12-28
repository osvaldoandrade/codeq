package server

import (
	"io"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// The dispatch limits over HTTP, the worker stream and Raft (ADR 0021): a claim
// that would pass a limit waits like one that finds its queue empty, and the end
// of a task wakes it.

const (
	limitedQueue      = "limited"
	limitedOtherQueue = "limited-too"
	keyMaxConsumers   = "maxConsumers"
	keyMaxDispatch    = "maxDispatchPerSecond"
	keyDispatchBurst  = "dispatchBurst"
	keyInFlight       = "inFlight"
	keyMaxInFlight    = "maxInFlight"
	keyInProgress     = "inProgress"
)

// limitedPolicy is a complete policy with the given limits.
func limitedPolicy(limits map[string]any) map[string]any {
	policy := map[string]any{"priorityTiers": []int{0}, "maxAttempts": 5, "deadLetterTopicRef": "limited-dlq"}
	maps.Copy(policy, limits)
	return policy
}

func pathTopic(name string) string { return pathAdmin + "/topics/" + name }

func queuePath(command string) string { return pathAdminQueues + "/" + command }

// limitQueue stores a policy for a queue.
func (s *wakeupServer) limitQueue(t *testing.T, command string, limits map[string]any) {
	t.Helper()
	if r := s.call(t, http.MethodPut, pathTopic(command), limitedPolicy(limits)); r.status != http.StatusCreated && r.status != http.StatusOK {
		t.Fatalf("policy of %s: status %d, %s", command, r.status, r.raw)
	}
}

// fill creates n tasks of a queue and returns their IDs in order.
func (s *wakeupServer) fill(t *testing.T, command string, n int) []string {
	t.Helper()
	ids := make([]string, n)
	for i := range ids {
		ids[i] = s.create(t, map[string]any{keyCommand: command})
	}
	return ids
}

// take claims one task at once, or returns "" when there is none.
func (s *wakeupServer) take(t *testing.T, commands ...string) string {
	t.Helper()
	status, id := s.post(t, pathClaim, map[string]any{keyCommands: commands, fwdLease: 60})
	if status != http.StatusOK && status != http.StatusNoContent {
		t.Fatalf("claim of %v: status %d", commands, status)
	}
	return id
}

// takeAll claims until there is nothing left to claim.
func (s *wakeupServer) takeAll(t *testing.T, commands ...string) []string {
	t.Helper()
	var ids []string
	for id := s.take(t, commands...); id != ""; id = s.take(t, commands...) {
		ids = append(ids, id)
	}
	return ids
}

// takeWaiting claims one task of a queue and waits for it, though less long than
// a claim that nobody wakes.
func (s *wakeupServer) takeWaiting(t *testing.T, command string, ids ...string) string {
	t.Helper()
	got := make(chan delivery, 1)
	go func() {
		status, id := s.post(t, pathClaim, map[string]any{keyCommands: []string{command}, fwdLease: 60, keyWaitSeconds: 20})
		got <- delivery{status, id, time.Now()}
	}()
	return requireDelivered(t, got, ids...)
}

// settle ends the delivery of a task: result, nack, defer or abandon. The server has to
// grant the delay that the test asks for, or the task comes back while the test counts on
// it being away. A task that is cancelled does not come back, and gets no delay.
func (s *wakeupServer) settle(t *testing.T, id, how string, body map[string]any) {
	t.Helper()
	r := s.call(t, http.MethodPost, pathTasks+"/"+id+"/"+how, body)
	if r.status != http.StatusOK {
		t.Fatalf("%s of %s: status %d, %s", how, id, r.status, r.raw)
	}
	if delay, asked := body[fwdDelay].(int); asked && r.body[keyStatus] != "cancelled" && r.body[fwdDelay] != float64(delay) {
		t.Fatalf("%s of %s: %s, want a delay of %d seconds", how, id, r.raw, delay)
	}
}

func (s *wakeupServer) complete(t *testing.T, id string) {
	t.Helper()
	s.settle(t, id, "result", map[string]any{keyStatus: statusCompleted, keyResult: okResult})
}

// expectStats checks some of the statistics of a queue. A nil value stands for
// a field that is left out.
func (s *wakeupServer) expectStats(t *testing.T, command string, want map[string]any) {
	t.Helper()
	r := s.call(t, http.MethodGet, queuePath(command), nil)
	if r.status != http.StatusOK {
		t.Fatalf("statistics of %s: status %d, %s", command, r.status, r.raw)
	}
	for field, value := range want {
		if n, isInt := value.(int); isInt {
			value = float64(n)
		}
		if r.body[field] != value {
			t.Fatalf("statistics of %s: %s is %v, want %v (all: %s)", command, field, r.body[field], value, r.raw)
		}
	}
}

// requireDelivered waits for a claim that something has just woken.
func requireDelivered(t *testing.T, got <-chan delivery, ids ...string) string {
	t.Helper()
	select {
	case d := <-got:
		for _, id := range ids {
			if d.status == http.StatusOK && d.id == id {
				return d.id
			}
		}
		t.Fatalf("the claim got status %d, task %q; want one of %v", d.status, d.id, ids)
	case <-time.After(wakeupFallback / 2): // sooner than the claim looks again on its own
		t.Fatal("the claim still waits")
	}
	return ""
}

func TestCapOfThreeHoldsTheFourthClaim(t *testing.T) {
	for name, shards := range map[string]int{"one shard": 1, "four shards": 4} {
		t.Run(name, func(t *testing.T) {
			s := startWakeupServer(t, shards)
			s.limitQueue(t, limitedQueue, map[string]any{keyMaxConsumers: 3})
			all := s.fill(t, limitedQueue, 6)
			held := s.takeAll(t, limitedQueue)
			if len(held) != 3 {
				t.Fatalf("took %d of %d tasks with a limit of 3", len(held), len(all))
			}
			s.expectStats(t, limitedQueue, map[string]any{
				keyReady: 3, keyInProgress: 3, keyInFlight: 3, keyMaxInFlight: 3, "tenantInFlight": nil, "tenantMaxInFlight": nil,
			})
			// Each way to end a delivery makes room for one claim, which is
			// woken for it.
			for _, end := range []struct {
				how  string
				body map[string]any
			}{
				{"result", map[string]any{keyStatus: statusCompleted, keyResult: okResult}},
				{"result", map[string]any{keyStatus: "FAILED", "error": "no"}},
				{"nack", map[string]any{fwdDelay: 3600}},
			} {
				waiting := s.longPoll(t, 20, limitedQueue)
				s.settle(t, held[0], end.how, end.body)
				held = append(held[1:], requireDelivered(t, waiting, all...))
				if id := s.take(t, limitedQueue); id != "" {
					t.Fatalf("took %s over the limit after a %s", id, end.how)
				}
			}
			s.expectStats(t, limitedQueue, map[string]any{keyReady: 0, "delayed": 1, keyInFlight: 3})

			s.limitQueue(t, limitedQueue, map[string]any{keyMaxConsumers: 0})
			s.fill(t, limitedQueue, 2)
			if got := s.takeAll(t, limitedQueue); len(got) != 2 {
				t.Fatalf("took %d of 2 tasks without a limit", len(got))
			}
			s.expectStats(t, limitedQueue, map[string]any{keyInFlight: 5, keyMaxInFlight: nil})
		})
	}
}

// A batch on the worker stream gets what the limit leaves, and a Ready that got
// nothing is answered when a task ends.
func TestStreamStaysWithinTheCap(t *testing.T) {
	s := startWakeupServer(t, 1)
	s.limitQueue(t, limitedQueue, map[string]any{keyMaxConsumers: 3})
	s.fill(t, limitedQueue, 5)
	stream := s.openStream(t)
	stream.readyFor(t, 5, limitedQueue)
	held := stream.next(t, wakeupTimeout).GetTaskBatch().GetTasks()
	if len(held) != 3 {
		t.Fatalf("a Ready for five tasks got %d with a limit of 3", len(held))
	}
	before := claimAttempts(t)
	stream.readyFor(t, 5, limitedQueue)
	waitForIdleClaims(t, before, 1)
	s.complete(t, held[0].GetId())
	if got := stream.next(t, wakeupFallback/2).GetTaskBatch().GetTasks(); len(got) != 1 {
		t.Fatalf("one task ended and the Ready that waits got %d", len(got))
	}
}

// limits.tenantMaxInFlight bounds the queues of a tenant together, with and
// without a topic, and the end of a task in one of them wakes a claim that waits
// for another.
func TestTenantCapSpansItsQueues(t *testing.T) {
	s := startWakeupServerAt(t, t.TempDir(), 2, func(cfg *config.Config) { cfg.Limits.TenantMaxInFlight = 4 })
	s.limitQueue(t, limitedQueue, map[string]any{keyMaxConsumers: 3})
	s.fill(t, limitedQueue, 5)
	others := s.fill(t, limitedOtherQueue, 5)
	capped := s.takeAll(t, limitedQueue)
	if len(capped) != 3 {
		t.Fatalf("took %d tasks of a queue with a limit of 3", len(capped))
	}
	if got := s.takeAll(t, limitedOtherQueue); len(got) != 1 {
		t.Fatalf("took %d tasks of another queue; the tenant had room for 1", len(got))
	}
	s.expectStats(t, limitedQueue, map[string]any{keyInFlight: 3, keyMaxInFlight: 3, "tenantInFlight": 4, "tenantMaxInFlight": 4})
	s.expectStats(t, limitedOtherQueue, map[string]any{keyInFlight: 1, keyMaxInFlight: nil, "tenantInFlight": 4, "tenantMaxInFlight": 4})
	waiting := s.longPoll(t, 20, limitedOtherQueue)
	s.complete(t, capped[0])
	requireDelivered(t, waiting, others...)
}

// The limit counts the tasks that were in progress when the server stopped.
func TestCapHoldsAfterARestart(t *testing.T) {
	dir := t.TempDir()
	open := func() *wakeupServer {
		return startWakeupServerAt(t, dir, 2, func(cfg *config.Config) { cfg.Limits.TenantMaxInFlight = 3 })
	}
	s := open()
	s.limitQueue(t, limitedQueue, map[string]any{keyMaxConsumers: 2})
	all := append(s.fill(t, limitedQueue, 4), s.fill(t, limitedOtherQueue, 4)...)
	held := append(s.takeAll(t, limitedQueue), s.takeAll(t, limitedOtherQueue)...)
	if len(held) != 3 {
		t.Fatalf("setup: %d tasks in progress, want 3", len(held))
	}
	s.stop()

	s = open()
	if got := s.takeAll(t, limitedQueue, limitedOtherQueue); len(got) != 0 {
		t.Fatalf("took %v over the limits after a restart", got)
	}
	s.expectStats(t, limitedQueue, map[string]any{keyInFlight: 2, keyMaxInFlight: 2, "tenantInFlight": 3})
	waiting := s.longPoll(t, 20, limitedQueue)
	s.complete(t, held[0]) // one of the queue with the limit of 2
	requireDelivered(t, waiting, all...)
}

// A server whose version is pinned below the limits, to be able to go back,
// takes the policies that the previous release takes and dispatches as it did. A
// policy with a rate has to wait. Without the pin the limits apply, also those
// that were stored before.
func TestLimitsWaitForTheClusterVersion(t *testing.T) {
	dir := t.TempDir()
	previous := int(clusterversion.DispatchLimits.Since()) - 1
	s := startWakeupServerAt(t, dir, 1, func(cfg *config.Config) { cfg.Raft.MaxClusterVersion = &previous })
	s.limitQueue(t, limitedQueue, map[string]any{keyMaxConsumers: 1})
	s.fill(t, limitedQueue, 4)
	if got := s.takeAll(t, limitedQueue); len(got) != 4 {
		t.Fatalf("took %d of 4 tasks: a limit applies at version %d", len(got), previous)
	}
	s.expectStats(t, limitedQueue, map[string]any{keyInFlight: 4, keyMaxInFlight: nil})

	rate := limitedPolicy(map[string]any{keyMaxDispatch: 0.001})
	refused := s.call(t, http.MethodPut, pathTopic(limitedOtherQueue), rate)
	if message, _ := refused.body["message"].(string); refused.status != http.StatusServiceUnavailable || refused.body["error"] != "feature_unavailable" ||
		!strings.Contains(message, "dispatch-limits") {
		t.Fatalf("a rate at version %d: status %d, %s", previous, refused.status, refused.raw)
	}
	if r := s.call(t, http.MethodGet, pathTopic(limitedOtherQueue), nil); r.status != http.StatusNotFound {
		t.Fatalf("the refused policy: status %d, %s", r.status, r.raw)
	}
	s.stop()

	s = startWakeupServerAt(t, dir, 1)
	s.fill(t, limitedQueue, 1)
	if id := s.take(t, limitedQueue); id != "" {
		t.Fatalf("took %s with four tasks in progress and a limit of 1", id)
	}
	s.expectStats(t, limitedQueue, map[string]any{keyInFlight: 4, keyMaxInFlight: 1})
	if r := s.call(t, http.MethodPut, pathTopic(limitedOtherQueue), rate); r.status != http.StatusCreated {
		t.Fatalf("a rate after the pin is gone: status %d, %s", r.status, r.raw)
	}
	s.fill(t, limitedOtherQueue, 2)
	if got := s.takeAll(t, limitedOtherQueue); len(got) != 1 {
		t.Fatalf("took %d tasks at once at a rate with a burst of 1", len(got))
	}
}

// waitClusterVersion waits until every node is at version v or a later one.
func (c *fwdCluster) waitClusterVersion(v clusterversion.Version) {
	c.t.Helper()
	wait.Until(c.t, 20*time.Second, "every node to reach the cluster version", func() bool {
		for _, n := range c.nodes {
			if n.app.ClusterReport().Current < v {
				return false
			}
		}
		return true
	})
}

// take claims one task of a queue on a node, or returns "" when there is none.
func (c *fwdCluster) take(node int, commands ...string) string {
	c.t.Helper()
	r := c.call(node, http.MethodPost, pathClaim, fwdToken, map[string]any{keyCommands: commands, fwdLease: 60}, nil)
	if r.status != http.StatusOK && r.status != http.StatusNoContent {
		c.t.Fatalf("claim of %v on %s: status %d %s", commands, c.nodes[node].id, r.status, r.raw)
	}
	id, _ := r.body[keyID].(string)
	return id
}

func (c *fwdCluster) complete(node int, id string) {
	c.t.Helper()
	r := c.call(node, http.MethodPost, pathTasks+"/"+id+"/result", fwdToken, map[string]any{keyStatus: statusCompleted, keyResult: okResult}, nil)
	c.expect(r, http.StatusOK, "", "result of "+id)
}

// limitQueue stores a policy for a queue and waits until every node has it.
func (c *fwdCluster) limitQueue(leader int, command string, limits map[string]any) {
	c.t.Helper()
	r := c.call(leader, http.MethodPut, pathTopic(command), fwdToken, limitedPolicy(limits), nil)
	c.expect(r, http.StatusCreated, "", "policy of "+command)
	for _, node := range c.others(leader) {
		wait.Until(c.t, wakeupTimeout, "the policy on "+c.nodes[node].id, func() bool {
			return c.call(node, http.MethodGet, pathTopic(command), fwdToken, nil, nil).status == http.StatusOK
		})
	}
}

// A new leader counts what the old one handed out. The nodes that do not lead
// say nothing about it.
func TestCapHoldsAfterAChangeOfLeader(t *testing.T) {
	parallelCluster(t)
	// One shard, because the leaders of two could end up on different nodes.
	c := startForwardCluster(t, fwdOptions{shards: 1, httpPeers: true, base: staticForwardConfig})
	old := c.waitLeaderOfAll(10 * time.Second)
	c.waitClusterVersion(clusterversion.DispatchLimits.Since())
	c.limitQueue(old, limitedQueue, map[string]any{keyMaxConsumers: 3})
	for range 8 {
		c.create(old, fwdToken, limitedQueue)
	}
	var held []string
	for id := c.take(old, limitedQueue); id != ""; id = c.take(old, limitedQueue) {
		held = append(held, id)
	}
	if len(held) != 3 {
		t.Fatalf("%d tasks in progress with a limit of 3", len(held))
	}
	stats := func(node int) map[string]any {
		r := c.call(node, http.MethodGet, queuePath(limitedQueue), fwdToken, nil, nil)
		c.expect(r, http.StatusOK, "", "statistics on "+c.nodes[node].id)
		return r.body
	}
	if got := stats(old); got[keyInFlight] != 3.0 || got[keyMaxInFlight] != 3.0 {
		t.Fatalf("statistics on the leader: %v", got)
	}
	for _, node := range c.others(old) {
		if got := stats(node); got[keyInFlight] != nil || got[keyMaxInFlight] != nil {
			t.Fatalf("statistics on a node that does not lead: %v", got)
		}
	}

	c.nodes[old].stop()
	next := c.waitLeaderOfAll(20 * time.Second)
	if id := c.take(next, limitedQueue); id != "" {
		t.Fatalf("the new leader handed out %s over the limit", id)
	}
	if got := stats(next); got[keyInFlight] != 3.0 || got[keyInProgress] != 3.0 {
		t.Fatalf("statistics on the new leader: %v", got)
	}
	for _, id := range held {
		c.complete(next, id)
		if c.take(next, limitedQueue) == "" {
			t.Fatal("a task ended and the new leader hands out no other")
		}
		if id := c.take(next, limitedQueue); id != "" {
			t.Fatalf("the new leader handed out %s over the limit", id)
		}
	}
}

// A cluster in which one node does not know the limits dispatches without them,
// whichever node leads.
func TestClusterAppliesNoCapsBeforeEveryNodeKnowsThem(t *testing.T) {
	previous := clusterversion.DispatchLimits.Since() - 1
	c := startForwardCluster(t, fwdOptions{shards: 1, httpPeers: true, base: staticForwardConfig, raft: func(cfg *config.RaftConfig) {
		if cfg.SelfID == topicNodeThree {
			pin := int(previous)
			cfg.MaxClusterVersion = &pin
		}
	}})
	leader := c.waitLeaderOfAll(10 * time.Second)
	c.waitClusterVersion(previous)
	c.limitQueue(leader, limitedQueue, map[string]any{keyMaxConsumers: 1})
	for range 3 {
		c.create(leader, fwdToken, limitedQueue)
	}
	for i := range 3 {
		if c.take(leader, limitedQueue) == "" {
			t.Fatalf("claim %d found nothing: a limit applies", i+1)
		}
	}
	r := c.call(leader, http.MethodGet, queuePath(limitedQueue), fwdToken, nil, nil)
	if r.body[keyInFlight] != 3.0 || r.body[keyMaxInFlight] != nil {
		t.Fatalf("statistics: %s", r.raw)
	}
}

// A claim over the rate waits and gets its task when the next token comes, not
// when it looks again on its own. The deliveries stay at the rate and the burst.
func TestThrottleSpacesOutDeliveries(t *testing.T) {
	t.Parallel()
	const rate, burst = 4, 3
	s := startWakeupServer(t, 2)
	s.limitQueue(t, limitedQueue, map[string]any{keyMaxDispatch: rate, keyDispatchBurst: burst})
	ids := s.fill(t, limitedQueue, 12)
	start := time.Now()
	delivered := func(n int) {
		t.Helper()
		if allowed := burst + rate*time.Since(start).Seconds(); float64(n) > allowed {
			t.Fatalf("%d deliveries, and %.2f are allowed after %s", n, allowed, time.Since(start))
		}
	}
	for n := range 7 {
		s.takeWaiting(t, limitedQueue, ids...)
		delivered(n + 1)
	}
	stream := s.openStream(t)
	for n := 7; n < len(ids); {
		stream.readyFor(t, 10, limitedQueue)
		got := stream.next(t, wakeupFallback/2).GetTaskBatch().GetTasks()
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
	const command, series = "limited-rate", `codeq_dispatch_throttled_total{command="limited-rate"}`
	s := startWakeupServer(t, 2)
	before := s.metric(t, series)
	// The next token is a quarter of an hour away.
	s.limitQueue(t, command, map[string]any{keyMaxDispatch: 0.001})
	s.expectStats(t, command, map[string]any{keyMaxDispatch: 0.001, "throttled": nil})
	s.fill(t, command, 2)
	s.expectStats(t, command, map[string]any{"throttled": nil})
	if len(s.takeAll(t, command)) != 1 {
		t.Fatal("a burst of one task did not deliver one")
	}
	if got := s.metric(t, series) - before; got != 1 {
		t.Fatalf("%s rose by %v with one claim that found no token", series, got)
	}
	s.expectStats(t, command, map[string]any{keyInFlight: 1, "throttled": true})
	s.limitQueue(t, command, nil)
	if len(s.takeAll(t, command)) != 1 {
		t.Fatal("the queue is throttled without a rate")
	}
	s.expectStats(t, command, map[string]any{keyMaxDispatch: nil, "throttled": nil})
}

// The metric counts the tasks in progress per command.
func TestInFlightMetricIsExposed(t *testing.T) {
	const command, series = "limited-metric", `codeq_queue_inflight{command="limited-metric"}`
	s := startWakeupServer(t, 2)
	s.limitQueue(t, command, map[string]any{keyMaxConsumers: 2})
	s.fill(t, command, 3)
	held := s.takeAll(t, command)
	if got := s.metric(t, series); got != 2 {
		t.Fatalf("%s is %v with two tasks in progress", series, got)
	}
	for _, id := range held {
		s.complete(t, id)
	}
	if got := s.metric(t, series); got != 0 {
		t.Fatalf("%s is %v with no task in progress", series, got)
	}
}

// metric returns the value of one series of GET /metrics, or zero when the
// server has not reported it yet.
func (s *wakeupServer) metric(t *testing.T, series string) float64 {
	t.Helper()
	resp, err := s.client.Get(s.url + "/metrics")
	if err != nil {
		t.Fatalf("metrics: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	text, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("metrics: %v", err)
	}
	for line := range strings.Lines(string(text)) {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), series+" "); ok {
			n, err := strconv.ParseFloat(value, 64)
			if err != nil {
				t.Fatalf("metric %s: %v", line, err)
			}
			return n
		}
	}
	return 0
}
