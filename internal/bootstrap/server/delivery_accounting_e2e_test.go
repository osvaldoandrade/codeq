package server

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// ADR 0016 through the production router: what a delivery is, how a worker
// gives one back, and what the counters of the task say about it.

const (
	keyAttempts     = "attempts"
	keyMaxAttempts  = "maxAttempts"
	keyDeferrals    = "deferrals"
	keyMaxDeferrals = "maxDeferrals"
	keyError        = "error"
	keyReason       = "reason"
	statusFailed    = "FAILED"
)

// accountedTask creates a task of command with the given limits and returns
// its ID.
func (s *bindingSuite) accountedTask(command string, limits map[string]any) string {
	s.t.Helper()
	body := map[string]any{keyCommand: command, keyPayload: 1}
	for key, value := range limits {
		body[key] = value
	}
	r := s.call(http.MethodPost, pathTasks, staticProducerTok, body)
	s.expect(r, http.StatusAccepted, "", "create "+command)
	id, _ := r.body[keyID].(string)
	return id
}

// deliver claims the task id of command and checks the counters it comes with.
func (s *bindingSuite) deliver(command, id string, attempts, deferrals int) {
	s.t.Helper()
	r := s.call(http.MethodPost, pathClaim, staticWorkerTok, map[string]any{keyCommands: []string{command}})
	s.expect(r, http.StatusOK, "", "claim "+command)
	if r.body[keyID] != id {
		s.t.Fatalf("claimed %v, want %s", r.body[keyID], id)
	}
	s.expectCounters(r.body, attempts, deferrals, "claimed task")
}

// expectCounters compares the counters of a task. A counter that is zero is
// absent from its JSON.
func (s *bindingSuite) expectCounters(task map[string]any, attempts, deferrals int, label string) {
	s.t.Helper()
	for key, want := range map[string]int{keyAttempts: attempts, keyDeferrals: deferrals} {
		if got, _ := task[key].(float64); int(got) != want {
			s.t.Fatalf("%s: %s = %v, want %d (task %v)", label, key, task[key], want, task)
		}
	}
}

func (s *bindingSuite) read(id string) map[string]any {
	s.t.Helper()
	r := s.call(http.MethodGet, pathTasks+"/"+id, staticProducerTok, nil)
	s.expect(r, http.StatusOK, "", "read "+id)
	return r.body
}

// giveBack calls the route action for the task id as its holder and expects
// want as the answer.
func (s *bindingSuite) giveBack(action, id string, body map[string]any, want string) {
	s.t.Helper()
	r := s.call(http.MethodPost, pathTasks+"/"+id+"/"+action, staticWorkerTok, body)
	s.expect(r, http.StatusOK, "", action)
	if r.raw != want {
		s.t.Fatalf("%s answered %s, want %s", action, r.raw, want)
	}
}

// metric returns the value of one series of GET /metrics, or 0 when it is not
// there yet.
func (s *bindingSuite) metric(series string) float64 {
	s.t.Helper()
	r := s.call(http.MethodGet, "/metrics", "", nil)
	s.expect(r, http.StatusOK, "", "metrics")
	for line := range strings.Lines(r.raw) {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), series+" "); ok {
			n, err := strconv.ParseFloat(value, 64)
			if err != nil {
				s.t.Fatalf("metric %s: %v", line, err)
			}
			return n
		}
	}
	return 0
}

func TestDeliveryAccountingE2E(t *testing.T) {
	s := newBindingSuite(t)
	t.Run("maxAttempts is the number of deliveries", func(t *testing.T) { s.t = t; s.attemptsAreDeliveries() })
	t.Run("a deferred delivery does not count", func(t *testing.T) { s.t = t; s.deferralsAreNotDeliveries() })
	t.Run("past maxDeferrals it counts", func(t *testing.T) { s.t = t; s.deferPastTheBound() })
	t.Run("who may defer", func(t *testing.T) { s.t = t; s.deferRefusals() })
}

func (s *bindingSuite) attemptsAreDeliveries() {
	const command = "count-deliveries"
	id := s.accountedTask(command, map[string]any{keyMaxAttempts: 3})
	for delivery := 1; delivery <= 3; delivery++ {
		s.deliver(command, id, delivery, 0)
		want := `{"status":"requeued","delaySeconds":0}`
		if delivery == 3 {
			want = `{"status":"dlq","delaySeconds":0}`
		}
		s.giveBack("nack", id, map[string]any{keyReason: "boom"}, want)
	}
	task := s.read(id)
	s.expectCounters(task, 3, 0, "dead-lettered task")
	if task[keyStatus] != statusFailed || task[keyError] != "boom" {
		s.t.Fatalf("dead-lettered task: %v", task)
	}
}

func (s *bindingSuite) deferralsAreNotDeliveries() {
	const command, deferrals = "defer-then-complete", 3
	series := `codeq_task_deferred_total{command="` + command + `"}`
	before := s.metric(series)
	id := s.accountedTask(command, map[string]any{keyMaxAttempts: 1})
	for i := range deferrals {
		s.deliver(command, id, 1, i)
		s.giveBack("defer", id, map[string]any{fwdDelay: 0, keyReason: "no room"},
			`{"status":"deferred","delaySeconds":0,"deferrals":`+strconv.Itoa(i+1)+`}`)
		s.expectCounters(s.read(id), 0, i+1, "waiting task")
	}
	// Abandon is a deferral without a delay and keeps its answer.
	s.deliver(command, id, 1, deferrals)
	s.giveBack("abandon", id, nil, `{"status":"requeued"}`)

	s.deliver(command, id, 1, deferrals+1)
	done := s.call(http.MethodPost, pathTasks+"/"+id+"/result", staticWorkerTok, map[string]any{keyStatus: statusCompleted, keyResult: okResult})
	s.expect(done, http.StatusOK, "", "complete")
	task := s.read(id)
	s.expectCounters(task, 1, deferrals+1, "completed task")
	if task[keyStatus] != statusCompleted {
		s.t.Fatalf("completed task: %v", task)
	}
	if grew := s.metric(series) - before; grew != deferrals+1 {
		s.t.Fatalf("%s grew by %v, want %d", series, grew, deferrals+1)
	}

	// A delay hides the task until it is over. The suite's maximum backoff,
	// 3 seconds, bounds it as it bounds the delay of a nack.
	id = s.accountedTask(command, nil)
	s.deliver(command, id, 1, 0)
	s.giveBack("defer", id, map[string]any{fwdDelay: 86400}, `{"status":"deferred","delaySeconds":3,"deferrals":1}`)
	early := s.call(http.MethodPost, pathClaim, staticWorkerTok, map[string]any{keyCommands: []string{command}})
	s.expect(early, http.StatusNoContent, "", "claim before the delay is over")
	late := s.call(http.MethodPost, pathClaim, staticWorkerTok, map[string]any{keyCommands: []string{command}, "waitSeconds": 20})
	s.expect(late, http.StatusOK, "", "claim that waits for the delay")
	s.expectCounters(late.body, 1, 1, "task claimed after its delay")
}

func (s *bindingSuite) deferPastTheBound() {
	const command = "defer-bound"
	id := s.accountedTask(command, map[string]any{keyMaxAttempts: 2, keyMaxDeferrals: 1})
	s.deliver(command, id, 1, 0)
	s.giveBack("defer", id, map[string]any{}, `{"status":"deferred","delaySeconds":0,"deferrals":1}`)
	s.deliver(command, id, 1, 1)
	s.giveBack("defer", id, map[string]any{}, `{"status":"requeued","delaySeconds":0,"deferrals":1}`)
	s.deliver(command, id, 2, 1)
	s.giveBack("defer", id, map[string]any{}, `{"status":"dlq","delaySeconds":0,"deferrals":1}`)
	task := s.read(id)
	if task[keyStatus] != statusFailed || task[keyError] != "MAX_DEFERRALS" || task[keyMaxDeferrals] != float64(1) {
		s.t.Fatalf("task without deferrals and attempts left: %v; want it dead-lettered with MAX_DEFERRALS", task)
	}

	batch := s.call(http.MethodPost, pathTasks+"/batch", staticProducerTok, map[string]any{keyTasks: []any{
		map[string]any{keyCommand: command, keyPayload: 1, keyMaxDeferrals: 5},
		map[string]any{keyCommand: command, keyPayload: 1, keyMaxDeferrals: -1},
	}})
	s.expect(batch, http.StatusOK, "", "batch create")
	items, _ := batch.body[keyResults].([]any)
	if len(items) != 2 {
		s.t.Fatalf("batch create: %s", batch.raw)
	}
	kept, _ := items[0].(map[string]any)["task"].(map[string]any)
	refused, _ := items[1].(map[string]any)
	if kept[keyMaxDeferrals] != float64(5) || refused[keyError] != "invalid_request" {
		s.t.Fatalf("batch create: %s; want maxDeferrals 5 kept and -1 refused", batch.raw)
	}
}

func (s *bindingSuite) deferRefusals() {
	const command = "defer-refused"
	id := s.accountedTask(command, nil)
	path := pathTasks + "/" + id + "/defer"
	body := map[string]any{fwdDelay: 0}
	s.expect(s.call(http.MethodPost, path, staticWorkerTok, body), http.StatusConflict, "task_not_in_progress", "defer of a task nobody holds")
	s.expect(s.call(http.MethodPost, pathTasks+"/"+missingID+"/defer", staticWorkerTok, body), http.StatusNotFound, "task_not_found", "defer of an unknown task")
	s.expect(s.call(http.MethodPost, path, "wrong", body), http.StatusUnauthorized, "", "defer without a valid token")

	s.deliver(command, id, 1, 0)
	before := s.call(http.MethodGet, pathTasks+"/"+id, staticProducerTok, nil)
	other := s.workerToken("local-tenant", "another-worker")
	s.expect(s.call(http.MethodPost, path, other, body), http.StatusForbidden, "not_lease_owner", "defer by another worker of the tenant")
	now := time.Now().Unix()
	noNack := s.sign(map[string]any{
		claimIssuer: bindingIssuer, claimAudience: topicTestWorkerAudience, claimSubject: "codecloud-worker", "tid": "local-tenant",
		claimScope: "codeq:claim codeq:abandon codeq:result", claimEventTypes: []string{"*"}, claimIssuedAt: now - 5, claimExpiry: now + 295,
	})
	s.expect(s.call(http.MethodPost, path, noNack, body), http.StatusForbidden, "", "defer without the scope codeq:nack")
	s.expect(s.call(http.MethodPost, path, staticWorkerTok, map[string]any{fwdDelay: "soon"}), http.StatusBadRequest, "invalid_request", "malformed delay")
	if after := s.call(http.MethodGet, pathTasks+"/"+id, staticProducerTok, nil); after.raw != before.raw {
		s.t.Fatalf("a refused defer changed the task:\n before %s\n after  %s", before.raw, after.raw)
	}
	s.giveBack("defer", id, body, `{"status":"deferred","delaySeconds":0,"deferrals":1}`)
}

// TestLeaderForward_DeferThroughFollower sends defers to the followers of a
// three-node cluster. Each one is applied once, by the leader, and every node
// ends with the same counters.
func TestLeaderForward_DeferThroughFollower(t *testing.T) {
	c := startForwardCluster(t, fwdOptions{shards: 1, httpPeers: true, base: staticForwardConfig})
	leader := c.waitLeaderOfAll(10 * time.Second)
	f := c.others(leader)

	r := c.call(f[0], http.MethodPost, pathTasks, fwdToken, map[string]any{keyCommand: fwdCommand, keyPayload: 1, keyMaxAttempts: 1, keyMaxDeferrals: 2}, nil)
	c.expect(r, http.StatusAccepted, "", "create via follower")
	id, _ := r.body[keyID].(string)
	path := pathTasks + "/" + id

	// Two deferrals, one through each follower, then one past the bound.
	for i, want := range []string{
		`{"status":"deferred","delaySeconds":0,"deferrals":1}`,
		`{"status":"deferred","delaySeconds":0,"deferrals":2}`,
		`{"status":"dlq","delaySeconds":0,"deferrals":2}`,
	} {
		r = c.claim(f[i%2], fwdToken, 0)
		c.expect(r, http.StatusOK, "", "claim via follower")
		if r.body[keyID] != id || r.body[keyAttempts] != float64(1) {
			t.Fatalf("claim %d: %s; want task %s on its first attempt", i+1, r.raw, id)
		}
		r = c.call(f[(i+1)%2], http.MethodPost, path+"/defer", fwdToken, map[string]any{fwdDelay: 0, keyReason: "no room"}, nil)
		c.expect(r, http.StatusOK, "", "defer via follower")
		if r.raw != want {
			t.Fatalf("defer %d via follower answered %s, want %s", i+1, r.raw, want)
		}
	}
	c.expect(c.call(f[0], http.MethodPost, path+"/defer", fwdToken, map[string]any{}, nil), http.StatusConflict, "task_not_in_progress", "defer of the dead-lettered task via follower")

	for i, node := range c.nodes {
		wait.Until(t, wait.DefaultTimeout, node.id+" to hold the dead-lettered task with 2 deferrals and 1 attempt", func() bool {
			task := c.call(i, http.MethodGet, path, fwdToken, nil, nil).body
			return task[keyStatus] == statusFailed && task[keyError] == "MAX_DEFERRALS" && task[keyDeferrals] == float64(2) && task[keyAttempts] == float64(1)
		})
	}
}
