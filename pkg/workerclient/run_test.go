package workerclient

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/internal/remote"
)

func TestTheHandlersOfAWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var now, most atomic.Int32
		q := newQueue("a", "b", "c", "d", "e", "f", "g")
		w := q.run(t, Config{Concurrency: 3}, func(context.Context, Task) Result {
			defer now.Add(-1)
			if n := now.Add(1); n > most.Load() {
				most.Store(n)
			}
			time.Sleep(time.Second)
			return Completed(nil)
		})
		after(2 * time.Second)
		if n := len(q.tellings()); n != 6 || most.Load() != 3 {
			t.Errorf("after 2 seconds %d tasks are done by %d handlers at a time, want 6 by 3", n, most.Load())
		}
		after(time.Second)
		if n := len(w.ends()); n != 7 {
			t.Errorf("OnSettled was called %d times, want 7", n)
		}
	})
}

// The next claim does not wait until the last result is stored, but the next handler
// does.
func TestAPlaceClaimsWhileItsResultIsStored(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newQueue("a", "b", "c")
		q.refuse = fails("settle", errUnsent, 10*time.Second)
		var began atomic.Int32
		q.run(t, Config{}, func(context.Context, Task) Result {
			began.Add(1)
			return Completed(nil)
		})
		after(9 * time.Second)
		q.mu.Lock()
		held := len(q.held)
		q.mu.Unlock()
		if held != 2 || began.Load() != 1 {
			t.Errorf("the worker holds %d tasks and has begun %d, want 2 and 1", held, began.Load())
		}
		if after(10 * time.Second); began.Load() != 3 {
			t.Errorf("%d handlers have begun after the outage, want 3", began.Load())
		}
	})
}

func TestTheTasksOfABatchRunInTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newQueue("a", "b", "c")
		q.batch, q.lease = 3, 3*time.Second
		var order []string
		q.run(t, Config{BatchSize: 3}, func(_ context.Context, task Task) Result {
			order = append(order, fmt.Sprint(task.ID, task.Attempts))
			time.Sleep(10 * time.Second)
			return Completed(nil)
		})
		after(31 * time.Second)
		// Their leases are renewed while they wait.
		if want := []string{"a1", "b1", "c1"}; !slices.Equal(order, want) || len(q.tellings()) != 3 {
			t.Errorf("the handlers ran for %v, and %d are done", order, len(q.tellings()))
		}
	})
}

func TestTheEndOfRun(t *testing.T) {
	stubborn := takes(time.Hour, Completed(nil))
	var cause error
	cases := map[string]struct {
		drain   time.Duration
		handler Handler
		takes   time.Duration
		told    outcome
		settled []error // that the error of OnSettled matches; nil for none
	}{
		"a handler that is done in time": {
			handler: takes(20*time.Second, Failed("no")), takes: 19 * time.Second,
			told: outcome{kind: resultFailed, reason: "no"}, settled: []error{nil},
		},
		"a handler that stops when its time is over": {
			handler: obeys(time.Hour, Failed("interrupted"), &cause), takes: 25 * time.Second,
			told: outcome{kind: resultDeferred, reason: notDone}, settled: []error{context.Canceled},
		},
		"one that is done then": {
			drain: 5 * time.Second, handler: obeys(time.Hour, Completed(nil), &cause), takes: 5 * time.Second,
			told: outcome{kind: resultCompleted}, settled: []error{nil},
		},
		"no time at all": {
			drain: -1, handler: obeys(time.Hour, Nack(0, "x"), &cause), takes: 0,
			told: outcome{kind: resultDeferred, reason: notDone}, settled: []error{context.Canceled},
		},
		"a handler that does not stop": {
			drain: 5 * time.Second, handler: stubborn, takes: 6 * time.Second,
			told: outcome{kind: resultDeferred, reason: notDone},
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cause = nil
				q := newQueue("a")
				w := q.run(t, Config{DrainTimeout: c.drain}, c.handler)
				after(time.Second)
				q.add("b") // is not claimed any more
				synctest.Wait()
				w.cancel()
				if took, err := w.stop(); took != c.takes || err != nil {
					t.Errorf("Run went on for %v and returned %v, want %v and nil", took, err, c.takes)
				}
				told := q.tellings()
				if len(told) == 0 || !same(told[0].outcome, c.told) || told[0].id != "a" {
					t.Errorf("the server was told %+v, want %+v", told, c.told)
				}
				ends := w.ends()
				if len(ends) != len(c.settled) {
					t.Fatalf("OnSettled was called for %v, want %v", ends, c.settled)
				}
				for i, want := range c.settled {
					if !errors.Is(ends[i].err, want) {
						t.Errorf("OnSettled was told %v, want %v", ends[i].err, want)
					}
				}
				if cause != nil && !errors.Is(cause, context.Canceled) {
					t.Errorf("the cause is %v, want that of the context of Run", cause)
				}
				time.Sleep(time.Hour) // for the handler that does not stop
				synctest.Wait()
				if len(q.tellings()) != len(told) || len(w.ends()) != len(ends) {
					t.Error("what the handler returned was not dropped")
				}
			})
		})
	}
}

func same(a, b outcome) bool {
	return a.kind == b.kind && string(a.body) == string(b.body) && a.reason == b.reason && a.delaySeconds == b.delaySeconds
}

func TestTheEndOfRunGivesBackWhatWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newQueue("a", "b", "c")
		q.batch = 3
		w := q.run(t, Config{BatchSize: 3}, takes(10*time.Second, Completed(nil)))
		after(time.Second)
		if took, err := w.stop(); took != 9*time.Second || err != nil {
			t.Errorf("Run went on for %v and returned %v", took, err)
		}
		if kinds := q.kinds(); kinds["a"] != resultCompleted || kinds["b"] != resultDeferred || kinds["c"] != resultDeferred {
			t.Errorf("the tasks ended as %v", kinds)
		}
		if ends := w.ends(); len(ends) != 1 {
			t.Errorf("OnSettled was called for tasks without a handler: %v", ends)
		}
	})
}

// When the server does not answer either, Run does not wait for it longer than for a
// handler.
func TestTheEndOfRunWithoutAServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newQueue("a")
		q.refuse = fails("settle", errUnsent, time.Hour)
		w := q.run(t, Config{DrainTimeout: 10 * time.Second}, takes(time.Second, Completed(nil)))
		after(2 * time.Second)
		if took, err := w.stop(); took != 14*time.Second || err != nil {
			t.Errorf("Run went on for %v and returned %v, want 14s and nil", took, err)
		}
		if err := w.onlyEnd(t); !errors.Is(err, errUnsent) {
			t.Errorf("OnSettled was told %v", err)
		}
	})
}

func TestClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newQueue("a")
		var cause error
		w := q.run(t, Config{}, obeys(time.Hour, Failed("interrupted"), &cause))
		after(time.Second)
		var closing sync.WaitGroup
		for range 3 {
			closing.Go(func() {
				if err := w.Close(); err != nil {
					t.Error(err)
				}
			})
		}
		began := time.Now()
		closing.Wait()
		<-w.over
		if took := time.Since(began); took != 0 {
			t.Errorf("Close waited %v for a handler that stops at once", took)
		}
		if !errors.Is(w.err, remote.ErrClosed) || !errors.Is(cause, remote.ErrClosed) {
			t.Errorf("Run returned %v, and the cause of the handler is %v", w.err, cause)
		}
		if told := q.only(t); told.kind != resultDeferred {
			t.Errorf("the server was told %+v", told)
		}
		if err := w.Run(t.Context(), takes(0, Completed(nil))); !errors.Is(err, remote.ErrClosed) {
			t.Errorf("Run after Close returned %v", err)
		}
	})
}

func TestCloseFromAHandler(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newQueue("a")
		w := q.client(t, Config{})
		err := w.Run(t.Context(), func(context.Context, Task) Result {
			_ = w.Close()
			return Completed(nil)
		})
		if !errors.Is(err, remote.ErrClosed) {
			t.Errorf("Run returned %v", err)
		}
		synctest.Wait()
	})
}

func TestOneRunAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newQueue("a")
		w := q.run(t, Config{}, takes(time.Second, Completed(nil)))
		synctest.Wait()
		if err := w.Run(t.Context(), takes(0, Completed(nil))); err == nil || !strings.Contains(err.Error(), "runs already") {
			t.Errorf("a second Run returned %v", err)
		}
		if _, err := w.stop(); err != nil {
			t.Fatal(err)
		}
		// After the first one there can be another.
		q.add("b")
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if err := w.Run(ctx, takes(time.Second, Completed(nil))); err != nil || len(q.tellings()) != 2 {
			t.Errorf("the next Run returned %v, and %d tasks are done", err, len(q.tellings()))
		}
	})
}

func TestRunNeedsAHandler(t *testing.T) {
	w := newQueue().client(t, Config{})
	if err := w.Run(t.Context(), nil); err == nil {
		t.Error("Run took no handler for one")
	}
}

func TestAClaimThatIsRefusedForGood(t *testing.T) {
	for _, code := range []error{domain.ErrUnauthorized, domain.ErrForbidden, domain.ErrEventTypeNotAllowed, domain.ErrInvalidRequest} {
		synctest.Test(t, func(t *testing.T) {
			q := newQueue("a")
			w := q.run(t, Config{Concurrency: 2}, takes(time.Minute, Completed(nil))) // longer than the drain
			after(10 * time.Second)
			q.mu.Lock()
			q.refuse = fails("claim", code, time.Hour)
			q.mu.Unlock()
			q.add("b") // ends the long poll of the other place
			began := time.Now()
			<-w.over
			if !errors.Is(w.err, code) || time.Since(began) != 26*time.Second {
				t.Errorf("Run returned %v after %v, want %v after its drain", w.err, time.Since(began), code)
			}
			time.Sleep(time.Hour)
		})
	}
}

func TestAnOutage(t *testing.T) {
	noLeader := domain.ErrLeaderUnavailable.Withf("no leader")
	noLeader.RetryAfter = time.Second
	source := &remote.SourceError{Err: fmt.Errorf("%w: the vault is sealed", domain.ErrUnauthorized)}
	for name, err := range map[string]error{
		"no server": errUnsent, "no leader": noLeader, "no token": source, "a stranger": errors.New("404"),
		"a store that fails": domain.ErrInternal, "a claim that may have gone through": domain.ErrOutcomeUnknown,
		"a code of a later server": &domain.Error{Code: "not_heard_of", Message: "why"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				q := newQueue()
				w := q.run(t, Config{Concurrency: 4}, takes(0, Completed(nil)))
				after(time.Minute)
				q.mu.Lock()
				q.refuse = fails("claim", err, 5*time.Minute)
				q.claims = 0
				q.put(Task{ID: "a"}) // ends the long polls
				q.mu.Unlock()
				after(5 * time.Minute)
				q.mu.Lock()
				claims := q.claims
				q.mu.Unlock()
				// Each place asks every 2.5 to 5 seconds, and more often in the beginning.
				if claims < 4*60 || claims > 4*140 {
					t.Errorf("4 places have claimed %d times in 5 minutes", claims)
				}
				if n := len(q.tellings()); n != 0 {
					t.Fatalf("%d tasks were done in the outage", n)
				}
				after(time.Minute)
				if n := len(q.tellings()); n != 1 {
					t.Errorf("%d tasks were done after the outage", n)
				}
				if begin, end := w.logged("no tasks can be claimed"), w.logged("can be claimed again"); begin != 1 || end != 1 {
					t.Errorf("the log has %d begins and %d ends of the outage:\n%s", begin, end, w.log.String())
				}
				if _, err := w.stop(); err != nil {
					t.Errorf("Run returned %v", err)
				}
			})
		})
	}
}

// One connection that breaks is not worth a line in the log.
func TestAConnectionThatBreaksOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newQueue("a")
		broke := false
		q.refuse = func(op, _ string) error {
			if op == "claim" && !broke {
				broke = true
				return errUnclear
			}
			return nil
		}
		w := q.run(t, Config{}, takes(0, Completed(nil)))
		after(time.Minute)
		if len(q.tellings()) != 1 || w.logged("level=WARN") != 0 {
			t.Errorf("%d tasks are done, and the log is\n%s", len(q.tellings()), w.log.String())
		}
	})
}

// A server that has no task has to hold the claim. One that does not is not asked
// without an end.
func TestAServerThatDoesNotWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		eager := &eagerQueue{queue: newQueue()}
		w := eager.client(t, Config{})
		w.open = func(*run) transport { return eager }
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		if err := w.Run(ctx, takes(0, Completed(nil))); err != nil {
			t.Fatal(err)
		}
		if n := eager.asked.Load(); n > 40 {
			t.Errorf("the server was asked %d times in a minute", n)
		}
	})
}

type eagerQueue struct {
	*queue
	asked atomic.Int32
}

func (q *eagerQueue) claim(context.Context) ([]delivery, error) {
	q.asked.Add(1)
	return nil, nil
}

func TestAHandlerThatDoesNotReturnAResult(t *testing.T) {
	handlers := map[string]struct {
		h      Handler
		reason string
	}{
		"the zero Result": {takes(0, Result{}), "zero value"},
		"a panic":         {func(context.Context, Task) Result { panic("boom") }, "the handler panicked: boom"},
		"the end of its goroutine": {func(context.Context, Task) Result {
			runtime.Goexit()
			return Completed(nil)
		}, "ended its goroutine"},
	}
	for name, c := range handlers {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				q := newQueue("a")
				w := q.run(t, Config{}, c.h)
				synctest.Wait()
				if told := q.only(t); told.kind != resultNackedWithBackoff || !strings.Contains(told.reason, c.reason) {
					t.Errorf("the server was told %+v", told)
				}
				if err := w.onlyEnd(t); err == nil || !strings.Contains(err.Error(), c.reason) {
					t.Errorf("OnSettled was told %v", err)
				}
				if stack := w.logged("run_test.go"); (name == "a panic") != (stack > 0) {
					t.Errorf("the log has the stack %d times:\n%s", stack, w.log.String())
				}
				// The place goes on.
				q.add("b")
				synctest.Wait()
				if n := len(q.tellings()); n != 2 {
					t.Errorf("the server was told about %d tasks, want 2", n)
				}
			})
		})
	}
}

// What the caller has put into the context of Run reaches the handlers.
func TestTheContextOfAHandler(t *testing.T) {
	type key struct{}
	synctest.Test(t, func(t *testing.T) {
		w := newQueue("a").client(t, Config{})
		ctx, cancel := context.WithCancel(context.WithValue(t.Context(), key{}, "value"))
		var got any
		var kept context.Context
		err := w.Run(ctx, func(ctx context.Context, _ Task) Result {
			cancel()
			synctest.Wait()
			got, kept = ctx.Value(key{}), ctx
			if ctx.Err() != nil {
				t.Error("the end of the context of Run has ended that of its handler")
			}
			return Completed(nil)
		})
		if err != nil || got != "value" || kept.Err() == nil {
			t.Errorf("got %v and the value %v; the context after the handler: %v", err, got, kept.Err())
		}
	})
}
