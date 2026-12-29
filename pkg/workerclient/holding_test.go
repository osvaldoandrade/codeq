package workerclient

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func TestTheLeaseIsKeptWhileAHandlerRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newQueue("a")
		q.lease = 6 * time.Second
		began := time.Now()
		w := q.run(t, Config{}, takes(time.Minute, Completed(nil)))
		after(time.Minute)
		if told := q.only(t); told.kind != resultCompleted || q.tasks["a"].Attempts != 1 {
			t.Errorf("the server was told %+v after %d deliveries", told, q.tasks["a"].Attempts)
		}
		if err := w.onlyEnd(t); err != nil {
			t.Errorf("OnSettled was told %v", err)
		}
		for i, at := range q.renewed {
			if want := time.Duration(i+1) * 2 * time.Second; at.Sub(began) != want {
				t.Errorf("renewal %d came after %v, want %v", i, at.Sub(began), want)
			}
		}
		renewals := len(q.renewed)
		if after(time.Minute); len(q.renewed) != renewals {
			t.Error("the lease of a task that is done is renewed")
		}
	})
}

// A renewal can bring less than the claim, when the settings of the server have changed in
// between. The next one comes in time all the same.
func TestARenewalThatBringsLess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newQueue("a", "b")
		q.lease, q.most = time.Minute, 15*time.Second
		w := q.run(t, Config{Concurrency: 2}, takes(119*time.Second, Completed(nil)))
		after(2 * time.Minute)
		if ends := w.ends(); len(ends) != 2 || ends[0].err != nil || ends[1].err != nil || q.tasks["a"].Attempts != 1 || q.tasks["b"].Attempts != 1 {
			t.Errorf("OnSettled was told %v after %d and %d deliveries", ends, q.tasks["a"].Attempts, q.tasks["b"].Attempts)
		}
		if n := len(q.renewed); n != 2*20 { // after 20 seconds, and then every 5
			t.Errorf("the leases were renewed %d times", n)
		}
	})
}

// No renewal gets past the deadline of a task, so there are not more and more of them just
// before that.
func TestARenewalBeforeTheDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newQueue("a")
		q.lease, q.left = 30*time.Second, 65*time.Second
		w := q.run(t, Config{}, takes(64*time.Second, Completed(nil)))
		after(64 * time.Second)
		if n := len(q.renewed); n != 6 || w.onlyEnd(t) != nil {
			t.Errorf("the lease was renewed %d times, want one for each 10 seconds, and OnSettled was told %v", n, w.onlyEnd(t))
		}
	})
}

func TestTheLeaseSurvivesAnOutage(t *testing.T) {
	overloaded := domain.ErrRateLimited.Withf("slow")
	overloaded.RetryAfter = 3 * time.Second
	for name, err := range map[string]error{"unsent": errUnsent, "unclear": errUnclear, "refused for now": overloaded, "unauthorized": domain.ErrUnauthorized} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				q := newQueue("a")
				q.lease = 30 * time.Second
				w := q.run(t, Config{}, takes(2*time.Minute, Completed(nil)))
				after(5 * time.Second)
				q.mu.Lock()
				q.refuse = fails("renew", err, 20*time.Second) // two renewals of three
				q.mu.Unlock()
				after(2 * time.Minute)
				if told := q.only(t); told.kind != resultCompleted || q.tasks["a"].Attempts != 1 || w.onlyEnd(t) != nil {
					t.Errorf("the server was told %+v after %d deliveries", told, q.tasks["a"].Attempts)
				}
			})
		})
	}
}

func TestALeaseThatIsLost(t *testing.T) {
	for _, code := range []error{domain.ErrTaskNotFound, domain.ErrTaskNotInProgress, domain.ErrNotLeaseOwner, domain.ErrTaskExpired} {
		synctest.Test(t, func(t *testing.T) {
			q := newQueue("a")
			q.refuse = fails("renew", code, time.Hour)
			var cause error
			w := q.run(t, Config{}, obeys(time.Hour, Completed(nil), &cause))
			after(20 * time.Second)
			if !errors.Is(cause, ErrLeaseLost) || !errors.Is(cause, code) {
				t.Errorf("the cause is %v, want %v and %v", cause, ErrLeaseLost, code)
			}
			if told := q.tellings(); len(told) != 0 {
				t.Errorf("the server was told %+v about a task of somebody else", told)
			}
			if err := w.onlyEnd(t); !errors.Is(err, ErrLeaseLost) || w.logged("did not end as its handler said") != 1 {
				t.Errorf("OnSettled was told %v, and the log is\n%s", err, w.log.String())
			}
		})
	}
}

// A task of a batch can be lost before it is its turn.
func TestALeaseThatIsLostBeforeTheHandler(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newQueue("a", "b")
		q.batch = 2
		q.refuse = func(op, id string) error {
			if op == "renew" && id == "b" {
				return domain.ErrTaskNotFound
			}
			return nil
		}
		var ran []string
		w := q.run(t, Config{BatchSize: 2}, func(_ context.Context, task Task) Result {
			ran = append(ran, task.ID)
			time.Sleep(30 * time.Second)
			return Completed(nil)
		})
		after(31 * time.Second)
		if !slices.Equal(ran, []string{"a"}) || len(w.ends()) != 1 || w.logged("before its handler began") != 1 {
			t.Errorf("the handler ran for %v, and the log is\n%s", ran, w.log.String())
		}
	})
}

// Without the scope to renew a lease, a handler can still end in time.
func TestLeasesThatCannotBeRenewed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newQueue("a", "b")
		q.refuse = fails("renew", domain.ErrForbidden, time.Hour)
		w := q.run(t, Config{Concurrency: 2}, takes(50*time.Second, Completed(nil)))
		after(time.Minute)
		if n := len(q.tellings()); n != 2 || w.logged("leases cannot be renewed") != 1 {
			t.Errorf("%d tasks are done, and the log is\n%s", n, w.log.String())
		}
	})
}

// The server can hand a task out again to the worker that has it still. The handler of
// the first delivery must not decide about the second.
func TestATaskThatIsHandedOutAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newQueue("a")
		causes := map[int]error{}
		w := q.run(t, Config{Concurrency: 2}, func(ctx context.Context, task Task) Result {
			select {
			case <-ctx.Done():
				causes[task.Attempts] = context.Cause(ctx)
				return Failed("the first one")
			case <-time.After(10 * time.Second):
				return Completed(nil)
			}
		})
		after(time.Second)
		q.mu.Lock()
		delete(q.held, "a") // the server has taken it back
		q.put(q.tasks["a"])
		q.mu.Unlock()
		after(11 * time.Second)
		if told := q.only(t); told.kind != resultCompleted {
			t.Errorf("the server was told %+v", told)
		}
		if !errors.Is(causes[1], ErrLeaseLost) || causes[2] != nil {
			t.Errorf("the causes are %v", causes)
		}
		if ends := w.ends(); len(ends) != 2 || !errors.Is(ends[0].err, ErrLeaseLost) || ends[1].err != nil {
			t.Errorf("OnSettled was told %v", ends)
		}
	})
}

func TestACancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newQueue("a", "b")
		var cause error
		w := q.run(t, Config{Concurrency: 2}, func(ctx context.Context, task Task) Result {
			if task.ID == "b" {
				return takes(time.Minute, Completed(nil))(ctx, task)
			}
			return obeys(time.Hour, Cancelled(), &cause)(ctx, task)
		})
		after(time.Second)
		q.mu.Lock()
		q.cancels["a"] = "a typo"
		q.mu.Unlock()
		after(20 * time.Second) // the next renewal tells it
		if told := q.only(t); told.kind != resultCancelled || w.onlyEnd(t) != nil {
			t.Errorf("the server was told %+v", told)
		}
		if !errors.Is(cause, ErrCancelRequested) || !strings.Contains(cause.Error(), "a typo") {
			t.Errorf("the cause is %v", cause)
		}
		after(time.Minute)
		if n := len(q.tellings()); n != 2 {
			t.Errorf("the other task was cancelled too: %+v", q.tellings())
		}
	})
}

// A handler may be done when the cancel comes, and the time of a handler may be over
// when it stops for one.
func TestACancelAtTheEndOfRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newQueue("a", "b")
		q.cancels["a"] = ""
		w := q.run(t, Config{Concurrency: 2, DrainTimeout: time.Minute}, func(context.Context, Task) Result {
			time.Sleep(62*time.Second - 500*time.Millisecond) // longer than the drain, not than the grace
			return Cancelled()
		})
		after(time.Second)
		if took, err := w.stop(); err != nil || took != 60*time.Second+500*time.Millisecond {
			t.Errorf("Run went on for %v and returned %v", took, err)
		}
		if kinds := q.kinds(); kinds["a"] != resultCancelled || kinds["b"] != resultDeferred {
			t.Errorf("the tasks ended as %v: only one of them was to be cancelled", kinds)
		}
	})
}

// A cancel that comes before the handler begins ends the task without it.
func TestACancelBeforeTheHandler(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newQueue("a", "b")
		q.batch = 2
		var ran []string
		w := q.run(t, Config{BatchSize: 2}, func(_ context.Context, task Task) Result {
			ran = append(ran, task.ID)
			q.mu.Lock()
			q.cancels["b"] = "too late"
			q.mu.Unlock()
			time.Sleep(30 * time.Second)
			return Completed(nil)
		})
		after(31 * time.Second)
		if told := q.kinds(); !slices.Equal(ran, []string{"a"}) || told["b"] != resultCancelled || len(w.ends()) != 1 {
			t.Errorf("the handler ran for %v, and the server was told %v", ran, told)
		}
	})
}

// On a stream a cancel can come before its task.
func TestACancelCanComeBeforeItsTask(t *testing.T) {
	r := &run{}
	r.handling, r.interrupt = context.WithCancelCause(t.Context())
	take := func(id string) *holding {
		h := r.held.take(r, []delivery{deliveryOf(Task{ID: id}, time.Time{}, time.Time{})})[0]
		t.Cleanup(h.release)
		return h
	}
	r.held.cancel("a", "wrong input")
	if h := take("a"); !h.isCancelled() || !strings.Contains(context.Cause(h.ctx).Error(), "wrong input") {
		t.Errorf("the cancel is lost: %v", context.Cause(h.ctx))
	}
	if take("a").isCancelled() {
		t.Error("the cancel has met the task twice")
	}
	// Most of these are about tasks that the client has just settled, and must not meet
	// a new task under the same ID later.
	r.held.cancel("b", "")
	r.held.early["b"] = earlyCancel{at: time.Now().Add(-earlyCancelFor)}
	if take("b").isCancelled() {
		t.Error("an old cancel has met a new task")
	}
	for range 2 {
		for i := range maxEarlyCancels + 10 {
			r.held.cancel(string(rune('A'+i)), "")
		}
	}
	if n := len(r.held.early); n > maxEarlyCancels {
		t.Errorf("the client remembers %d cancels", n)
	}
	for id := range r.held.early {
		r.held.early[id] = earlyCancel{at: time.Now().Add(-earlyCancelFor)}
	}
	if r.held.cancel("c", ""); len(r.held.early) != 1 {
		t.Errorf("the client remembers %d cancels, want the new one alone", len(r.held.early))
	}
}

func TestReportProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newQueue("a")
		var errs []error
		var late Task
		w := q.run(t, Config{}, func(ctx context.Context, task Task) Result {
			late = task
			errs = append(errs, task.ReportProgress(ctx, map[string]int{"percent": 10}))
			q.mu.Lock()
			q.refuse = fails("report", errUnsent, 5*time.Second)
			q.mu.Unlock()
			errs = append(errs, task.ReportProgress(ctx, 20))
			q.mu.Lock()
			q.refuse = fails("report", errUnclear, time.Hour)
			q.mu.Unlock()
			began := time.Now()
			errs = append(errs, task.ReportProgress(ctx, 30))
			if took := time.Since(began); took != reportTimeout {
				t.Errorf("a report gave up after %v, want %v", took, reportTimeout)
			}
			errs = append(errs, task.ReportProgress(ctx, func() {}))
			return Completed(nil)
		})
		after(time.Minute)
		if len(errs) != 4 || errs[0] != nil || errs[1] != nil || !errors.Is(errs[2], domain.ErrOutcomeUnknown) || errs[3] == nil {
			t.Errorf("the reports returned %v", errs)
		}
		if want := []string{`{"percent":10}`, "20"}; !slices.Equal(q.values, want) {
			t.Errorf("the server has stored %q, want %q", q.values, want)
		}
		if _, err := w.stop(); err != nil {
			t.Fatal(err)
		}
		if err := late.ReportProgress(t.Context(), 1); !errors.Is(err, errOver) {
			t.Errorf("a report after the end of Run returned %v", err)
		}
	})
}

// The answer to a report says what the one to a renewal does.
func TestReportProgressTellsMore(t *testing.T) {
	for name, c := range map[string]struct {
		prepare         func(q *queue)
		cause, reported error
	}{
		"a cancel": {func(q *queue) { q.cancels["a"] = "" }, ErrCancelRequested, nil},
		"the end of the lease": {func(q *queue) {
			q.refuse = fails("report", domain.ErrNotLeaseOwner, time.Hour)
		}, ErrLeaseLost, ErrLeaseLost},
	} {
		synctest.Test(t, func(t *testing.T) {
			q := newQueue("a")
			c.prepare(q)
			var cause, reported error
			q.run(t, Config{}, func(ctx context.Context, task Task) Result {
				reported = task.ReportProgress(ctx, 1)
				<-ctx.Done()
				cause = context.Cause(ctx)
				return Cancelled()
			})
			synctest.Wait()
			if !errors.Is(cause, c.cause) || !errors.Is(reported, c.reported) {
				t.Errorf("%s: the report returned %v, and the cause is %v", name, reported, cause)
			}
		})
	}
}

// Of several reports for a task one is under way at a time, because an older value could
// be the one that stays.
func TestReportsOfATaskGoInTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newQueue("a")
		slow := &slowReports{queue: q}
		w := q.client(t, Config{})
		w.open = func(r *run) transport {
			q.worker = r
			return slow
		}
		ctx, cancel := context.WithCancel(t.Context())
		err := w.Run(ctx, func(ctx context.Context, task Task) Result {
			reports := make(chan error)
			for i := range 3 {
				go func() { reports <- task.ReportProgress(ctx, i) }()
			}
			for range 3 {
				if err := <-reports; err != nil {
					t.Error(err)
				}
			}
			brief, end := context.WithTimeout(ctx, time.Millisecond)
			defer end()
			go func() { reports <- task.ReportProgress(ctx, 3) }()
			synctest.Wait()
			if err := task.ReportProgress(brief, 4); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("a report that had no time to wait for the other one returned %v", err)
			}
			<-reports
			cancel()
			return Completed(nil)
		})
		if err != nil || slow.together {
			t.Errorf("Run returned %v, and two reports were under way at a time: %t", err, slow.together)
		}
	})
}

type slowReports struct {
	*queue
	busy, together bool
}

func (q *slowReports) report(ctx context.Context, taskID string, value []byte) (bool, error) {
	q.together = q.together || q.busy
	q.busy = true
	time.Sleep(time.Second)
	q.busy = false
	return q.queue.report(ctx, taskID, value)
}

// A handler can be tested without a server.
func TestReportProgressWithoutAClient(t *testing.T) {
	if err := (Task{}).ReportProgress(t.Context(), 1); err != nil {
		t.Error(err)
	}
}
