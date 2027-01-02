package tasks

import (
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

const keyMaxDeferrals = "maxDeferrals"

// accountedTask creates a task of command with the given limits and returns
// its ID.
func accountedTask(s *suite.Suite, command string, limits map[string]any) string {
	s.T.Helper()
	body := map[string]any{"command": command, "payload": 1}
	for key, value := range limits {
		body[key] = value
	}
	r := s.Call(http.MethodPost, "/v1/codeq/tasks", suite.StaticProducer, body)
	s.Expect(r, http.StatusAccepted, "", "create "+command)
	id, _ := r.Body["id"].(string)
	return id
}

// deliver claims the task id of command and checks the counters it comes with.
func deliver(s *suite.Suite, command, id string, attempts, deferrals int) {
	s.T.Helper()
	r := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", suite.StaticWorker, map[string]any{"commands": []string{command}})
	s.Expect(r, http.StatusOK, "", "claim "+command)
	if r.Body["id"] != id {
		s.T.Fatalf("claimed %v, want %s", r.Body["id"], id)
	}
	expectCounters(s, r.Body, attempts, deferrals, "claimed task")
}

// expectCounters compares the counters of a task. A counter that is zero is
// absent from its JSON.
func expectCounters(s *suite.Suite, task map[string]any, attempts, deferrals int, label string) {
	s.T.Helper()
	for key, want := range map[string]int{"attempts": attempts, "deferrals": deferrals} {
		if got, _ := task[key].(float64); int(got) != want {
			s.T.Fatalf("%s: %s = %v, want %d (task %v)", label, key, task[key], want, task)
		}
	}
}

func read(s *suite.Suite, id string) map[string]any {
	s.T.Helper()
	r := s.Call(http.MethodGet, "/v1/codeq/tasks/"+id, suite.StaticProducer, nil)
	s.Expect(r, http.StatusOK, "", "read "+id)
	return r.Body
}

// giveBack calls the route action for the task id as its holder and expects
// want as the answer.
func giveBack(s *suite.Suite, action, id string, body map[string]any, want string) {
	s.T.Helper()
	r := s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/"+action, suite.StaticWorker, body)
	s.Expect(r, http.StatusOK, "", action)
	if r.Raw != want {
		s.T.Fatalf("%s answered %s, want %s", action, r.Raw, want)
	}
}

// expectDelayed requires that the one task of command waits in the delayed
// set. Only a claim moves it out, so the answer does not depend on how long the
// test took to ask.
func expectDelayed(s *suite.Suite, command string) {
	s.T.Helper()
	stats := s.Call(http.MethodGet, "/v1/codeq/admin/queues/"+command, suite.StaticProducer, nil)
	s.Expect(stats, http.StatusOK, "", "queue counters")
	if stats.Body["delayed"] != float64(1) || stats.Body["ready"] != float64(0) {
		s.T.Fatalf("queue counters %s, want the task delayed", stats.Raw)
	}
}

func TestDeliveryAccountingE2E(t *testing.T) {
	t.Parallel()
	s := suite.New(t)
	t.Run("maxAttempts is the number of deliveries", func(t *testing.T) { s.T = t; attemptsAreDeliveries(s) })
	t.Run("a deferred delivery does not count", func(t *testing.T) { s.T = t; deferralsAreNotDeliveries(s) })
	t.Run("past maxDeferrals it counts", func(t *testing.T) { s.T = t; deferPastTheBound(s) })
	t.Run("who may defer", func(t *testing.T) { s.T = t; deferRefusals(s) })
	t.Run("every failed task is dead-lettered", func(t *testing.T) { s.T = t; failuresAreDeadLettered(s) })
	t.Run("a worker can leave out the body", func(t *testing.T) { s.T = t; withoutABody(s) })
	t.Run("a heartbeat says when the lease ends", func(t *testing.T) { s.T = t; heartbeatMovesTheLease(s) })
}

// heartbeatMovesTheLease: the answer has the end of the lease that the task shows
// from then on.
func heartbeatMovesTheLease(s *suite.Suite) {
	const command, until = "long-run", "leaseUntil"
	id := accountedTask(s, command, nil)
	deliver(s, command, id, 1, 0)
	before, _ := read(s, id)[until].(string)
	r := s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/heartbeat", suite.StaticWorker, map[string]any{"extendSeconds": 1200})
	s.Expect(r, http.StatusOK, "", "heartbeat")
	if after, _ := r.Body[until].(string); after <= before || after != read(s, id)[until] {
		s.T.Fatalf("the heartbeat answers %s; the lease ended at %s and the task says %v now", r.Raw, before, read(s, id)[until])
	}
}

// withoutABody: a claim, a heartbeat, a nack and a defer without a body do what
// they do with an empty object. The claim is for the commands of the token.
func withoutABody(s *suite.Suite) {
	const command = "no-body"
	worker := s.WorkerToken("local-tenant", "terse-worker", command)
	id := accountedTask(s, command, nil)
	for i, action := range []struct{ name, want string }{
		{"nack", `{"status":"requeued","delaySeconds":0}`},
		{"defer", `{"status":"deferred","delaySeconds":0,"deferrals":1}`},
	} {
		claimed := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", worker, nil)
		s.Expect(claimed, http.StatusOK, "", "claim without a body")
		if claimed.Body["id"] != id {
			s.T.Fatalf("claimed %s, want the task %s", claimed.Raw, id)
		}
		expectCounters(s, claimed.Body, i+1, 0, "claimed task")
		s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/heartbeat", worker, nil), http.StatusOK, "", "heartbeat without a body")
		if r := s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/"+action.name, worker, nil); r.Status != http.StatusOK || r.Raw != action.want {
			s.T.Fatalf("%s without a body answered %d %s, want %s", action.name, r.Status, r.Raw, action.want)
		}
	}
}

func attemptsAreDeliveries(s *suite.Suite) {
	const command = "count-deliveries"
	id := accountedTask(s, command, map[string]any{"maxAttempts": 3})
	for delivery := 1; delivery <= 3; delivery++ {
		deliver(s, command, id, delivery, 0)
		want := `{"status":"requeued","delaySeconds":0}`
		if delivery == 3 {
			want = `{"status":"dlq","delaySeconds":0}`
		}
		giveBack(s, "nack", id, map[string]any{"reason": "boom"}, want)
	}
	task := read(s, id)
	expectCounters(s, task, 3, 0, "dead-lettered task")
	if task["status"] != "FAILED" || task["error"] != "boom" {
		s.T.Fatalf("dead-lettered task: %v", task)
	}
}

func deferralsAreNotDeliveries(s *suite.Suite) {
	const command, deferrals = "defer-then-complete", 3
	series := `codeq_task_deferred_total{command="` + command + `"}`
	before := s.Metric(series)
	id := accountedTask(s, command, map[string]any{"maxAttempts": 1})
	for i := range deferrals {
		deliver(s, command, id, 1, i)
		giveBack(s, "defer", id, map[string]any{"delaySeconds": 0, "reason": "no room"},
			`{"status":"deferred","delaySeconds":0,"deferrals":`+strconv.Itoa(i+1)+`}`)
		expectCounters(s, read(s, id), 0, i+1, "waiting task")
	}
	// Abandon is a deferral without a delay and keeps its answer.
	deliver(s, command, id, 1, deferrals)
	giveBack(s, "abandon", id, nil, `{"status":"requeued"}`)

	deliver(s, command, id, 1, deferrals+1)
	done := s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/result", suite.StaticWorker, map[string]any{"status": "COMPLETED", "result": suite.OkResult})
	s.Expect(done, http.StatusOK, "", "complete")
	task := read(s, id)
	expectCounters(s, task, 1, deferrals+1, "completed task")
	if task["status"] != "COMPLETED" {
		s.T.Fatalf("completed task: %v", task)
	}
	if grew := s.Metric(series) - before; grew != deferrals+1 {
		s.T.Fatalf("%s grew by %v, want %d", series, grew, deferrals+1)
	}

	// A delay hides the task until it is over. The suite's maximum backoff,
	// 3 seconds, bounds it as it bounds the delay of a nack.
	id = accountedTask(s, command, nil)
	deliver(s, command, id, 1, 0)
	giveBack(s, "defer", id, map[string]any{"delaySeconds": 86400}, `{"status":"deferred","delaySeconds":3,"deferrals":1}`)
	expectDelayed(s, command)
	late := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", suite.StaticWorker, map[string]any{"commands": []string{command}, "waitSeconds": 20})
	s.Expect(late, http.StatusOK, "", "claim that waits for the delay")
	expectCounters(s, late.Body, 1, 1, "task claimed after its delay")
}

func deferPastTheBound(s *suite.Suite) {
	const command = "defer-bound"
	id := accountedTask(s, command, map[string]any{"maxAttempts": 2, keyMaxDeferrals: 1})
	deliver(s, command, id, 1, 0)
	giveBack(s, "defer", id, map[string]any{}, `{"status":"deferred","delaySeconds":0,"deferrals":1}`)
	deliver(s, command, id, 1, 1)
	giveBack(s, "defer", id, map[string]any{}, `{"status":"requeued","delaySeconds":0,"deferrals":1}`)
	deliver(s, command, id, 2, 1)
	giveBack(s, "defer", id, map[string]any{}, `{"status":"dlq","delaySeconds":0,"deferrals":1}`)
	task := read(s, id)
	if task["status"] != "FAILED" || task["error"] != "MAX_DEFERRALS" || task[keyMaxDeferrals] != float64(1) {
		s.T.Fatalf("task without deferrals and attempts left: %v; want it dead-lettered with MAX_DEFERRALS", task)
	}

	batch := s.Call(http.MethodPost, "/v1/codeq/tasks/batch", suite.StaticProducer, map[string]any{"tasks": []any{
		map[string]any{"command": command, "payload": 1, keyMaxDeferrals: 5},
		map[string]any{"command": command, "payload": 1, keyMaxDeferrals: -1},
	}})
	s.Expect(batch, http.StatusOK, "", "batch create")
	items, _ := batch.Body["results"].([]any)
	if len(items) != 2 {
		s.T.Fatalf("batch create: %s", batch.Raw)
	}
	kept, _ := items[0].(map[string]any)["task"].(map[string]any)
	refused, _ := items[1].(map[string]any)
	if kept[keyMaxDeferrals] != float64(5) || refused["error"] != "invalid_request" {
		s.T.Fatalf("batch create: %s; want maxDeferrals 5 kept and -1 refused", batch.Raw)
	}
}

func deferRefusals(s *suite.Suite) {
	const command = "defer-refused"
	id := accountedTask(s, command, nil)
	path := "/v1/codeq/tasks/" + id + "/defer"
	body := map[string]any{"delaySeconds": 0}
	s.Expect(s.Call(http.MethodPost, path, suite.StaticWorker, body), http.StatusConflict, "task_not_in_progress", "defer of a task nobody holds")
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/00000000-0000-4000-8000-00000000dead/defer", suite.StaticWorker, body), http.StatusNotFound, "task_not_found", "defer of an unknown task")
	s.Expect(s.Call(http.MethodPost, path, "wrong", body), http.StatusUnauthorized, "", "defer without a valid token")

	deliver(s, command, id, 1, 0)
	before := s.Call(http.MethodGet, "/v1/codeq/tasks/"+id, suite.StaticProducer, nil)
	other := s.WorkerToken("local-tenant", "another-worker")
	s.Expect(s.Call(http.MethodPost, path, other, body), http.StatusForbidden, "not_lease_owner", "defer by another worker of the tenant")
	now := time.Now().Unix()
	noNack := s.Sign(map[string]any{
		"iss": "https://identity.binding.test", "aud": "codeq-worker", "sub": "platform-worker", "tid": "local-tenant",
		"scope": "codeq:claim codeq:abandon codeq:result", "eventTypes": []string{"*"}, "iat": now - 5, "exp": now + 295,
	})
	s.Expect(s.Call(http.MethodPost, path, noNack, body), http.StatusForbidden, "", "defer without the scope codeq:nack")
	s.Expect(s.Call(http.MethodPost, path, suite.StaticWorker, map[string]any{"delaySeconds": "soon"}), http.StatusBadRequest, "invalid_request", "malformed delay")
	if after := s.Call(http.MethodGet, "/v1/codeq/tasks/"+id, suite.StaticProducer, nil); after.Raw != before.Raw {
		s.T.Fatalf("a refused defer changed the task:\n before %s\n after  %s", before.Raw, after.Raw)
	}
	giveBack(s, "defer", id, body, `{"status":"deferred","delaySeconds":0,"deferrals":1}`)
}

// failuresAreDeadLettered: a task its worker failed, through a result alone or
// in a batch or with a nack that is not retryable, is listed, counted and
// requeued like one whose attempts ran out.
func failuresAreDeadLettered(s *suite.Suite) {
	failedResult := func(id string) suite.ApiResult {
		return s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/result", suite.StaticWorker, map[string]any{"status": "FAILED", "error": "no such order"})
	}
	// The counters belong to the process, so they also have what this test counted when
	// it ran before. It looks at what it adds.
	failed := map[string]string{
		"fail-result":        `codeq_task_completed_total{command="fail-result",reason="FAILED_RESULT",status="FAILED"}`,
		"fail-not-retryable": `codeq_task_completed_total{command="fail-not-retryable",reason="NOT_RETRYABLE",status="FAILED"}`,
	}
	before := map[string]float64{}
	for command, series := range failed {
		before[command] = s.Metric(series)
	}
	for command, fail := range map[string]func(id string) suite.ApiResult{
		"fail-result": failedResult,
		"fail-batch-result": func(id string) suite.ApiResult {
			return s.Call(http.MethodPost, "/v1/codeq/tasks/batch/results", suite.StaticWorker, map[string]any{"results": []any{
				map[string]any{"taskId": id, "status": "FAILED", "error": "no such order"},
			}})
		},
		"fail-not-retryable": func(id string) suite.ApiResult {
			r := s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/nack", suite.StaticWorker, map[string]any{"retryable": false, "reason": "no such order"})
			if r.Raw != `{"status":"dlq","delaySeconds":0}` {
				s.T.Fatalf("nack with retryable false answered %d %s", r.Status, r.Raw)
			}
			return r
		},
	} {
		queue := "/v1/codeq/admin/queues/" + command
		id := accountedTask(s, command, map[string]any{"maxAttempts": 5})
		for by, requeue := range map[string]string{"one task": suite.PathAdminTask(id) + "/requeue", "the queue": queue + "/dlq/requeue"} {
			deliver(s, command, id, 1, 0) // four deliveries left
			s.Expect(fail(id), http.StatusOK, "", command)

			listed := s.Call(http.MethodGet, queue+"/tasks?state=dlq", suite.StaticProducer, nil)
			s.Expect(listed, http.StatusOK, "", "list the dead letters")
			dead, _ := listed.Body["tasks"].([]any)
			if len(dead) != 1 {
				s.T.Fatalf("%s: state=dlq lists %s, want the failed task", command, listed.Raw)
			}
			task, _ := dead[0].(map[string]any)
			if task["id"] != id || task["status"] != "FAILED" || task["error"] != "no such order" {
				s.T.Fatalf("%s: listed %v", command, task)
			}
			stats := s.Call(http.MethodGet, queue, suite.StaticProducer, nil)
			if stats.Body["dlq"] != float64(1) || stats.Body["inProgress"] != float64(0) {
				s.T.Fatalf("%s: queue counters %s, want one dead letter", command, stats.Raw)
			}

			s.Expect(s.Call(http.MethodPost, requeue, suite.StaticProducer, nil), http.StatusOK, "", "requeue "+by)
			fresh := read(s, id)
			expectCounters(s, fresh, 0, 0, "requeued task")
			if fresh["status"] != "PENDING" || fresh["error"] != nil {
				s.T.Fatalf("%s: after the requeue of %s the task is %v", command, by, fresh)
			}
			s.Expect(s.Call(http.MethodGet, "/v1/codeq/tasks/"+id+"/result", suite.StaticProducer, nil), http.StatusNotFound, "not_found", "result after the requeue")
		}
	}
	// The completion counter tells the failures apart.
	for command, series := range failed {
		if got := s.Metric(series) - before[command]; got != 2 {
			s.T.Fatalf("%s rose by %v, want 2", series, got)
		}
	}
}

// TestExpiredLastLeaseCallsTheWebhook: a worker died with the last delivery of a task, and
// its lease ended while the server was down. After the restart a claim is the first to see
// it: the reaper sweeps for the first time two seconds later. The producer is told as if the
// reaper had found the task (#762).
func TestExpiredLastLeaseCallsTheWebhook(t *testing.T) {
	t.Parallel()
	const command = "expired-last-lease"
	hooks, hookURL := newCallbacks(t)
	s := suite.New(t)
	id := accountedTask(s, command, map[string]any{"maxAttempts": 1, "webhook": hookURL})
	held := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", suite.StaticWorker, map[string]any{"commands": []string{command}, "leaseSeconds": 1})
	s.Expect(held, http.StatusOK, "", "claim")
	ends, err := time.Parse(time.RFC3339, held.Body["leaseUntil"].(string))
	if err != nil {
		t.Fatal(err)
	}
	s.Node.Halt()
	wait.Until(t, suite.WakeupTimeout, "the lease to end", func() bool { return time.Now().After(ends) })
	s.Node.Start()
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/claim", suite.StaticWorker, map[string]any{"commands": []string{command}}), http.StatusNoContent, "", "claim")
	expectEnd(s, hooks, id, "FAILED", "LEASE_EXPIRED")
}

// TestAWaiterForTheResultHearsOfTheDeadLetter: a task whose last delivery came
// back, or whose last lease ran out, gets no result from a worker. Whoever waits
// for one is told how the task ended, as soon as it has, and whoever asks later is
// told the same.
func TestAWaiterForTheResultHearsOfTheDeadLetter(t *testing.T) {
	t.Parallel()
	const command = "dead-letter-awaited"
	hooks, hookURL := newCallbacks(t)
	s := suite.New(t)
	for reason, end := range map[string]func(id string){
		"boom": func(id string) {
			giveBack(s, "nack", id, map[string]any{"reason": "boom"}, `{"status":"dlq","delaySeconds":0}`)
		},
		"NOT_RETRYABLE": func(id string) {
			giveBack(s, "nack", id, map[string]any{"retryable": false}, `{"status":"dlq","delaySeconds":0}`)
		},
		"LEASE_EXPIRED": func(id string) { letLeaseEnd(s, id) },
	} {
		id := accountedTask(s, command, map[string]any{"maxAttempts": 1, "webhook": hookURL})
		deliver(s, command, id, 1, 0)
		path := "/v1/codeq/tasks/" + id + "/result"
		s.Expect(s.Call(http.MethodGet, path, suite.StaticProducer, nil), http.StatusNotFound, "not_found", "result of a task in progress")
		answer := make(chan suite.ApiResult, 1)
		go func() {
			defer close(answer)
			answer <- s.Call(http.MethodGet, path+"?waitSeconds=30", suite.StaticProducer, nil)
		}()
		end(id)
		waited := <-answer
		s.Expect(waited, http.StatusOK, "", "wait for the result")
		if later := s.Call(http.MethodGet, path, suite.StaticProducer, nil); later.Raw != waited.Raw {
			t.Errorf("the waiter was answered %s, and a later read %s", waited.Raw, later.Raw)
		}
		expectEnd(s, hooks, id, "FAILED", reason)
	}
}

// TestNackBackoffE2E: with "backoff": true the server chooses the delay from
// its policy and the attempts, answers the one it applied and holds the task
// for that long.
func TestNackBackoffE2E(t *testing.T) {
	t.Parallel()
	s := suite.With(t, func(cfg *node.Settings) {
		cfg.BackoffPolicy, cfg.BackoffBaseSeconds, cfg.BackoffMaxSeconds = "exponential", 1, 3
	})
	const command = "nack-backoff"
	id := accountedTask(s, command, map[string]any{"maxAttempts": 3})
	deliver(s, command, id, 1, 0)
	both := s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/nack", suite.StaticWorker, map[string]any{"backoff": true, "delaySeconds": 1})
	s.Expect(both, http.StatusBadRequest, "invalid_request", "backoff with a delay")
	expectCounters(s, read(s, id), 1, 0, "task after the refused nack")

	// 1 * 2^1 seconds after the first attempt.
	giveBack(s, "nack", id, map[string]any{"backoff": true, "delaySeconds": 0}, `{"status":"requeued","delaySeconds":2}`)
	expectDelayed(s, command)
	late := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", suite.StaticWorker, map[string]any{"commands": []string{command}, "waitSeconds": 20})
	s.Expect(late, http.StatusOK, "", "claim that waits for the backoff")
	expectCounters(s, late.Body, 2, 0, "task claimed after its backoff")
	// 1 * 2^2 is over the maximum.
	giveBack(s, "nack", id, map[string]any{"backoff": true}, `{"status":"requeued","delaySeconds":3}`)
}

// TestLeaderForward_DeferThroughFollower sends defers to the followers of a
// three-node cluster. Each one is applied once, by the leader, and every node
// ends with the same counters.
func TestLeaderForward_DeferThroughFollower(t *testing.T) {
	t.Parallel()
	c := suite.StartTrio(t, suite.TrioOptions{Shards: 1, HTTPPeers: true, Base: suite.OneToken})
	leader := c.WaitLeaderOfAll(10 * time.Second)
	f := c.Others(leader)

	r := c.Call(f[0], http.MethodPost, "/v1/codeq/tasks", "dev-token", map[string]any{"command": "GENERATE_MASTER", "payload": 1, "maxAttempts": 1, keyMaxDeferrals: 2}, nil)
	c.Expect(r, http.StatusAccepted, "", "create via follower")
	id, _ := r.Body["id"].(string)
	path := "/v1/codeq/tasks/" + id

	// Two deferrals, one through each follower, then one past the bound.
	for i, want := range []string{
		`{"status":"deferred","delaySeconds":0,"deferrals":1}`,
		`{"status":"deferred","delaySeconds":0,"deferrals":2}`,
		`{"status":"dlq","delaySeconds":0,"deferrals":2}`,
	} {
		r = c.Claim(f[i%2], "dev-token", 0)
		c.Expect(r, http.StatusOK, "", "claim via follower")
		if r.Body["id"] != id || r.Body["attempts"] != float64(1) {
			t.Fatalf("claim %d: %s; want task %s on its first attempt", i+1, r.Raw, id)
		}
		r = c.Call(f[(i+1)%2], http.MethodPost, path+"/defer", "dev-token", map[string]any{"delaySeconds": 0, "reason": "no room"}, nil)
		c.Expect(r, http.StatusOK, "", "defer via follower")
		if r.Raw != want {
			t.Fatalf("defer %d via follower answered %s, want %s", i+1, r.Raw, want)
		}
	}
	c.Expect(c.Call(f[0], http.MethodPost, path+"/defer", "dev-token", map[string]any{}, nil), http.StatusConflict, "task_not_in_progress", "defer of the dead-lettered task via follower")

	for i, node := range c.Nodes {
		wait.Until(t, wait.DefaultTimeout, node.ID+" to hold the dead-lettered task with 2 deferrals and 1 attempt", func() bool {
			task := c.Call(i, http.MethodGet, path, "dev-token", nil, nil).Body
			return task["status"] == "FAILED" && task["error"] == "MAX_DEFERRALS" && task["deferrals"] == float64(2) && task["attempts"] == float64(1)
		})
	}
}
