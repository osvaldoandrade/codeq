package dispatch

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
)

const pathQueue = "/v1/codeq/admin/queues/GENERATE_MASTER"

// pauseFields are what an answer says about a paused queue.
var pauseFields = []string{"paused", "pausedAt", "pausedBy", "pauseReason"}

// control pauses or resumes the queue of fwdCommand.
func control(s *suite.Server, t *testing.T, action string, body map[string]any) suite.ApiResult {
	t.Helper()
	r := s.Call(t, http.MethodPost, pathQueue+"/"+action, body)
	if r.Status != http.StatusOK {
		t.Fatalf("%s: %d %s", action, r.Status, r.Raw)
	}
	return r
}

// queue reads the state and the counters of the queue of fwdCommand.
func queue(s *suite.Server, t *testing.T) map[string]any {
	t.Helper()
	r := s.Call(t, http.MethodGet, pathQueue, nil)
	if r.Status != http.StatusOK {
		t.Fatalf("read the queue: %d %s", r.Status, r.Raw)
	}
	return r.Body
}

// claimNow claims one task without waiting and returns its ID, or "".
func claimNow(s *suite.Server, t *testing.T) string {
	t.Helper()
	status, id := s.Post(t, "/v1/codeq/tasks/claim", map[string]any{"commands": []string{"GENERATE_MASTER"}, "leaseSeconds": 60})
	if (status != http.StatusOK || id == "") && status != http.StatusNoContent {
		t.Fatalf("claim: status %d id %q", status, id)
	}
	return id
}

// taskIDs are the tasks in one event of the worker stream.
func taskIDs(ev *workerv1.ServerEvent) []string {
	if one := ev.GetTask().GetTask(); one != nil {
		return []string{one.GetId()}
	}
	var ids []string
	for _, task := range ev.GetTaskBatch().GetTasks() {
		ids = append(ids, task.GetId())
	}
	return ids
}

// An incident from its beginning to its end: a queue is paused while tasks wait
// and others are in progress. Nothing is handed out over HTTP or the stream,
// producers and the holders of tasks notice nothing, and the resume wakes
// everybody who waits.
func TestPausedQueueHandsOutNothingUntilItIsResumed(t *testing.T) {
	t.Parallel()
	for name, shards := range map[string]int{"one shard": 1, "four shards": 4} {
		t.Run(name, func(t *testing.T) {
			s := suite.Start(t, shards)
			s.Create(t, nil)
			s.Create(t, nil)
			finished, returned := claimNow(s, t), claimNow(s, t)
			backlog := map[string]bool{returned: true, s.Create(t, nil): true}

			paused := control(s, t, "pause", map[string]any{"reason": "bad deploy"})
			if at, _ := paused.Body["pausedAt"].(string); paused.Body["command"] != "GENERATE_MASTER" || paused.Body["paused"] != true ||
				at == "" || paused.Body["pausedBy"] != "producer-dev" || paused.Body["pauseReason"] != "bad deploy" {
				t.Fatalf("pause: %s", paused.Raw)
			}
			if again := control(s, t, "pause", map[string]any{"reason": "me too"}); again.Raw != paused.Raw {
				t.Fatalf("the second pause answers %s, want the first one, %s", again.Raw, paused.Raw)
			}
			state := queue(s, t)
			for _, field := range pauseFields {
				if state[field] != paused.Body[field] {
					t.Errorf("the queue shows %s %v, want %v", field, state[field], paused.Body[field])
				}
			}
			if state["ready"] != 1.0 || state["inProgress"] != 2.0 {
				t.Fatalf("counters of the paused queue: %v", state)
			}

			if id := claimNow(s, t); id != "" {
				t.Fatalf("a claim got %s", id)
			}
			if batch := s.Call(t, http.MethodPost, "/v1/codeq/tasks/claim/batch", map[string]any{"commands": []string{"GENERATE_MASTER"}, "count": 5, "leaseSeconds": 60}); batch.Status != http.StatusNoContent {
				t.Fatalf("a batch claim got %d %s", batch.Status, batch.Raw)
			}
			poll := s.LongPoll(t, 20)
			before := s.ClaimAttempts(t)
			single, batch := s.OpenStream(t), s.OpenStream(t)
			ready(single, t, 1)
			ready(batch, t, 2)
			s.WaitForIdleClaims(t, before, 2)

			backlog[s.Create(t, nil)] = true
			backlog[s.Create(t, map[string]any{"delaySeconds": 1})] = true
			for id, settle := range map[string]map[string]any{
				finished + "/result": {"status": "COMPLETED", "result": suite.OkResult},
				returned + "/nack":   {"delaySeconds": 0, "reason": "try again"},
			} {
				if r := s.Call(t, http.MethodPost, "/v1/codeq/tasks/"+id, settle); r.Status != http.StatusOK {
					t.Fatalf("%s during the pause: %d %s", id, r.Status, r.Raw)
				}
			}
			wait.Until(t, suite.WakeupTimeout, "the delayed task and the returned one to be ready", func() bool { return queue(s, t)["ready"] == float64(len(backlog)) })
			select {
			case d := <-poll:
				t.Fatalf("the long-poll got %d %s during the pause", d.Status, d.Id)
			case ev := <-single.Events:
				t.Fatalf("the stream got %v during the pause", ev)
			case ev := <-batch.Events:
				t.Fatalf("the stream got %v during the pause", ev)
			default:
			}

			if resumed := control(s, t, "resume", nil); resumed.Raw != `{"command":"`+"GENERATE_MASTER"+`","paused":false}` {
				t.Fatalf("resume: %s", resumed.Raw)
			}
			var got []string
			select {
			case d := <-poll:
				got = append(got, d.Id)
			case <-time.After(suite.WakeupFallback / 2):
				t.Fatal("the resume did not wake the long-poll")
			}
			got = append(got, taskIDs(single.Next(t, suite.WakeupFallback/2))...)
			got = append(got, taskIDs(batch.Next(t, suite.WakeupFallback/2))...)
			for len(got) < len(backlog) {
				id := claimNow(s, t)
				if id == "" {
					t.Fatalf("delivered %v, want all of %v", got, backlog)
				}
				got = append(got, id)
			}
			for _, id := range got {
				if !backlog[id] {
					t.Fatalf("delivered %v, want each of %v once", got, backlog)
				}
				delete(backlog, id)
			}
			if state := queue(s, t); state["paused"] != false || state["pausedAt"] != nil || state["pausedBy"] != nil || state["pauseReason"] != nil {
				t.Fatalf("the resumed queue shows %v", state)
			}
		})
	}
}

// A schedule does not notice that its queue is paused. Its tasks wait there like
// any other.
func TestScheduleFiresIntoAPausedQueue(t *testing.T) {
	t.Parallel()
	s := suite.Start(t, 1)
	control(s, t, "pause", nil)
	if r := s.Call(t, http.MethodPut, suite.SchedulePath("tick"), map[string]any{"cron": "@every 1s", "command": "GENERATE_MASTER"}); r.Status != http.StatusCreated {
		t.Fatalf("create the schedule: %d %s", r.Status, r.Raw)
	}
	wait.Until(t, suite.WakeupTimeout, "the schedule to fire", func() bool {
		ready, _ := queue(s, t)["ready"].(float64)
		return ready > 0
	})
	// One task is enough.
	if r := s.Call(t, http.MethodDelete, suite.SchedulePath("tick"), nil); r.Status != http.StatusNoContent {
		t.Fatalf("delete the schedule: %d %s", r.Status, r.Raw)
	}
	if id := claimNow(s, t); id != "" {
		t.Fatalf("a claim got the scheduled task %s during the pause", id)
	}
	control(s, t, "resume", nil)
	if id := claimNow(s, t); id == "" {
		t.Fatal("no scheduled task was delivered after the resume")
	}
}

func TestPauseAndResumeSurviveARestart(t *testing.T) {
	t.Parallel()
	const shards = 2
	dir := t.TempDir()
	s := suite.StartAt(t, dir, shards)
	id := s.Create(t, nil)
	paused := control(s, t, "pause", map[string]any{"reason": "bad deploy"})
	restart := func() {
		t.Helper()
		s.Stop()
		s = suite.StartAt(t, dir, shards)
	}

	restart()
	if got := claimNow(s, t); got != "" {
		t.Fatalf("the server handed out %s after the restart", got)
	}
	if again := control(s, t, "pause", nil); again.Raw != paused.Raw {
		t.Fatalf("the pause after the restart is %s, it was %s", again.Raw, paused.Raw)
	}
	control(s, t, "resume", nil)
	restart()
	if got := claimNow(s, t); got != id {
		t.Fatalf("claimed %q after the resume and a restart, want %s", got, id)
	}
}

// A pause is about one queue of one tenant. The same command of another tenant
// and the other commands of this one go on.
func TestPauseHoldsBackOneQueueOfOneTenant(t *testing.T) {
	t.Parallel()
	s := suite.New(t)
	const command, other = "pause-e2e", "pause-e2e-other"
	manage := s.ScopedToken("tenant-a", []string{"codeq:queues:manage"}, nil)
	producerA, workerA := s.ProducerToken("tenant-a"), s.WorkerToken("tenant-a", "worker-1")
	producerB, workerB := s.ProducerToken("tenant-b"), s.WorkerToken("tenant-b", "worker-1")
	claims := func(token, command, want string) {
		t.Helper()
		single := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", token, map[string]any{"commands": []string{command}})
		if want == "" {
			batch := s.Call(http.MethodPost, "/v1/codeq/tasks/claim/batch", token, map[string]any{"commands": []string{command}, "count": 5})
			if single.Status != http.StatusNoContent || batch.Status != http.StatusNoContent {
				t.Fatalf("claims of %s: %d %s and %d %s, want nothing", command, single.Status, single.Raw, batch.Status, batch.Raw)
			}
			return
		}
		if single.Status != http.StatusOK || single.Body["id"] != want {
			t.Fatalf("claim of %s: %d %s, want %s", command, single.Status, single.Raw, want)
		}
	}

	s.Expect(s.Call(http.MethodPost, "/v1/codeq/admin/queues/"+command+"/pause", manage, nil), http.StatusOK, "", "pause")
	idA, idB, idOther := s.CreateTask(producerA, command), s.CreateTask(producerB, command), s.CreateTask(producerA, other)
	claims(workerA, command, "")
	claims(workerB, command, idB)
	claims(workerA, other, idOther)

	s.Expect(s.Call(http.MethodPost, "/v1/codeq/admin/queues/"+command+"/resume", manage, nil), http.StatusOK, "", "resume")
	claims(workerA, command, idA)
}

// A purge empties one state of a queue, as far as its limit goes, and frees the
// deduplication keys. The task in progress stays with its holder.
func TestPurgeOverHTTP(t *testing.T) {
	t.Parallel()
	s := suite.New(t)
	const command = "purge-e2e"
	queue := "/v1/codeq/admin/queues/" + command
	manage := s.ScopedToken("local-tenant", []string{"codeq:queues:manage"}, nil)
	create := func(fields map[string]any) string {
		t.Helper()
		body := map[string]any{"command": command, "payload": 1}
		for k, v := range fields {
			body[k] = v
		}
		r := s.Call(http.MethodPost, "/v1/codeq/tasks", suite.StaticProducer, body)
		s.Expect(r, http.StatusAccepted, "", "create")
		id, _ := r.Body["id"].(string)
		return id
	}
	var gone []string
	for range 2 {
		id := create(map[string]any{"maxAttempts": 1})
		s.ClaimAll(command, 1)
		s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/nack", suite.StaticWorker, map[string]any{}), http.StatusOK, "", "dead-letter")
		gone = append(gone, id)
	}
	held := create(nil)
	s.ClaimAll(command, 1)
	keyed := map[string]map[string]any{}
	for i := range 5 {
		fields := map[string]any{"deduplicationKey": fmt.Sprintf("purge-%d", i)}
		if i > 2 {
			fields["delaySeconds"] = 3600
		}
		id := create(fields)
		if again := create(fields); again != id {
			t.Fatalf("a create with the key of %s made %s", id, again)
		}
		keyed[id] = fields
		gone = append(gone, id)
	}

	for _, step := range []struct{ query, want string }{
		{"state=ready&limit=2", `{"purged":2,"remaining":true}`},
		{"state=ready&limit=2", `{"purged":1,"remaining":false}`},
		{"state=delayed", `{"purged":2,"remaining":false}`},
		{"state=dlq", `{"purged":2,"remaining":false}`},
		{"state=dlq", `{"purged":0,"remaining":false}`},
	} {
		if r := s.Call(http.MethodPost, queue+"/purge?"+step.query, manage, nil); r.Status != http.StatusOK || r.Raw != step.want {
			t.Fatalf("purge?%s: %d %s, want %s", step.query, r.Status, r.Raw, step.want)
		}
	}
	counters := s.Call(http.MethodGet, queue, suite.StaticProducer, nil)
	for state, want := range map[string]float64{"ready": 0, "delayed": 0, "dlq": 0, "inProgress": 1} {
		if counters.Body[state] != want {
			t.Errorf("%s: %v after the purges, want %v (%s)", state, counters.Body[state], want, counters.Raw)
		}
	}
	for _, id := range gone {
		s.Expect(s.Call(http.MethodGet, "/v1/codeq/tasks/"+id, suite.StaticProducer, nil), http.StatusNotFound, "", "read a purged task")
		s.Expect(s.Call(http.MethodGet, "/v1/codeq/tasks/"+id+"/result", suite.StaticProducer, nil), http.StatusNotFound, "", "read its result")
	}
	for id, fields := range keyed {
		if again := create(fields); again == id {
			t.Errorf("the key of the purged task %s is still taken", id)
		}
	}
	done := s.Call(http.MethodPost, "/v1/codeq/tasks/"+held+"/result", suite.StaticWorker, map[string]any{"status": "COMPLETED", "result": suite.OkResult})
	s.Expect(done, http.StatusOK, "", "finish the task that was in progress")
}
