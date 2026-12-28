package workerclient

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"

	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/internal/remote"
)

// moment is a time in which only the first pause of a client fits.
const moment = 100 * time.Millisecond

// tookLess fails the test when more than most has passed since began.
func tookLess(t *testing.T, began time.Time, most time.Duration, what string) {
	t.Helper()
	if took := time.Since(began); took > most {
		t.Errorf("%s after %v, want %v at most", what, took, most)
	}
}

// The worker repeats on its next stream what had no answer on the last one. It knows that
// a result was stored when the server says that the task is no longer in progress: nobody
// else can have ended it while the lease lasted.
func TestAStreamThatBreaks(t *testing.T) {
	for name, second := range map[string]*domain.Error{"before the result was stored": nil, "after it was stored": domain.ErrTaskNotInProgress} {
		t.Run(name, func(t *testing.T) {
			onStage(t, 1, func(st *stage) {
				w := st.run(Config{}, takes(10*time.Second, Completed(nil)))
				s := st.node(1).open()
				s.ready(1)
				s.hand("a")
				first, _ := s.told("a")
				began := time.Now()
				s.end(codes.Unavailable, nil)

				again := st.node(1).open()
				repeated, readys := again.told("a")
				tookLess(t, began, moment, "the worker is back")
				if repeated.GetResult().String() != first.GetResult().String() {
					t.Errorf("the worker said %v first and then %v", first, repeated)
				}
				again.answer(repeated, second)
				again.ready(1 - readys)
				if after(0); w.onlyEnd(t) != nil || w.logged("level=WARN") > 0 {
					t.Errorf("OnSettled was told %v, and the log has %s", w.onlyEnd(t), &w.log)
				}
			})
		})
	}
}

// A handler goes on while no node answers, and its result is delivered later. The log says
// once that the server is gone, and once that it is back.
func TestAStreamThatIsGoneForAWhile(t *testing.T) {
	onStage(t, 2, func(st *stage) {
		var cause error
		w := st.run(Config{Addr: st.node(1).Address}, obeys(5*time.Second, Failed("stopped"), &cause))
		s := st.node(1).open()
		s.ready(1)
		s.hand("a")
		synctest.Wait()
		st.node(1).Stop()
		time.Sleep(50 * time.Second) // most of the lease
		tries := st.node(1).Tries()
		if tries < 10 || tries > 40 {
			t.Errorf("the worker has tried %d times to connect in 50 seconds", tries)
		}
		st.node(1).Start()
		back := st.node(1).open()
		if event, _ := back.about("a"); event.GetResult().GetStatus() != "COMPLETED" {
			t.Errorf("the worker said %v; the cause was %v", event, cause)
		}
		after(remote.LongestPause)
		if w.onlyEnd(t) != nil || w.logged("no tasks can be claimed") != 1 || w.logged("tasks can be claimed again") != 1 {
			t.Errorf("OnSettled was told %v, and the log has %s", w.onlyEnd(t), &w.log)
		}
	})
}

// A server that takes a message and never answers it is left for another one.
func TestAServerThatFallsSilent(t *testing.T) {
	onStage(t, 2, func(st *stage) {
		w := st.run(Config{}, done)
		n, other := st.node(1), st.node(2)
		var s *side
		select {
		case came := <-n.Came:
			s = came.As.(*side)
		case came := <-other.Came:
			s, n, other = came.As.(*side), other, n
		}
		s.welcome()
		s.ready(1)
		s.hand("a")
		s.told("a")
		began := time.Now()
		next := other.open()
		if took := time.Since(began); took != usual.silence {
			t.Errorf("the worker has left the server after %v, want %v", took, usual.silence)
		}
		<-s.Over
		event, readys := next.told("a")
		next.answer(event, nil)
		next.ready(1 - readys)
		if after(0); w.onlyEnd(t) != nil || n.Tries() != 1 {
			t.Errorf("OnSettled was told %v, and the silent node was tried %d times", w.onlyEnd(t), n.Tries())
		}
	})
}

// What comes to nothing at one node is tried at the next one at once.
func TestANodeThatTakesNoStream(t *testing.T) {
	for name, c := range map[string]struct {
		answer func(*side) // nil for a node that is down
		after  time.Duration
	}{
		"it is down":                   {nil, 0},
		"it says nothing to the Hello": {func(*side) {}, usual.silence},
		"it leads nothing":             {func(s *side) { s.notLeader("") }, 0},
		"it does not say who it is":    {func(s *side) { s.answer(endingOnStream("a", outcome{kind: resultCompleted}), nil) }, 0},
		"it cannot check the token":    {func(s *side) { s.end(codes.Unavailable, domain.ErrAuthUnavailable) }, 0},
		"the Hello came too late":      {func(s *side) { s.end(codes.DeadlineExceeded, nil) }, 0},
	} {
		t.Run(name, func(t *testing.T) {
			onStage(t, 2, func(st *stage) {
				if n := st.node(1); c.answer != nil {
					n.each(c.answer)
				} else {
					n.Stop()
				}
				// The client begins with any of the nodes, so this one is the first of some
				// of the workers.
				workers := make([]*worker, 12)
				began := time.Now()
				for i := range workers {
					workers[i] = st.run(Config{}, done)
				}
				var last time.Duration
				for range workers {
					st.node(2).open()
					last = time.Since(began)
				}
				if last != c.after || st.node(1).Tries() == 0 {
					t.Errorf("the last worker came after %v, want %v", last, c.after)
				}
				for _, w := range workers {
					if w.logged("level=WARN") > 0 {
						t.Errorf("one node of two is no outage, and the log has %s", &w.log)
					}
				}
			})
		})
	}
}

// A node that stops tells its workers to go. They ask for tasks at the next node without
// a pause, and wait on the old stream for the answers that are still owed.
func TestADrain(t *testing.T) {
	onStage(t, 2, func(st *stage) {
		w := st.run(Config{Addr: st.node(1).Address, Concurrency: 2}, takes(10*time.Second, Completed(nil)))
		old := st.node(1).open()
		old.ready(2)
		old.hand("a")
		result, _ := old.told("a") // and no answer yet
		began := time.Now()
		old.drain(st.node(2).Address)
		old.hand("late") // was claimed when the node began to drain

		next := st.node(2).open()
		tookLess(t, began, moment, "the worker is at the next node")
		next.ready(1) // "late" has the other place
		time.Sleep(5 * time.Second)
		old.answer(result, nil)
		old.Closed()
		if event, _ := next.about("late"); time.Since(began) < 10*time.Second || event.GetResult() == nil {
			t.Errorf("the worker said %v after %v", event, time.Since(began))
		}
		after(0)
		if ends := w.ends(); len(ends) != 2 || ends[0] != (settled{"a", nil}) || ends[1] != (settled{"late", nil}) {
			t.Errorf("OnSettled was called with %v", ends)
		}
		if w.logged("level=WARN") > 0 {
			t.Errorf("a drain is no failure, and the log has %s", &w.log)
		}
	})
}

// A task that comes late, on the last stream, takes a place for which the next stream has a
// Ready already. That Ready is for the place that is free next. When a task comes for it
// before that, the task goes back, and once more when the answer to that is lost.
func TestATaskThatTakesThePlaceOfAnother(t *testing.T) {
	for name, tooEarly := range map[string]bool{"and is done before the other comes": false, "when the other comes": true} {
		t.Run(name, func(t *testing.T) {
			onStage(t, 2, func(st *stage) {
				st.run(Config{Addr: st.node(1).Address}, takes(10*time.Second, Completed(nil)))
				old := st.node(1).open()
				old.ready(1)
				old.drain(st.node(2).Address)
				next := st.node(2).open()
				next.ready(1)
				old.hand("late")
				synctest.Wait()
				if tooEarly {
					next.hand("other")
					first, _ := next.told("other")
					next.end(codes.Unavailable, nil)
					last := st.node(1).open()
					again, _ := last.about("other")
					if back := first.GetDefer(); back.GetDelaySeconds() != 0 || !strings.Contains(back.GetReason(), "no place") || !proto.Equal(first, again) {
						t.Errorf("the worker said %v and then %v, want the task back", first, again)
					}
					if _, readys := last.about("late"); readys == 0 {
						last.ready(1)
					}
					last.Quiet(time.Minute)
					return
				}
				if _, readys := next.about("late"); readys > 0 {
					t.Error("the worker has asked again, and has one place")
				}
				next.Quiet(time.Minute)
				next.hand("other")
				if event, _ := next.about("other"); event.GetResult().GetStatus() != "COMPLETED" {
					t.Errorf("the worker said %v", event)
				}
			})
		})
	}
}

// A node that is no longer the leader ends its streams. The worker follows the leader that
// it names, also when that one is not in the settings, and goes back to these when the
// leader is gone.
func TestTheLeaderMoves(t *testing.T) {
	onStage(t, 2, func(st *stage) {
		w := st.run(Config{Addr: st.node(1).Address}, done)
		for range 3 {
			began := time.Now()
			first := st.node(1).open()
			first.ready(1)
			first.notLeader(st.node(2).Address)
			leader := st.node(2).open()
			tookLess(t, began, 2*moment, "the worker is at the leader")
			leader.ready(1)
			leader.hand("a")
			leader.about("a")
			time.Sleep(time.Minute)
			leader.end(codes.Unavailable, nil)
		}
		// The worker comes to a node that leads nothing from the beginning.
		first := st.node(1).knock()
		first.notLeader(st.node(2).Address)
		st.node(2).open()
		if w.logged("level=WARN") > 0 {
			t.Errorf("a leader that moves is no failure, and the log has %s", &w.log)
		}
	})
}

// Two nodes that take each other for the leader do not keep the client busy.
func TestNodesThatNameEachOther(t *testing.T) {
	onStage(t, 2, func(st *stage) {
		st.node(1).each(func(s *side) { s.notLeader(st.node(2).Address) })
		st.node(2).each(func(s *side) { s.notLeader(st.node(1).Address) })
		w := st.run(Config{}, done)
		after(time.Minute)
		if tries := st.node(1).Tries() + st.node(2).Tries(); tries < 20 || tries > 80 {
			t.Errorf("the worker has asked %d times in a minute", tries)
		}
		if w.logged("no tasks can be claimed") != 1 || w.logged("code=not_leader") != 1 {
			t.Errorf("the log does not have the outage once: %s", &w.log)
		}
		if _, err := w.stop(); err != nil {
			t.Errorf("Run returned %v", err)
		}
	})
}

// A server before v0.9.0 does not have this stream, and another one could be behind the
// address. This passes when the server is replaced, and the log says what is wrong.
func TestAServerWithoutThisStream(t *testing.T) {
	onStage(t, 1, func(st *stage) {
		n := st.node(1)
		n.Stop()
		n.Start(func(*grpc.Server) {})
		w := st.run(Config{}, done)
		after(time.Minute)
		if w.logged("v0.9.0 or later") != 1 {
			t.Errorf("the log does not say once what is wrong: %s", &w.log)
		}
		n.Stop()
		n.Start()
		n.open().ready(1)
	})
}

// tokens is a token source that returns one after the other, and the errors among them.
type tokens struct {
	all     []any
	refused []string
}

func (ts *tokens) next(_ context.Context, refused string) (string, error) {
	ts.refused = append(ts.refused, refused)
	got := ts.all[0]
	if len(ts.all) > 1 {
		ts.all = ts.all[1:]
	}
	if err, failed := got.(error); failed {
		return "", err
	}
	return got.(string), nil
}

func TestTheTokenOfAStream(t *testing.T) {
	invalid := func(s *side) { s.end(codes.Unauthenticated, domain.ErrUnauthorized) }
	for name, c := range map[string]struct {
		source  *tokens // nil for the static token
		refuse  []func(*side)
		lets    string   // the token that the server takes in the end
		ends    error    // what Run returns otherwise
		refused []string // what the source was called with
	}{
		"a token that is not valid": {nil, []func(*side){invalid}, "", domain.ErrUnauthorized, nil},
		"a token without a tenant": {nil, []func(*side){func(s *side) {
			s.end(codes.PermissionDenied, domain.ErrForbidden)
		}}, "", domain.ErrForbidden, nil},
		"a token of a binding": {nil, []func(*side){func(s *side) {
			s.end(codes.PermissionDenied, domain.ErrRouteNotAllowed)
		}}, "", domain.ErrRouteNotAllowed, nil},
		"a proxy that wants another one": {nil, []func(*side){func(s *side) {
			s.end(codes.Unauthenticated, nil)
		}}, "", domain.ErrUnauthorized, nil},
		"a proxy that lets nobody in": {nil, []func(*side){func(s *side) {
			s.end(codes.PermissionDenied, nil)
		}}, "", domain.ErrForbidden, nil},
		"a source":                      {&tokens{all: []any{"one"}}, nil, "one", nil, []string{""}},
		"a token that has ended":        {&tokens{all: []any{"one", "two"}}, []func(*side){invalid}, "two", nil, []string{"", "one"}},
		"another one that is not valid": {&tokens{all: []any{"one", "two"}}, []func(*side){invalid, invalid}, "", domain.ErrUnauthorized, []string{"", "one"}},
		"a source with one token":       {&tokens{all: []any{"one"}}, []func(*side){invalid}, "", domain.ErrUnauthorized, []string{"", "one"}},
		"a source that fails": {
			&tokens{all: []any{errors.New("down"), domain.ErrUnauthorized, "one"}}, nil, "one", nil, []string{"", "", ""},
		},
	} {
		t.Run(name, func(t *testing.T) {
			onStage(t, 1, func(st *stage) {
				var cfg Config
				if c.source != nil {
					cfg.TokenSource = c.source.next
				}
				w := st.run(cfg, done)
				for _, refuse := range c.refuse {
					refuse(st.node(1).knock())
				}
				if c.ends == nil {
					if s := st.node(1).open(); s.hello().GetToken() != c.lets {
						t.Errorf("the worker came with the token %q, want %q", s.hello().GetToken(), c.lets)
					}
				} else if <-w.over; !errors.Is(w.err, c.ends) {
					t.Errorf("Run returned %v, want %v", w.err, c.ends)
				}
				if c.source != nil && !slices.Equal(c.source.refused, c.refused) {
					t.Errorf("the source was called with %q, want %q", c.source.refused, c.refused)
				}
			})
		})
	}
}

// The server that cannot check a token says how long that may take.
func TestAServerThatCannotCheckTheToken(t *testing.T) {
	onStage(t, 1, func(st *stage) {
		w := st.run(Config{}, done)
		wait := *domain.ErrAuthUnavailable
		wait.RetryAfter = 30 * time.Second
		st.node(1).knock().end(codes.Unavailable, &wait)
		began := time.Now()
		st.node(1).open()
		if took := time.Since(began); took < 30*time.Second || took > 38*time.Second {
			t.Errorf("the worker came back after %v, want 30 to 38 seconds", took)
		}
		if w.logged("code=auth_unavailable") != 1 {
			t.Errorf("the log has %s", &w.log)
		}
	})
}

// The handlers finish although the server does not let the worker in any more, and Run
// then says why it stops.
func TestATokenThatEndsWhileAHandlerRuns(t *testing.T) {
	onStage(t, 1, func(st *stage) {
		w := st.run(Config{Concurrency: 2}, takes(10*time.Second, Completed(nil)))
		s := st.node(1).open()
		s.ready(2)
		s.hand("a")
		synctest.Wait()
		s.end(codes.Unavailable, nil)
		began := time.Now()
		st.node(1).each(func(s *side) { s.end(codes.Unauthenticated, domain.ErrUnauthorized) })
		<-w.over
		if !errors.Is(w.err, domain.ErrUnauthorized) || time.Since(began) < 9*time.Second {
			t.Errorf("Run returned %v after %v, want the refusal after the handler", w.err, time.Since(began))
		}
		if !errors.Is(w.onlyEnd(t), domain.ErrUnauthorized) {
			t.Errorf("OnSettled was told %v", w.onlyEnd(t))
		}
	})
}

// A worker that stops closes its stream, which makes the server give up its Readys. A task
// that was handed out in this moment goes back, on another stream.
func TestTheStopOfAStream(t *testing.T) {
	onStage(t, 1, func(st *stage) {
		w := st.run(Config{Concurrency: 2}, done)
		s := st.node(1).open()
		s.ready(2)
		w.cancel()
		synctest.Wait()
		s.hand("late")
		s.Closed()
		back := st.node(1).open()
		if event, _ := back.about("late"); event.GetDefer().GetReason() != notBegun {
			t.Errorf("the worker said %v, want the task back", event)
		}
		if took, err := w.stop(); took > 0 || err != nil {
			t.Errorf("Run went on for %v and returned %v", took, err)
		}
		if len(w.ends()) > 0 {
			t.Errorf("OnSettled was called with %v, and no handler has run", w.ends())
		}
	})
}

// The first stream of a worker that stops can last longer than the one on which its last
// result goes out.
func TestTheStopWaitsForNoOtherStream(t *testing.T) {
	onStage(t, 1, func(st *stage) {
		w := st.run(Config{Concurrency: 2}, takes(time.Second, Completed(nil)))
		s := st.node(1).open()
		s.ready(2)
		s.hand("a")
		synctest.Wait()
		began := time.Now()
		w.cancel()
		second := st.node(1).open()
		second.about("a")
		time.Sleep(time.Second)
		s.Closed()
		<-w.over
		if tookLess(t, began, 2*time.Second+moment, "Run returned"); w.err != nil {
			t.Errorf("Run returned %v", w.err)
		}
	})
}

func TestTheStopOfAStreamThatDoesNotEnd(t *testing.T) {
	for name, c := range map[string]struct {
		begin func(*node)
		takes time.Duration
	}{
		"while it waits for tasks": {func(n *node) { n.open().ready(1) }, usual.farewell},
		"in the pause of its only slot": {func(n *node) {
			s := n.open()
			s.ready(1)
			later := *domain.ErrRateLimited
			later.RetryAfter = time.Hour
			s.refuse(&later)
			after(time.Minute)
		}, 0},
		"in the handshake": {func(n *node) { n.knock() }, 0},
		"in an outage":     {func(n *node) { n.Stop(); after(time.Minute) }, 0},
	} {
		t.Run(name, func(t *testing.T) {
			onStage(t, 1, func(st *stage) {
				w := st.run(Config{}, done)
				c.begin(st.node(1))
				if took, err := w.stop(); took != c.takes || err != nil {
					t.Errorf("Run went on for %v and returned %v, want %v and nil", took, err, c.takes)
				}
			})
		})
	}
}

// Close ends the handler and gives its task back.
func TestCloseOnAStream(t *testing.T) {
	onStage(t, 1, func(st *stage) {
		var cause error
		w := st.run(Config{}, obeys(time.Hour, Nack(0, "stopped"), &cause))
		s := st.node(1).open()
		s.ready(1)
		s.hand("a")
		synctest.Wait()
		go func() { _ = w.Close() }()
		if event, _ := s.about("a"); event.GetDefer() == nil || !errors.Is(cause, remote.ErrClosed) {
			t.Errorf("the worker said %v, and the cause was %v", event, cause)
		}
		if <-w.over; !errors.Is(w.err, remote.ErrClosed) {
			t.Errorf("Run returned %v", w.err)
		}
	})
}
