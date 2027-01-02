package dispatch

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
)

func TestIdleLongPollGetsATaskAtOnce(t *testing.T) {
	t.Parallel()
	for name, shards := range map[string]int{"one shard": 1, "four shards": 4} {
		t.Run(name, func(t *testing.T) {
			s := suite.Start(t, shards)
			const rounds = 9
			took := make([]time.Duration, 0, rounds)
			for round := range rounds {
				got := s.LongPoll(t, 20)
				if round == 0 {
					time.Sleep(2 * time.Second) // idle for a while, not only for a moment
				}
				start := time.Now()
				id := s.Create(t, nil)
				d := <-got
				if d.Status != http.StatusOK || d.ID != id {
					t.Fatalf("claim: status %d id %q, want %s", d.Status, d.ID, id)
				}
				took = append(took, d.At.Sub(start))
				if status, _ := s.Post(t, "/v1/codeq/tasks/"+id+"/result", map[string]any{"status": "COMPLETED", "result": suite.OkResult}); status != http.StatusOK {
					t.Fatalf("result: status %d", status)
				}
			}
			// The median, so that one slow round on a busy machine does not
			// fail the test. A claim that nothing wakes looks again after
			// wakeupFallback, and a round takes that long then. Half of it is the
			// bound of the other tests of a wake-up, and no runner is that slow in
			// five of nine rounds. That a claim is woken, and not only found by its
			// next look, is in the tests of the store, whose fallback never comes.
			slices.Sort(took)
			if median := took[rounds/2]; median > suite.WakeupFallback/2 {
				t.Fatalf("median from create to delivery %s, all: %v", median, took)
			}
		})
	}
}

func TestLongPollGetsADelayedTaskWhenItIsDue(t *testing.T) {
	t.Parallel()
	s := suite.Start(t, 1)
	got := s.LongPoll(t, 20)
	due := time.Now().Add(2 * time.Second)
	id := s.Create(t, map[string]any{"delaySeconds": 2})
	d := <-got
	if d.Status != http.StatusOK || d.ID != id {
		t.Fatalf("claim: status %d id %q, want %s", d.Status, d.ID, id)
	}
	// Delayed tasks are due by the second, so up to one second early.
	if late := d.At.Sub(due); late > time.Second || late < -time.Second {
		t.Fatalf("delivered %s after its due time", late)
	}
}

// TestAWaitingBatchClaimTakesWhatIsThere: a batch claim waits for a first task and
// takes what else is there. It does not wait for as many as it may have.
func TestAWaitingBatchClaimTakesWhatIsThere(t *testing.T) {
	t.Parallel()
	const patience = 20 // seconds
	s := suite.Start(t, 1)
	claim := func(seconds int) (status int, ids []string) {
		r := s.Call(t, http.MethodPost, "/v1/codeq/tasks/claim/batch", map[string]any{"commands": []string{"GENERATE_MASTER"}, "leaseSeconds": 60, "count": 3, "waitSeconds": seconds})
		tasks, _ := r.Body["tasks"].([]any)
		for _, task := range tasks {
			id, _ := task.(map[string]any)["id"].(string)
			ids = append(ids, id)
		}
		return r.Status, ids
	}
	expect := func(what string, status int, ids, want []string, took time.Duration) {
		t.Helper()
		if status != http.StatusOK || !slices.Equal(ids, want) || took >= patience*time.Second {
			t.Fatalf("%s: status %d with %v after %s, want %v without waiting for more", what, status, ids, took, want)
		}
	}

	type answer struct {
		status int
		ids    []string
	}
	before, got := s.ClaimAttempts(t), make(chan answer, 1)
	go func() {
		status, ids := claim(patience)
		got <- answer{status, ids}
	}()
	s.WaitForIdleClaims(t, before, 1)
	start := time.Now()
	id := s.Create(t, nil)
	first := <-got
	expect("a claim that waited", first.status, first.ids, []string{id}, time.Since(start))

	ready := []string{s.Create(t, nil), s.Create(t, nil)}
	start = time.Now()
	status, ids := claim(patience)
	expect("a claim of two ready tasks", status, ids, ready, time.Since(start))

	start = time.Now()
	if status, ids := claim(1); status != http.StatusNoContent || time.Since(start) < time.Second {
		t.Fatalf("a claim of nothing: status %d with %v after %s, want %d after a second", status, ids, time.Since(start), http.StatusNoContent)
	}
}

func ready(t *testing.T, s *suite.WakeupStream, count int32) {
	t.Helper()
	readyFor(t, s, count, "GENERATE_MASTER")
}

func readyFor(t *testing.T, s *suite.WakeupStream, count int32, commands ...string) {
	t.Helper()
	s.Send(t, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{
		Ready: &workerv1.Ready{Commands: commands, LeaseSeconds: 60, Count: count},
	}})
}

// A Ready is held until there is a task. The server used to drop it without a
// word after 30 seconds.
func TestReadyIdleForOverAMinuteGetsATask(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("idles for 65 seconds; run without -short")
	}
	s := suite.Start(t, 1)
	single, batch := s.OpenStream(t), s.OpenStream(t)
	ready(t, single, 1)
	ready(t, batch, 5)
	select {
	case ev := <-single.Events:
		t.Fatalf("the idle stream got %v", ev)
	case ev := <-batch.Events:
		t.Fatalf("the idle stream got %v", ev)
	case <-time.After(65 * time.Second):
	}
	// One task at a time, because a batch takes every task that is ready. Each
	// stream has one Ready open, so the second task goes to the other one.
	answers := map[string]int{}
	for range 2 {
		id, got := s.Create(t, nil), ""
		select {
		case ev := <-single.Events:
			answers["single"]++
			got = ev.GetTask().GetTask().GetId()
		case ev := <-batch.Events:
			answers["batch"]++
			if tasks := ev.GetTaskBatch().GetTasks(); len(tasks) == 1 {
				got = tasks[0].GetId()
			}
		case <-time.After(suite.WakeupFallback / 2):
		}
		if got != id {
			t.Fatalf("delivered %q, want %s (answers so far: %v)", got, id, answers)
		}
	}
	if answers["single"] != 1 || answers["batch"] != 1 {
		t.Fatalf("answers per stream: %v, want one each", answers)
	}
}

// Idle workers cost nothing between two tasks but the fallback tick, and a
// task wakes the one that gets it, not all of them.
func TestThousandWaitingReadysDoNotPoll(t *testing.T) {
	t.Parallel()
	s := suite.Start(t, 1)
	stream := s.OpenStream(t)
	const slots = 1000
	start, before := time.Now(), s.ClaimAttempts(t)
	for range slots {
		ready(t, stream, 1)
	}
	s.WaitForIdleClaims(t, before, slots)

	// ticks is the most fallback ticks the slots can have had by now.
	ticks := func() float64 { return slots * float64(time.Since(start)/suite.WakeupFallback) }
	idle := s.ClaimAttempts(t)
	time.Sleep(2 * time.Second) // a poll every 50 ms would add 40,000 attempts
	if extra := s.ClaimAttempts(t) - idle; extra > ticks() {
		t.Fatalf("%v attempts by %d idle slots in 2 s, want at most %v", extra, slots, ticks())
	}

	const tasks = 20
	idle = s.ClaimAttempts(t)
	for range tasks {
		id := s.Create(t, nil)
		if got := stream.Next(t, suite.WakeupFallback/2).GetTask().GetTask().GetId(); got != id {
			t.Fatalf("delivered %q, want %s", got, id)
		}
	}
	// One attempt per task takes it. Leave room for a claim that is woken
	// for nothing now and then, far below one attempt per slot.
	if extra := s.ClaimAttempts(t) - idle; extra > 3*tasks+ticks() {
		t.Fatalf("%v attempts for %d tasks with %d slots waiting", extra, tasks, slots)
	}
}

// A worker that closes its side of the stream has its idle Readys ended, so
// the stream ends as well. A Ready that finds a task still gets it.
func TestStreamWithIdleReadysEndsWhenTheWorkerClosesItsSide(t *testing.T) {
	t.Parallel()
	s := suite.Start(t, 1)
	id := s.Create(t, nil)
	stream := s.OpenStream(t)
	before := s.ClaimAttempts(t)
	ready(t, stream, 1)
	if got := stream.Next(t, suite.WakeupTimeout).GetTask().GetTask().GetId(); got != id {
		t.Fatalf("delivered %q, want %s", got, id)
	}
	ready(t, stream, 1)
	ready(t, stream, 5)
	wait.Until(t, suite.WakeupTimeout, "both Readys to wait", func() bool { return s.ClaimAttempts(t)-before >= 1+2*2 })
	if err := stream.CloseSend(); err != nil {
		t.Fatalf("close send: %v", err)
	}
	select {
	case ev, open := <-stream.Events:
		if open {
			t.Fatalf("got %v, want the end of the stream", ev)
		}
	case <-time.After(suite.WakeupTimeout):
		t.Fatal("the stream is still open")
	}
}
