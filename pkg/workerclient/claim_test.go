package workerclient

import (
	"context"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"google.golang.org/grpc/codes"

	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The tests here are about the tasks of one claim, whose results mostly travel in one
// message: what one of them does must not be the end of the others.

// heard waits until the worker has said what became of n tasks, acknowledges that, and
// returns it by the IDs of the tasks: the status of a result, or "nack:" or "defer:" with
// the reason. A task that is told twice has both.
func (s *side) heard(n int) map[string]string {
	s.t.Helper()
	told := map[string]string{}
	for len(told) < n {
		event := s.Next()
		switch e := event.Event.(type) {
		case *workerv1.WorkerEvent_Ready:
			s.readys++
			continue
		case *workerv1.WorkerEvent_Result:
			told[e.Result.TaskId] += e.Result.Status
		case *workerv1.WorkerEvent_ResultBatch:
			for _, result := range e.ResultBatch.Results {
				told[result.TaskId] += result.Status
			}
		case *workerv1.WorkerEvent_Nack:
			told[e.Nack.TaskId] += "nack:" + e.Nack.Reason
		case *workerv1.WorkerEvent_Defer:
			told[e.Defer.TaskId] += "defer:" + e.Defer.Reason
		}
		s.answer(event, nil)
	}
	return told
}

// settledFor returns the tasks that OnSettled was called for, in the order of their IDs.
func settledFor(w *worker) []string {
	var tasks []string
	for _, end := range w.ends() {
		tasks = append(tasks, end.id)
	}
	slices.Sort(tasks)
	return tasks
}

// A handler that ends its goroutine, as a test does that fails, ends the goroutine of its
// place. The tasks before it and after it are handled all the same, without a pause, and
// the place goes on.
func TestAHandlerEndsItsGoroutineInTheMiddleOfAClaim(t *testing.T) {
	for _, which := range []string{"a", "b", "c"} {
		onStage(t, 1, func(st *stage) {
			w := st.run(Config{BatchSize: 3}, func(_ context.Context, task Task) Result {
				if task.ID == which {
					runtime.Goexit()
				}
				return Completed(nil)
			})
			s := st.node(1).open()
			s.asked(1)
			began := time.Now()
			s.hand("a", "b", "c")
			told := s.heard(3)
			if took := time.Since(began); took > lull {
				t.Errorf("%s: the server heard of the tasks after %v", which, took)
			}
			for _, id := range []string{"a", "b", "c"} {
				want := "COMPLETED"
				if id == which {
					want = "nack:" + gone
				}
				if told[id] != want {
					t.Errorf("%s: the server was told %q about %s, want %q", which, told[id], id, want)
				}
			}
			s.asked(2)
			s.hand("d")
			if told := s.heard(1); told["d"] != "COMPLETED" {
				t.Errorf("%s: the server was told %v about the next task", which, told)
			}
			after(0)
			if got := settledFor(w); !slices.Equal(got, []string{"a", "b", "c", "d"}) {
				t.Errorf("%s: OnSettled was called for %v", which, got)
			}
			s.asked(3)
			if took, err := w.stop(); took > usual.farewell || err != nil {
				t.Errorf("%s: Run went on for %v and returned %v", which, took, err)
			}
		})
	}
}

// A handler that panics has failed, and the tasks that were claimed with its task have
// not.
func TestAHandlerPanicsInTheMiddleOfAClaim(t *testing.T) {
	onStage(t, 1, func(st *stage) {
		w := st.run(Config{BatchSize: 3}, func(_ context.Context, task Task) Result {
			if task.ID == "b" {
				panic("boom")
			}
			return Completed(nil)
		})
		s := st.node(1).open()
		s.asked(1)
		s.hand("a", "b", "c")
		if told := s.heard(3); told["a"] != "COMPLETED" || told["b"] != "nack:the handler panicked: boom" || told["c"] != "COMPLETED" {
			t.Errorf("the server was told %v", told)
		}
		after(0)
		if got := settledFor(w); !slices.Equal(got, []string{"a", "b", "c"}) {
			t.Errorf("OnSettled was called for %v", got)
		}
	})
}

// When Run stops and a handler in the middle of a claim does not return, the results
// before it have left long ago, its own task and those after it go back when its time is
// over, and Run returns. What the handler returns later is dropped.
func TestAHandlerThatDoesNotReturnInTheMiddleOfAClaim(t *testing.T) {
	order := map[string]int{"a": 0, "b": 1, "c": 2}
	for which, before := range order {
		onStage(t, 1, func(st *stage) {
			release := make(chan struct{})
			w := st.run(Config{BatchSize: 3, DrainTimeout: 5 * time.Second}, func(_ context.Context, task Task) Result {
				if task.ID == which {
					<-release
				}
				return Completed(nil)
			})
			s := st.node(1).open()
			s.asked(1)
			began := time.Now()
			s.hand("a", "b", "c")
			if before > 0 {
				told := s.heard(before)
				if took := time.Since(began); took != lull {
					t.Errorf("%s: the results before it came after %v, want %v: %v", which, took, lull, told)
				}
			}
			after(time.Second)
			stopped := time.Now()
			w.cancel()
			told := s.heard(3 - before)
			if took := time.Since(stopped); took != 6*time.Second {
				t.Errorf("%s: the server heard of the rest after %v, want the 5 seconds of the drain and one more: %v", which, took, told)
			}
			for id, n := range order {
				want := "defer:" + notBegun
				if id == which {
					want = "defer:" + notDone
				}
				if n >= before && told[id] != want {
					t.Errorf("%s: the server was told %q about %s, want %q", which, told[id], id, want)
				}
			}
			<-w.over
			if took := time.Since(stopped); took != 6*time.Second || w.err != nil {
				t.Errorf("%s: Run went on for %v and returned %v", which, took, w.err)
			}
			close(release)
			after(time.Second)
			if got := settledFor(w); len(got) != before {
				t.Errorf("%s: OnSettled was called for %v, want the %d tasks before it", which, got, before)
			}
			for event := range s.Got {
				if event.GetReady() == nil {
					t.Errorf("%s: after the stop the worker sent %v", which, event)
				}
			}
		})
	}
}

// The server has stored the results of a claim, and its answer is lost with the stream.
// The worker tells it again, hears that the tasks are not in progress any more, and knows
// what that means: nobody else can have ended them. Each is told once on the next stream.
func TestTheAnswerToTheResultsOfAClaimIsLost(t *testing.T) {
	onStage(t, 1, func(st *stage) {
		w := st.run(Config{BatchSize: 3}, done)
		s := st.node(1).open()
		s.asked(1)
		s.hand("a", "b", "c")
		event := s.Next()
		if event.GetReady() != nil {
			event = s.Next()
		}
		if n := len(event.GetResultBatch().GetResults()); n != 3 {
			t.Fatalf("the worker sent %v, want three results", event)
		}
		s.end(codes.Unavailable, nil)

		next := st.node(1).open()
		told := map[string]int{}
		for len(told) < 3 {
			event := next.Next()
			switch e := event.Event.(type) {
			case *workerv1.WorkerEvent_Ready:
				continue
			case *workerv1.WorkerEvent_Result:
				told[e.Result.TaskId]++
			case *workerv1.WorkerEvent_ResultBatch:
				for _, result := range e.ResultBatch.Results {
					told[result.TaskId]++
				}
			default:
				t.Fatalf("the worker sent %v, want results", event)
			}
			next.answer(event, domain.ErrTaskNotInProgress)
		}
		after(time.Second)
		ends := w.ends()
		if len(ends) != 3 {
			t.Fatalf("OnSettled was called for %v, want three tasks", ends)
		}
		for _, end := range ends {
			if end.err != nil {
				t.Errorf("OnSettled was told %v about %s, whose result the server has", end.err, end.id)
			}
		}
		for id, times := range told {
			if times != 1 {
				t.Errorf("the next stream had the result of %s %d times", id, times)
			}
		}
	})
}

// A node that has not stored the results of a claim, because it does not lead any more,
// says so, and the next leader gets them.
func TestTheResultsOfAClaimGoToTheNextLeader(t *testing.T) {
	onStage(t, 2, func(st *stage) {
		w := st.run(Config{BatchSize: 3}, done)
		s, _, other := st.first()
		s.asked(1)
		s.hand("a", "b", "c")
		event := s.Next()
		if event.GetReady() != nil {
			event = s.Next()
		}
		if n := len(event.GetResultBatch().GetResults()); n != 3 {
			t.Fatalf("the worker sent %v, want three results", event)
		}
		s.notLeader(other.Address)
		told := other.open().heard(3)
		for _, id := range []string{"a", "b", "c"} {
			if told[id] != "COMPLETED" {
				t.Errorf("the next leader was told %q about %s", told[id], id)
			}
		}
		after(time.Second)
		ends := w.ends()
		if len(ends) != 3 {
			t.Fatalf("OnSettled was called for %v, want three tasks", ends)
		}
		for _, end := range ends {
			if end.err != nil {
				t.Errorf("OnSettled was told %v about %s", end.err, end.id)
			}
		}
	})
}

// What a handler says in bytes that are no text reaches the server as text, and ends no
// stream: the worker does not encode these messages a second time to find that out.
func TestReasonsThatAreNoText(t *testing.T) {
	onStage(t, 1, func(st *stage) {
		long := strings.Repeat("é", maxReason) // twice as long as a reason can be, and cut inside a letter
		st.run(Config{BatchSize: 8}, func(_ context.Context, task Task) Result {
			switch task.ID {
			case "a":
				return Failed("\xff\xfe")
			case "b":
				return Nack(0, "bad\xff")
			case "c":
				return Defer(0, "\xc3")
			case "d":
				panic("\xff boom")
			case "e":
				return FailedWith("x\xffy", map[string]string{"k": "\xff"})
			case "f":
				return NackWithBackoff(long[1:])
			case "g":
				return Completed(map[string]string{"\xff": "\xfe"})
			default:
				return Failed(long)
			}
		})
		s := st.node(1).open()
		s.asked(1)
		s.hand("a", "b", "c", "d", "e", "f", "g", "h")
		told := s.heard(8)
		for id, text := range told {
			if !utf8.ValidString(text) {
				t.Errorf("the server was told about %s in bytes that are no text", id)
			}
		}
		s.asked(2) // on the same stream
	})
}
