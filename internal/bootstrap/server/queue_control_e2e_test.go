package server

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
	"github.com/osvaldoandrade/codeq/pkg/auth"
)

// Pause, resume and purge (ADR 0020) through the whole server.

const (
	pathQueue   = pathAdminQueues + "/" + fwdCommand
	pauseAction = "pause"
	endOfPause  = "resume"
	purgeAction = "purge"
	keyPaused   = "paused"
	keyReady    = "ready"
)

// pauseFields are what an answer says about a paused queue.
var pauseFields = []string{keyPaused, "pausedAt", "pausedBy", "pauseReason"}

// control pauses or resumes the queue of fwdCommand.
func (s *wakeupServer) control(t *testing.T, action string, body map[string]any) apiResult {
	t.Helper()
	r := s.call(t, http.MethodPost, pathQueue+"/"+action, body)
	if r.status != http.StatusOK {
		t.Fatalf("%s: %d %s", action, r.status, r.raw)
	}
	return r
}

// queue reads the state and the counters of the queue of fwdCommand.
func (s *wakeupServer) queue(t *testing.T) map[string]any {
	t.Helper()
	r := s.call(t, http.MethodGet, pathQueue, nil)
	if r.status != http.StatusOK {
		t.Fatalf("read the queue: %d %s", r.status, r.raw)
	}
	return r.body
}

// claimNow claims one task without waiting and returns its ID, or "".
func (s *wakeupServer) claimNow(t *testing.T) string {
	t.Helper()
	status, id := s.post(t, pathClaim, map[string]any{keyCommands: []string{fwdCommand}, fwdLease: 60})
	if (status != http.StatusOK || id == "") && status != http.StatusNoContent {
		t.Fatalf("claim: status %d id %q", status, id)
	}
	return id
}

// taskIDs are the tasks in one event of the worker stream.
func taskIDs(ev *workerpb.ServerEvent) []string {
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
	for name, shards := range map[string]int{"one shard": 1, "four shards": 4} {
		t.Run(name, func(t *testing.T) {
			s := startWakeupServer(t, shards)
			s.create(t, nil)
			s.create(t, nil)
			finished, returned := s.claimNow(t), s.claimNow(t)
			backlog := map[string]bool{returned: true, s.create(t, nil): true}

			paused := s.control(t, pauseAction, map[string]any{keyReason: "bad deploy"})
			if at, _ := paused.body["pausedAt"].(string); paused.body["command"] != fwdCommand || paused.body[keyPaused] != true ||
				at == "" || paused.body["pausedBy"] != "producer-dev" || paused.body["pauseReason"] != "bad deploy" {
				t.Fatalf("pause: %s", paused.raw)
			}
			if again := s.control(t, pauseAction, map[string]any{keyReason: "me too"}); again.raw != paused.raw {
				t.Fatalf("the second pause answers %s, want the first one, %s", again.raw, paused.raw)
			}
			state := s.queue(t)
			for _, field := range pauseFields {
				if state[field] != paused.body[field] {
					t.Errorf("the queue shows %s %v, want %v", field, state[field], paused.body[field])
				}
			}
			if state[keyReady] != 1.0 || state["inProgress"] != 2.0 {
				t.Fatalf("counters of the paused queue: %v", state)
			}

			if id := s.claimNow(t); id != "" {
				t.Fatalf("a claim got %s", id)
			}
			if batch := s.call(t, http.MethodPost, pathClaim+"/batch", map[string]any{keyCommands: []string{fwdCommand}, "count": 5, fwdLease: 60}); batch.status != http.StatusNoContent {
				t.Fatalf("a batch claim got %d %s", batch.status, batch.raw)
			}
			poll := s.longPoll(t, 20)
			before := claimAttempts(t)
			single, batch := s.openStream(t), s.openStream(t)
			single.ready(t, 1)
			batch.ready(t, 2)
			waitForIdleClaims(t, before, 2)

			backlog[s.create(t, nil)] = true
			backlog[s.create(t, map[string]any{fwdDelay: 1})] = true
			for id, settle := range map[string]map[string]any{
				finished + "/result": {keyStatus: statusCompleted, keyResult: okResult},
				returned + "/nack":   {fwdDelay: 0, keyReason: "try again"},
			} {
				if r := s.call(t, http.MethodPost, pathTasks+"/"+id, settle); r.status != http.StatusOK {
					t.Fatalf("%s during the pause: %d %s", id, r.status, r.raw)
				}
			}
			wait.Until(t, wakeupTimeout, "the delayed task and the returned one to be ready", func() bool { return s.queue(t)[keyReady] == float64(len(backlog)) })
			select {
			case d := <-poll:
				t.Fatalf("the long-poll got %d %s during the pause", d.status, d.id)
			case ev := <-single.events:
				t.Fatalf("the stream got %v during the pause", ev)
			case ev := <-batch.events:
				t.Fatalf("the stream got %v during the pause", ev)
			default:
			}

			if resumed := s.control(t, endOfPause, nil); resumed.raw != `{"command":"`+fwdCommand+`","paused":false}` {
				t.Fatalf("resume: %s", resumed.raw)
			}
			var got []string
			select {
			case d := <-poll:
				got = append(got, d.id)
			case <-time.After(wakeupFallback / 2):
				t.Fatal("the resume did not wake the long-poll")
			}
			got = append(got, taskIDs(single.next(t, wakeupFallback/2))...)
			got = append(got, taskIDs(batch.next(t, wakeupFallback/2))...)
			for len(got) < len(backlog) {
				id := s.claimNow(t)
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
			if state := s.queue(t); state[keyPaused] != false || state["pausedAt"] != nil || state["pausedBy"] != nil || state["pauseReason"] != nil {
				t.Fatalf("the resumed queue shows %v", state)
			}
		})
	}
}

// A schedule does not notice that its queue is paused. Its tasks wait there like
// any other.
func TestScheduleFiresIntoAPausedQueue(t *testing.T) {
	s := startWakeupServer(t, 1)
	s.control(t, pauseAction, nil)
	if r := s.call(t, http.MethodPut, schedulePath("tick"), map[string]any{keyCron: "@every 1s", keyCommand: fwdCommand}); r.status != http.StatusCreated {
		t.Fatalf("create the schedule: %d %s", r.status, r.raw)
	}
	wait.Until(t, wakeupTimeout, "the schedule to fire", func() bool {
		ready, _ := s.queue(t)[keyReady].(float64)
		return ready > 0
	})
	// One task is enough.
	if r := s.call(t, http.MethodDelete, schedulePath("tick"), nil); r.status != http.StatusNoContent {
		t.Fatalf("delete the schedule: %d %s", r.status, r.raw)
	}
	if id := s.claimNow(t); id != "" {
		t.Fatalf("a claim got the scheduled task %s during the pause", id)
	}
	s.control(t, endOfPause, nil)
	if id := s.claimNow(t); id == "" {
		t.Fatal("no scheduled task was delivered after the resume")
	}
}

func TestPauseAndResumeSurviveARestart(t *testing.T) {
	const shards = 2
	dir := t.TempDir()
	s := startWakeupServerAt(t, dir, shards)
	id := s.create(t, nil)
	paused := s.control(t, pauseAction, map[string]any{keyReason: "bad deploy"})
	restart := func() {
		t.Helper()
		s.stop()
		s = startWakeupServerAt(t, dir, shards)
	}

	restart()
	if got := s.claimNow(t); got != "" {
		t.Fatalf("the server handed out %s after the restart", got)
	}
	if again := s.control(t, pauseAction, nil); again.raw != paused.raw {
		t.Fatalf("the pause after the restart is %s, it was %s", again.raw, paused.raw)
	}
	s.control(t, endOfPause, nil)
	restart()
	if got := s.claimNow(t); got != id {
		t.Fatalf("claimed %q after the resume and a restart, want %s", got, id)
	}
}

// A pause is about one queue of one tenant. The same command of another tenant
// and the other commands of this one go on. The subscriptions of the paused
// queue hear nothing until the resume, which tells them what waits.
func TestPauseHoldsBackOneQueueOfOneTenant(t *testing.T) {
	s := newBindingSuite(t)
	const command, other = "pause-e2e", "pause-e2e-other"
	manage := s.scopedToken(isoTenantA, []string{auth.ScopeQueuesManage}, nil)
	hookA, hookB := newHookReceiver(t), newHookReceiver(t)
	producerA, workerA := s.producerToken(isoTenantA), s.workerToken(isoTenantA, "worker-1")
	producerB, workerB := s.producerToken(isoTenantB), s.workerToken(isoTenantB, "worker-1")
	s.subscribeE2E(workerA, hookA.url, command)
	s.subscribeE2E(workerB, hookB.url, command)
	claims := func(token, command, want string) {
		t.Helper()
		single := s.call(http.MethodPost, pathClaim, token, map[string]any{keyCommands: []string{command}})
		if want == "" {
			batch := s.call(http.MethodPost, pathClaim+"/batch", token, map[string]any{keyCommands: []string{command}, "count": 5})
			if single.status != http.StatusNoContent || batch.status != http.StatusNoContent {
				t.Fatalf("claims of %s: %d %s and %d %s, want nothing", command, single.status, single.raw, batch.status, batch.raw)
			}
			return
		}
		if single.status != http.StatusOK || single.body[keyID] != want {
			t.Fatalf("claim of %s: %d %s, want %s", command, single.status, single.raw, want)
		}
	}

	s.expect(s.call(http.MethodPost, pathAdminQueues+"/"+command+"/pause", manage, nil), http.StatusOK, "", "pause")
	idA, idB, idOther := s.createTask(producerA, command), s.createTask(producerB, command), s.createTask(producerA, other)
	if a, b := hookA.hits.Load(), hookB.hits.Load(); a != 0 || b != 1 {
		t.Fatalf("a task for each tenant while tenant A is paused: %d calls for A and %d for B, want 0 and 1", a, b)
	}
	claims(workerA, command, "")
	claims(workerB, command, idB)
	claims(workerA, other, idOther)

	s.expect(s.call(http.MethodPost, pathAdminQueues+"/"+command+"/resume", manage, nil), http.StatusOK, "", "resume")
	if a, b := hookA.hits.Load(), hookB.hits.Load(); a != 1 || b != 1 {
		t.Fatalf("after the resume: %d calls for A and %d for B, want one each", a, b)
	}
	claims(workerA, command, idA)
}

// A purge empties one state of a queue, as far as its limit goes, and frees the
// deduplication keys. The task in progress stays with its holder.
func TestPurgeOverHTTP(t *testing.T) {
	s := newBindingSuite(t)
	const command = "purge-e2e"
	queue := pathAdminQueues + "/" + command
	manage := s.scopedToken("local-tenant", []string{auth.ScopeQueuesManage}, nil)
	create := func(fields map[string]any) string {
		t.Helper()
		body := map[string]any{keyCommand: command, keyPayload: 1}
		for k, v := range fields {
			body[k] = v
		}
		r := s.call(http.MethodPost, pathTasks, staticProducerTok, body)
		s.expect(r, http.StatusAccepted, "", "create")
		id, _ := r.body[keyID].(string)
		return id
	}
	var gone []string
	for range 2 {
		id := create(map[string]any{"maxAttempts": 1})
		s.claimAll(command, 1)
		s.expect(s.call(http.MethodPost, pathTasks+"/"+id+"/nack", staticWorkerTok, map[string]any{}), http.StatusOK, "", "dead-letter")
		gone = append(gone, id)
	}
	held := create(nil)
	s.claimAll(command, 1)
	keyed := map[string]map[string]any{}
	for i := range 5 {
		fields := map[string]any{keyDedupe: fmt.Sprintf("purge-%d", i)}
		if i > 2 {
			fields[keyDelay] = 3600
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
		if r := s.call(http.MethodPost, queue+"/purge?"+step.query, manage, nil); r.status != http.StatusOK || r.raw != step.want {
			t.Fatalf("purge?%s: %d %s, want %s", step.query, r.status, r.raw, step.want)
		}
	}
	counters := s.call(http.MethodGet, queue, staticProducerTok, nil)
	for state, want := range map[string]float64{keyReady: 0, "delayed": 0, "dlq": 0, "inProgress": 1} {
		if counters.body[state] != want {
			t.Errorf("%s: %v after the purges, want %v (%s)", state, counters.body[state], want, counters.raw)
		}
	}
	for _, id := range gone {
		s.expect(s.call(http.MethodGet, pathTasks+"/"+id, staticProducerTok, nil), http.StatusNotFound, "", "read a purged task")
		s.expect(s.call(http.MethodGet, pathTasks+"/"+id+"/result", staticProducerTok, nil), http.StatusNotFound, "", "read its result")
	}
	for id, fields := range keyed {
		if again := create(fields); again == id {
			t.Errorf("the key of the purged task %s is still taken", id)
		}
	}
	done := s.call(http.MethodPost, pathTasks+"/"+held+"/result", staticWorkerTok, map[string]any{keyStatus: statusCompleted, keyResult: okResult})
	s.expect(done, http.StatusOK, "", "finish the task that was in progress")
}
