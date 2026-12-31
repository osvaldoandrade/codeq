package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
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

// expectDelayed requires that the one task of command waits in the delayed
// set. Only a claim moves it out, so the answer does not depend on how long the
// test took to ask.
func (s *bindingSuite) expectDelayed(command string) {
	s.t.Helper()
	stats := s.call(http.MethodGet, pathAdminQueues+"/"+command, staticProducerTok, nil)
	s.expect(stats, http.StatusOK, "", "queue counters")
	if stats.body["delayed"] != float64(1) || stats.body["ready"] != float64(0) {
		s.t.Fatalf("queue counters %s, want the task delayed", stats.raw)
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
	t.Parallel()
	s := newBindingSuite(t)
	t.Run("maxAttempts is the number of deliveries", func(t *testing.T) { s.t = t; s.attemptsAreDeliveries() })
	t.Run("a deferred delivery does not count", func(t *testing.T) { s.t = t; s.deferralsAreNotDeliveries() })
	t.Run("past maxDeferrals it counts", func(t *testing.T) { s.t = t; s.deferPastTheBound() })
	t.Run("who may defer", func(t *testing.T) { s.t = t; s.deferRefusals() })
	t.Run("every failed task is dead-lettered", func(t *testing.T) { s.t = t; s.failuresAreDeadLettered() })
	t.Run("a worker can leave out the body", func(t *testing.T) { s.t = t; s.withoutABody() })
	t.Run("a heartbeat says when the lease ends", func(t *testing.T) { s.t = t; s.heartbeatMovesTheLease() })
}

// heartbeatMovesTheLease: the answer has the end of the lease that the task shows
// from then on.
func (s *bindingSuite) heartbeatMovesTheLease() {
	const command, until = "long-run", "leaseUntil"
	id := s.accountedTask(command, nil)
	s.deliver(command, id, 1, 0)
	before, _ := s.read(id)[until].(string)
	r := s.call(http.MethodPost, pathTasks+"/"+id+"/heartbeat", staticWorkerTok, map[string]any{fwdExtend: 1200})
	s.expect(r, http.StatusOK, "", "heartbeat")
	if after, _ := r.body[until].(string); after <= before || after != s.read(id)[until] {
		s.t.Fatalf("the heartbeat answers %s; the lease ended at %s and the task says %v now", r.raw, before, s.read(id)[until])
	}
}

// withoutABody: a claim, a heartbeat, a nack and a defer without a body do what
// they do with an empty object. The claim is for the commands of the token.
func (s *bindingSuite) withoutABody() {
	const command = "no-body"
	worker := s.workerToken(suiteTenant, "terse-worker", command)
	id := s.accountedTask(command, nil)
	for i, action := range []struct{ name, want string }{
		{"nack", `{"status":"requeued","delaySeconds":0}`},
		{"defer", `{"status":"deferred","delaySeconds":0,"deferrals":1}`},
	} {
		claimed := s.call(http.MethodPost, pathClaim, worker, nil)
		s.expect(claimed, http.StatusOK, "", "claim without a body")
		if claimed.body[keyID] != id {
			s.t.Fatalf("claimed %s, want the task %s", claimed.raw, id)
		}
		s.expectCounters(claimed.body, i+1, 0, "claimed task")
		s.expect(s.call(http.MethodPost, pathTasks+"/"+id+"/heartbeat", worker, nil), http.StatusOK, "", "heartbeat without a body")
		if r := s.call(http.MethodPost, pathTasks+"/"+id+"/"+action.name, worker, nil); r.status != http.StatusOK || r.raw != action.want {
			s.t.Fatalf("%s without a body answered %d %s, want %s", action.name, r.status, r.raw, action.want)
		}
	}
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
	s.expectDelayed(command)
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

// failuresAreDeadLettered: a task its worker failed, through a result alone or
// in a batch or with a nack that is not retryable, is listed, counted and
// requeued like one whose attempts ran out.
func (s *bindingSuite) failuresAreDeadLettered() {
	failedResult := func(id string) apiResult {
		return s.call(http.MethodPost, pathTasks+"/"+id+"/result", staticWorkerTok, map[string]any{keyStatus: statusFailed, keyError: "no such order"})
	}
	// The counters belong to the process, so they also have what this test counted when
	// it ran before. It looks at what it adds.
	failed := map[string]string{
		"fail-result":        `codeq_task_completed_total{command="fail-result",reason="FAILED_RESULT",status="FAILED"}`,
		"fail-not-retryable": `codeq_task_completed_total{command="fail-not-retryable",reason="NOT_RETRYABLE",status="FAILED"}`,
	}
	before := map[string]float64{}
	for command, series := range failed {
		before[command] = s.metric(series)
	}
	for command, fail := range map[string]func(id string) apiResult{
		"fail-result": failedResult,
		"fail-batch-result": func(id string) apiResult {
			return s.call(http.MethodPost, pathTasks+"/batch/results", staticWorkerTok, map[string]any{keyResults: []any{
				map[string]any{fwdTaskID: id, keyStatus: statusFailed, keyError: "no such order"},
			}})
		},
		"fail-not-retryable": func(id string) apiResult {
			r := s.call(http.MethodPost, pathTasks+"/"+id+"/nack", staticWorkerTok, map[string]any{"retryable": false, keyReason: "no such order"})
			if r.raw != `{"status":"dlq","delaySeconds":0}` {
				s.t.Fatalf("nack with retryable false answered %d %s", r.status, r.raw)
			}
			return r
		},
	} {
		queue := pathAdminQueues + "/" + command
		id := s.accountedTask(command, map[string]any{keyMaxAttempts: 5})
		for by, requeue := range map[string]string{"one task": pathAdminTask(id) + "/requeue", "the queue": queue + "/dlq/requeue"} {
			s.deliver(command, id, 1, 0) // four deliveries left
			s.expect(fail(id), http.StatusOK, "", command)

			listed := s.call(http.MethodGet, queue+"/tasks?state=dlq", staticProducerTok, nil)
			s.expect(listed, http.StatusOK, "", "list the dead letters")
			dead, _ := listed.body[keyTasks].([]any)
			if len(dead) != 1 {
				s.t.Fatalf("%s: state=dlq lists %s, want the failed task", command, listed.raw)
			}
			task, _ := dead[0].(map[string]any)
			if task[keyID] != id || task[keyStatus] != statusFailed || task[keyError] != "no such order" {
				s.t.Fatalf("%s: listed %v", command, task)
			}
			stats := s.call(http.MethodGet, queue, staticProducerTok, nil)
			if stats.body["dlq"] != float64(1) || stats.body["inProgress"] != float64(0) {
				s.t.Fatalf("%s: queue counters %s, want one dead letter", command, stats.raw)
			}

			s.expect(s.call(http.MethodPost, requeue, staticProducerTok, nil), http.StatusOK, "", "requeue "+by)
			fresh := s.read(id)
			s.expectCounters(fresh, 0, 0, "requeued task")
			if fresh[keyStatus] != "PENDING" || fresh[keyError] != nil {
				s.t.Fatalf("%s: after the requeue of %s the task is %v", command, by, fresh)
			}
			s.expect(s.call(http.MethodGet, pathTasks+"/"+id+"/result", staticProducerTok, nil), http.StatusNotFound, "not_found", "result after the requeue")
		}
	}
	// The completion counter tells the failures apart.
	for command, series := range failed {
		if got := s.metric(series) - before[command]; got != 2 {
			s.t.Fatalf("%s rose by %v, want 2", series, got)
		}
	}
}

// TestExpiredLastLeaseCallsTheWebhook: a worker died with the last delivery of
// a task, and after a restart of the server a claim is the first to see it: the
// reaper sweeps for the first time two seconds later. The producer is told as if
// the reaper had found the task (#762).
func TestExpiredLastLeaseCallsTheWebhook(t *testing.T) {
	const command = "expired-last-lease"
	hooks, hookURL := newCallbacks(t)
	var id string
	s := newBindingSuiteWith(t, func(cfg *config.Config) {
		suiteData(t, cfg, func(db *pebblestore.DB, repo *pebblestore.TaskRepository) {
			ctx := context.Background()
			if _, err := repo.Enqueue(ctx, command, `1`, 0, hookURL, 1, "", "", "", time.Time{}, "local-tenant"); err != nil {
				t.Fatal(err)
			}
			held, ok, err := repo.Claim(ctx, "a-worker-that-died", []domain.Command{command}, 60, 50, 1, "local-tenant")
			if err != nil || !ok {
				t.Fatalf("claim: %v, %v", ok, err)
			}
			held.LeaseUntil = time.Unix(1, 0).UTC().Format(time.RFC3339)
			body, err := json.Marshal(held)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.Set(pebblestore.KeyTask(held.ID), body); err != nil {
				t.Fatal(err)
			}
			id = held.ID
		})
	})
	s.expect(s.call(http.MethodPost, pathClaim, staticWorkerTok, map[string]any{keyCommands: []string{command}}), http.StatusNoContent, "", "claim")
	s.expectEnd(hooks, id, statusFailed, "LEASE_EXPIRED")
}

// TestAWaiterForTheResultHearsOfTheDeadLetter: a task whose last delivery came
// back, or whose last lease ran out, gets no result from a worker. Whoever waits
// for one is told how the task ended, as soon as it has, and whoever asks later is
// told the same.
func TestAWaiterForTheResultHearsOfTheDeadLetter(t *testing.T) {
	t.Parallel()
	const command = "dead-letter-awaited"
	hooks, hookURL := newCallbacks(t)
	s := newBindingSuite(t)
	for reason, end := range map[string]func(id string){
		"boom": func(id string) {
			s.giveBack("nack", id, map[string]any{keyReason: "boom"}, `{"status":"dlq","delaySeconds":0}`)
		},
		"NOT_RETRYABLE": func(id string) {
			s.giveBack("nack", id, map[string]any{"retryable": false}, `{"status":"dlq","delaySeconds":0}`)
		},
		"LEASE_EXPIRED": s.letLeaseEnd,
	} {
		id := s.accountedTask(command, map[string]any{keyMaxAttempts: 1, keyWebhook: hookURL})
		s.deliver(command, id, 1, 0)
		path := pathTasks + "/" + id + "/result"
		s.expect(s.call(http.MethodGet, path, staticProducerTok, nil), http.StatusNotFound, "not_found", "result of a task in progress")
		answer := make(chan apiResult, 1)
		go func() {
			defer close(answer)
			answer <- s.call(http.MethodGet, path+"?waitSeconds=30", staticProducerTok, nil)
		}()
		end(id)
		waited := <-answer
		s.expect(waited, http.StatusOK, "", "wait for the result")
		if later := s.call(http.MethodGet, path, staticProducerTok, nil); later.raw != waited.raw {
			t.Errorf("the waiter was answered %s, and a later read %s", waited.raw, later.raw)
		}
		s.expectEnd(hooks, id, statusFailed, reason)
	}
}

// TestRetentionForgetsDeadLetters: once retention has removed a dead-lettered
// task, the dead-letter count of its queue forgets it, and nothing answers for
// a removed task any more (#744). That the stored result goes as well shows only
// in the store: TestCleanupFinishedRemovesOnlyTheTenantsFinishedTasks.
//
// The tasks finished a year ago. How long a queue keeps the ones that finish
// now is in TestTopicPolicyIsEnforcedE2E.
func TestRetentionForgetsDeadLetters(t *testing.T) {
	const failing, completing = "old-failure", "old-success"
	var failed, completed string
	s := newBindingSuiteWith(t, func(cfg *config.Config) {
		failed = seedTaskFinishedLongAgo(t, cfg, failing, "local-tenant", domain.StatusFailed)
		completed = seedTaskFinishedLongAgo(t, cfg, completing, "local-tenant", domain.StatusCompleted)
	})
	result := pathTasks + "/" + completed + "/result"

	deadLetters := func() any {
		t.Helper()
		stats := s.call(http.MethodGet, pathAdminQueues+"/"+failing, staticProducerTok, nil)
		s.expect(stats, http.StatusOK, "", "queue counters")
		return stats.body["dlq"]
	}
	if n := deadLetters(); n != float64(1) {
		t.Fatalf("%v dead letters before the cleanup, want 1", n)
	}
	s.expect(s.call(http.MethodGet, result, staticProducerTok, nil), http.StatusOK, "", "result before the cleanup")

	s.expect(s.call(http.MethodPost, pathCleanup, staticProducerTok, map[string]any{keyLimit: 100}), http.StatusOK, "", "cleanup")
	for _, gone := range []string{pathTasks + "/" + failed, pathTasks + "/" + completed, result} {
		s.expect(s.call(http.MethodGet, gone, staticProducerTok, nil), http.StatusNotFound, "", gone+" after the cleanup")
	}
	if n := deadLetters(); n != float64(0) {
		t.Fatalf("%v dead letters after the cleanup, want none", n)
	}
}

// TestNackBackoffE2E: with "backoff": true the server chooses the delay from
// its policy and the attempts, answers the one it applied and holds the task
// for that long.
func TestNackBackoffE2E(t *testing.T) {
	t.Parallel()
	s := newBindingSuiteWith(t, func(cfg *config.Config) {
		cfg.BackoffPolicy, cfg.BackoffBaseSeconds, cfg.BackoffMaxSeconds = "exponential", 1, 3
	})
	const command = "nack-backoff"
	id := s.accountedTask(command, map[string]any{keyMaxAttempts: 3})
	s.deliver(command, id, 1, 0)
	both := s.call(http.MethodPost, pathTasks+"/"+id+"/nack", staticWorkerTok, map[string]any{"backoff": true, fwdDelay: 1})
	s.expect(both, http.StatusBadRequest, "invalid_request", "backoff with a delay")
	s.expectCounters(s.read(id), 1, 0, "task after the refused nack")

	// 1 * 2^1 seconds after the first attempt.
	s.giveBack("nack", id, map[string]any{"backoff": true, fwdDelay: 0}, `{"status":"requeued","delaySeconds":2}`)
	s.expectDelayed(command)
	late := s.call(http.MethodPost, pathClaim, staticWorkerTok, map[string]any{keyCommands: []string{command}, "waitSeconds": 20})
	s.expect(late, http.StatusOK, "", "claim that waits for the backoff")
	s.expectCounters(late.body, 2, 0, "task claimed after its backoff")
	// 1 * 2^2 is over the maximum.
	s.giveBack("nack", id, map[string]any{"backoff": true}, `{"status":"requeued","delaySeconds":3}`)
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
