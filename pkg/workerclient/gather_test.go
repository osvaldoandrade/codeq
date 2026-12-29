package workerclient

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// ids returns n task IDs.
func ids(n int) []string {
	all := make([]string, n)
	for i := range all {
		all[i] = fmt.Sprint("t", i)
	}
	return all
}

// results waits for the next message with results, acknowledges it, and returns the tasks
// whose results it has, in their order. The Readys that come before it are counted.
func (s *side) results() (tasks []string) {
	s.t.Helper()
	for {
		event := s.Next()
		switch e := event.Event.(type) {
		case *workerv1.WorkerEvent_Ready:
			s.readys++
			continue
		case *workerv1.WorkerEvent_Result:
			tasks = []string{e.Result.TaskId}
		case *workerv1.WorkerEvent_ResultBatch:
			for _, result := range e.ResultBatch.Results {
				tasks = append(tasks, result.TaskId)
			}
		default:
			s.t.Fatalf("the worker sent %v, want results", event)
		}
		s.answer(event, nil)
		return tasks
	}
}

// asked waits until the worker has asked for tasks n times since the stream began, with
// the Readys that results has counted.
func (s *side) asked(n int) {
	s.t.Helper()
	s.ready(n - s.readys)
	s.readys = n
}

// The server stores the results of one message in one go, so a worker that asks for
// several tasks at a time does not send a message for each of them.
func TestTheResultsOfAClaimTravelTogether(t *testing.T) {
	onStage(t, 1, func(st *stage) {
		w := st.run(Config{BatchSize: 32}, done)
		s := st.node(1).open()
		for claim := range 3 {
			s.asked(claim + 1)
			began := time.Now()
			s.hand(ids(32)...)
			if got := s.results(); !slices.Equal(got, ids(32)) {
				t.Fatalf("the first message after 32 tasks has the results of %v, want all of them", got)
			}
			if took := time.Since(began); took != 0 {
				t.Errorf("the results of handlers that take no time came after %v", took)
			}
		}
		after(0)
		if n := len(w.ends()); n != 96 {
			t.Errorf("OnSettled was called %d times, want 96", n)
		}
	})
}

// More results than the server takes in one message need more than one, and no more than
// that.
func TestMoreResultsThanAMessageTakes(t *testing.T) {
	onStage(t, 1, func(st *stage) {
		st.run(Config{BatchSize: 100}, done)
		s := st.node(1).open()
		s.ready(1)
		s.hand(ids(100)...)
		if first, second := s.results(), s.results(); len(first) != maxInBatch || !slices.Equal(slices.Concat(first, second), ids(100)) {
			t.Errorf("100 results came as %d and %d, want %d and the rest", len(first), len(second), maxInBatch)
		}
	})
}

// A result that is there does not wait for a handler that takes its time, and those that
// are there together still travel together.
func TestAResultDoesNotWaitForASlowHandler(t *testing.T) {
	onStage(t, 1, func(st *stage) {
		st.run(Config{BatchSize: 4}, func(_ context.Context, task Task) Result {
			if task.ID == "c" {
				time.Sleep(10 * time.Second)
			}
			return Completed(nil)
		})
		s := st.node(1).open()
		s.ready(1)
		began := time.Now()
		s.hand("a", "b", "c", "d")
		if got, took := s.results(), time.Since(began); !slices.Equal(got, []string{"a", "b"}) || took != lull {
			t.Errorf("the first message came after %v with the results of %v, want a and b after %v", took, got, lull)
		}
		// The result of c does not wait for d either, whose handler is as quick as it can
		// be: they travel in this order, together or not.
		rest := s.results()
		if len(rest) == 1 {
			rest = append(rest, s.results()...)
		}
		if took := time.Since(began); !slices.Equal(rest, []string{"c", "d"}) || took != 10*time.Second {
			t.Errorf("after %v came the results of %v, want c and d after 10 seconds", took, rest)
		}
	})
}

// Handlers that all take their time wait for nothing: each result leaves when it is there.
func TestSlowHandlersDoNotWaitForEachOther(t *testing.T) {
	onStage(t, 1, func(st *stage) {
		w := st.run(Config{BatchSize: 3}, takes(time.Second, Completed(nil)))
		s := st.node(1).open()
		s.ready(1)
		began := time.Now()
		s.hand("a", "b", "c")
		for i, id := range []string{"a", "b", "c"} {
			want := time.Duration(i+1) * time.Second
			if got, took := s.results(), time.Since(began); !slices.Equal(got, []string{id}) || took != want {
				t.Errorf("after %v came the results of %v, want %s after %v", took, got, id, want)
			}
		}
		after(0)
		if ends := w.ends(); len(ends) != 3 || ends[0].id != "a" || ends[2].id != "c" {
			t.Errorf("OnSettled was called with %v", ends)
		}
	})
}

// Handlers that are quick, but not as quick as the worker waits, share messages, and no
// result is older than that wait when it leaves.
func TestQuickHandlersShareMessages(t *testing.T) {
	onStage(t, 1, func(st *stage) {
		st.run(Config{BatchSize: 9}, takes(lull*2/5, Completed(nil)))
		s := st.node(1).open()
		s.ready(1)
		began := time.Now()
		s.hand(ids(9)...)
		messages, seen := 0, 0
		for seen < 9 {
			got := s.results()
			messages++
			for _, id := range got {
				var n int
				_, _ = fmt.Sscanf(id, "t%d", &n)
				if waited := time.Since(began) - time.Duration(n+1)*lull*2/5; waited < 0 || waited > lull {
					t.Errorf("the result of %s left %v after its handler had returned", id, waited)
				}
			}
			seen += len(got)
		}
		if messages > 5 {
			t.Errorf("9 results of quick handlers took %d messages", messages)
		}
	})
}

// What the server does not take of several results does not hold up the others: the
// worker tells it again, and OnSettled hears of each when it is known.
func TestOneOfSeveralResultsIsRefused(t *testing.T) {
	onStage(t, 1, func(st *stage) {
		w := st.run(Config{BatchSize: 3}, done)
		s := st.node(1).open()
		s.ready(1)
		s.hand("a", "b", "c")
		event := s.Next()
		if event.GetReady() != nil { // for the next tasks
			event = s.Next()
		}
		batch := event.GetResultBatch()
		if batch == nil || len(batch.Results) != 3 {
			t.Fatalf("the worker sent %v, want three results", event)
		}
		gone := &workerv1.Refusal{Code: domain.ErrTaskNotInProgress.Code, Message: "somebody else has it"}
		s.Send(&workerv1.ServerEvent{Event: &workerv1.ServerEvent_ResultAckBatch{ResultAckBatch: &workerv1.ResultAckBatch{Acks: []*workerv1.ResultAck{
			{TaskId: "a", Ok: true}, {TaskId: "b", Refusal: gone}, {TaskId: "c", Ok: true},
		}}}})
		after(0)
		ends := w.ends()
		if len(ends) != 3 {
			t.Fatalf("OnSettled was called with %v, want three calls", ends)
		}
		for _, end := range ends {
			if lost := end.id == "b"; lost != (end.err != nil) {
				t.Errorf("OnSettled was told %v about %s", end.err, end.id)
			}
		}
	})
}

// A test of the owner can fail in OnSettled, which ends the goroutine that has called it.
// The tasks that were told with that one are settled all the same, and the place goes on.
func TestOnSettledEndsItsGoroutine(t *testing.T) {
	onStage(t, 1, func(st *stage) {
		var mu sync.Mutex
		var heard []string
		w := st.client(Config{BatchSize: 3, OnSettled: func(task Task, _ error) {
			mu.Lock()
			heard = append(heard, task.ID)
			mu.Unlock()
			if task.ID == "b" {
				runtime.Goexit()
			}
		}})
		w.start(st.t, done)
		s := st.node(1).open()
		s.asked(1)
		s.hand("a", "b", "c")
		s.results()
		s.asked(2)
		s.hand("d")
		s.results()
		after(0)
		mu.Lock()
		got := slices.Clone(heard)
		mu.Unlock()
		if !slices.Equal(got, []string{"a", "b", "c", "d"}) {
			t.Errorf("OnSettled was called for %v, want a, b, c and d", got)
		}
		// Run waits for a task that is left until its handlers have had their time.
		if took, err := w.stop(); took > usual.farewell || err != nil {
			t.Errorf("Run went on for %v and returned %v: something of the tasks is left", took, err)
		}
	})
}

// The server can take its time for what it is told about one task. What it has answered
// about another task of the same claim is settled meanwhile: OnSettled hears of it, and its
// lease is not renewed any more.
func TestAnAnswerDoesNotWaitForThoseOfItsClaim(t *testing.T) {
	onStage(t, 1, func(st *stage) {
		w := st.run(Config{BatchSize: 2}, func(_ context.Context, task Task) Result {
			if task.ID == "b" {
				return Nack(0, "later")
			}
			return Completed(nil)
		})
		s := st.node(1).open()
		s.ready(1)
		s.lend(15*time.Second, "a", "b")
		var late *workerv1.WorkerEvent
		for seen := 0; seen < 2; {
			switch event := s.Next(); {
			case event.GetReady() != nil:
			case event.GetResult() != nil:
				seen++
				s.answer(event, nil) // a is stored
			case event.GetNack() != nil:
				seen++
				late = event
			default:
				t.Fatalf("the worker sent %v", event)
			}
		}
		after(12 * time.Second) // not as long as a worker bears to have no answer
		if ends := w.ends(); len(ends) != 1 || ends[0] != (settled{"a", nil}) {
			t.Errorf("12 seconds after the server has stored the result of a, OnSettled was called for %v, want a", ends)
		}
		if beats := s.renewed(); slices.Contains(beats, "a") || !slices.Contains(beats, "b") {
			t.Errorf("the worker has renewed the leases of %v, want that of b alone", beats)
		}
		s.answer(late, nil)
		after(0)
		if ends := w.ends(); len(ends) != 2 || ends[1] != (settled{"b", nil}) {
			t.Errorf("OnSettled was called for %v, want b after a", ends)
		}
	})
}

// A worker that stops gives back a task that comes in that moment, and at once: the place
// that has asked for it may wait for the answer to its last result, for as long as the
// server takes.
func TestATaskAtTheStopDoesNotWaitForAnAnswer(t *testing.T) {
	onStage(t, 1, func(st *stage) {
		w := st.run(Config{}, done)
		s := st.node(1).open()
		s.ready(1)
		s.hand("a")
		result, readys := s.told("a")
		s.ready(1 - readys) // the place has asked for the next task, and waits for the answer about a
		w.cancel()
		synctest.Wait()
		began := time.Now()
		s.hand("late")
		back := st.node(1).open() // the first stream is closed for what the worker says
		if event, _ := back.about("late"); event.GetDefer().GetReason() != notBegun {
			t.Errorf("the worker said %v, want the task back", event)
		}
		tookLess(t, began, moment, "the task is back")
		s.answer(result, nil)
		s.Closed()
		if took, err := w.stop(); took > 0 || err != nil {
			t.Errorf("Run went on for %v and returned %v", took, err)
		}
		if ends := w.ends(); len(ends) != 1 || ends[0] != (settled{"a", nil}) {
			t.Errorf("OnSettled was called with %v, want a", ends)
		}
	})
}

// A program can keep a Task for as long as it likes. That keeps nothing of the tasks that
// were claimed with it.
func TestATaskThatIsKeptKeepsNoOtherTask(t *testing.T) {
	st := newStage(t, 1)
	var kept Task
	var freed atomic.Bool
	st.run(Config{BatchSize: 2}, func(_ context.Context, task Task) Result {
		switch task.ID {
		case "a":
			kept = task
		case "b":
			runtime.SetFinalizer(&task.Payload[0], func(*byte) { freed.Store(true) })
		}
		return Completed(nil)
	})
	s := st.node(1).open()
	s.asked(1)
	now := timestamppb.Now()
	var tasks []*workerv1.Task
	for _, id := range []string{"a", "b"} {
		tasks = append(tasks, &workerv1.Task{
			Id: id, Command: "WORK", Attempts: 1, ClaimedAt: now, LeaseUntil: timestamppb.New(now.AsTime().Add(time.Minute)),
			Payload: []byte(`{"text":"` + strings.Repeat(id, 100) + `"}`), // large enough to be an object of its own
		})
	}
	s.Send(&workerv1.ServerEvent{Event: &workerv1.ServerEvent_TaskBatch{TaskBatch: &workerv1.TaskBatch{Tasks: tasks}}})
	s.results()
	s.asked(2)
	s.hand("c") // the place has other tasks now
	s.results()
	s.asked(3)
	for range 200 {
		if runtime.GC(); freed.Load() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !freed.Load() {
		t.Error("the payload of b is still there, and only a is kept")
	}
	if kept.ID != "a" || len(kept.Payload) == 0 {
		t.Errorf("the task that was kept is %+v", kept)
	}
}
