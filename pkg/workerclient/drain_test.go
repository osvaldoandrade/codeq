package workerclient

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/timestamppb"

	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/internal/remote"
)

// grace is how long a node that stops answers its streams, unless its operator has chosen
// another time.
const grace = 15 * time.Second

// renewed returns the tasks of the heartbeats on the stream.
func (s *side) renewed() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.beats)
}

// A worker whose leases last until there is another leader does not hold up a node that
// stops, however long its handlers take. When it helps, it renews them first. What the
// handlers return goes to the next leader, once.
func TestAWorkerThatLeavesANodeThatStops(t *testing.T) {
	const hold = grace + time.Second // until a node that waits for somebody else has given its shards away
	for name, c := range map[string]struct {
		lease      time.Duration // 0 for a worker without a task
		since      time.Duration // the claim
		renewals   int
		takes      time.Duration // the handler
		leaderless time.Duration
	}{
		"it has no task":                                 {0, time.Second, 0, 0, time.Second / 2},
		"its lease lasts":                                {5 * time.Minute, time.Second, 0, 50 * time.Second, time.Second / 2},
		"its lease lasts when renewed":                   {time.Minute, 19 * time.Second, 1, 50 * time.Second, time.Second / 2},
		"its lease lasts, but only just":                 {46 * time.Second, 15 * time.Second, 1, 50 * time.Second, time.Second / 2},
		"its lease was renewed before":                   {100 * time.Second, 34 * time.Second, 1, 50 * time.Second, time.Second / 2},
		"somebody else stays there":                      {5 * time.Minute, time.Second, 0, 5 * time.Second, hold},
		"somebody else stays, and the lease is a minute": {time.Minute, 19 * time.Second, 1, 25 * time.Second, hold},
	} {
		t.Run(name, func(t *testing.T) {
			onStage(t, 2, func(st *stage) {
				w := st.run(Config{Concurrency: 2}, takes(c.takes, Completed(nil)))
				old, at, other := st.first()
				old.ready(2)
				places := 2
				if c.lease > 0 {
					old.lend(c.lease, "a")
					places--
				}
				time.Sleep(c.since)
				began := time.Now()
				old.drain("", grace)
				old.Closed()
				tookLess(t, began, moment, "the worker has left")
				at.Stop()
				if beats := old.renewed(); len(beats) != c.renewals {
					t.Errorf("the worker has renewed %v before it left, want %d renewals", beats, c.renewals)
				}
				next := other.knock()
				for ; time.Since(began) < c.leaderless; next = other.knock() { // the others still name the old leader
					next.notLeader(at.Address)
				}
				next.welcome()
				tookLess(t, began, c.leaderless+remote.LongestPause, "the worker is at the next leader")
				if next.ready(places); places == 1 {
					event, readys := next.about("a")
					next.ready(1 - readys)
					if after(0); event.GetResult().GetStatus() != "COMPLETED" || w.onlyEnd(t) != nil {
						t.Errorf("the worker said %v, and OnSettled was told %v", event, w.onlyEnd(t))
					}
				}
				next.Quiet(time.Minute)
				if w.logged("level=WARN") > 0 || w.logged("the node stops") != 1 {
					t.Errorf("a node that stops is no outage, and the log has %s", &w.log)
				}
			})
		})
	}
}

// Nobody else renews a lease or stores a result while the node that stops still leads. So
// a worker stays there when a task would be lost otherwise: without asking for another one,
// and without renewing its leases more often than before.
func TestAWorkerThatStaysAtANodeThatStops(t *testing.T) {
	const early, late = 5 * time.Second, 12 * time.Second // when the handlers are done
	for name, c := range map[string]struct {
		cfg   Config
		lend  func(s *side, id string)
		beats [2]int // the least and the most
	}{
		"its leases are short": {Config{}, func(s *side, id string) { s.lend(20*time.Second, id) }, [2]int{3, 3}},
		"one of its leases is short": {Config{}, func(s *side, id string) {
			s.lend(map[string]time.Duration{"early": 5 * time.Minute, "late": 20 * time.Second}[id], id)
		}, [2]int{2, 2}},
		"the server grants less than it asks for": {Config{LeaseSeconds: 300}, func(s *side, id string) {
			s.grant(20 * time.Second)
			s.lend(20*time.Second, id)
		}, [2]int{3, 3}},
		"the server grants less when it renews": {Config{}, func(s *side, id string) {
			s.grant(20 * time.Second)
			s.lend(time.Minute, id)
		}, [2]int{3, 3}},
		"the deadlines of its tasks come before": {Config{}, func(s *side, id string) {
			s.lendUntil(time.Now().Add(40*time.Second), 5*time.Minute, id)
		}, [2]int{2, 2}},
		"it may not renew its leases": {Config{}, func(s *side, id string) {
			s.refuseBeats(domain.ErrForbidden)
			s.lend(time.Minute, id)
		}, [2]int{2, 2}},
		"the server refuses to renew them": {Config{}, func(s *side, id string) {
			s.refuseBeats(domain.ErrInvalidRequest)
			s.lend(time.Minute, id)
		}, [2]int{6, 24}},
	} {
		t.Run(name, func(t *testing.T) {
			onStage(t, 2, func(st *stage) {
				c.cfg.Concurrency = 2
				w := st.run(c.cfg, func(_ context.Context, task Task) Result {
					time.Sleep(map[string]time.Duration{"early": early, "late": late}[task.ID])
					return Completed(nil)
				})
				old, _, other := st.first()
				old.ready(2)
				c.lend(old, "early")
				c.lend(old, "late")
				began := time.Now()
				time.Sleep(time.Second)
				old.drain("", grace)
				_, first := old.about("early")
				_, second := old.about("late")
				if took := time.Since(began); took != late || first+second > 0 {
					t.Errorf("the last result came after %v, and the worker has asked for %d tasks", took, first+second)
				}
				old.Closed()
				tookLess(t, began, late+moment, "the worker has left")
				other.open().ready(2)
				if beats := old.renewed(); len(beats) < c.beats[0] || len(beats) > c.beats[1] {
					t.Errorf("the worker has renewed %v while it stayed, want %d to %d", beats, c.beats[0], c.beats[1])
				}
				if w.logged("level=WARN") > 0 || len(w.ends()) != 2 || w.ends()[0].err != nil || w.ends()[1].err != nil {
					t.Errorf("OnSettled was called with %v, and the log has %s", w.ends(), &w.log)
				}
			})
		})
	}
}

// lendUntil is lend for a task with a deadline.
func (s *side) lendUntil(deadline time.Time, lease time.Duration, id string) {
	now := time.Now()
	s.stage.leases.Store(id, lease)
	s.Send(&workerv1.ServerEvent{Event: &workerv1.ServerEvent_Task{Task: &workerv1.TaskAssignment{Task: &workerv1.Task{
		Id: id, Command: "WORK", Attempts: 1, ClaimedAt: timestamppb.New(now), ExpiresAt: timestamppb.New(deadline),
		LeaseUntil: leaseEnd(now, lease),
	}}}})
}

// grant has the server renew no lease for longer than that.
func (s *side) grant(most time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.most = most
}

// refuseBeats has the server refuse to renew leases.
func (s *side) refuseBeats(why *domain.Error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refused = why
}

// The last tasks of a node come right before it says that it stops. The worker looks at
// their leases as well.
func TestATaskThatComesBeforeADrain(t *testing.T) {
	for range 50 {
		onStage(t, 2, func(st *stage) {
			st.run(Config{}, takes(time.Second, Completed(nil)))
			old, _, _ := st.first()
			old.ready(1)
			old.lend(20*time.Second, "a")
			old.drain("", grace)
			old.about("a")
			old.Closed()
		})
	}
}

// A lease that does not last until another node leads does so later, when less of the time
// is left. The worker leaves then, although its handler goes on.
func TestAWorkerLeavesAsSoonAsItCan(t *testing.T) {
	onStage(t, 2, func(st *stage) {
		st.run(Config{}, takes(4*time.Minute, Completed(nil)))
		old, _, other := st.first()
		old.ready(1)
		old.lend(time.Minute, "a")
		began := time.Now()
		old.drain("", 2*time.Minute)
		old.Quiet(2*time.Minute + succession - time.Minute)
		old.Closed()
		tookLess(t, began, 2*time.Minute+succession-time.Minute+20*time.Second+moment, "the worker has left")
		next := other.open()
		time.Sleep(time.Minute) // Next waits for no longer than that
		time.Sleep(time.Minute)
		if event, _ := next.about("a"); event.GetResult().GetStatus() != "COMPLETED" {
			t.Errorf("the worker said %v", event)
		}
	})
}

// A node can stop after the worker has left it for the next leader. It owes answers then,
// and nothing else that it says matters.
func TestADrainAfterTheWorkerHasLeft(t *testing.T) {
	onStage(t, 2, func(st *stage) {
		w := st.run(Config{Concurrency: 2}, takes(time.Second, Completed(nil)))
		old, _, other := st.first()
		old.ready(2)
		old.hand("a")
		result, _ := old.told("a")
		old.drain(other.Address, grace)
		next := other.open()
		next.ready(2)
		old.drain("", grace)
		old.answer(result, nil)
		old.Closed()
		next.Quiet(time.Second)
		next.hand("b")
		if _, readys := next.about("b"); readys != 1 || w.logged("the node stops") > 0 {
			t.Errorf("the worker has asked for %d tasks, want 1, and the log has %s", readys, &w.log)
		}
	})
}

// A task that is lost keeps nobody at a node that stops, although its handler goes on.
func TestALostTaskBeforeADrain(t *testing.T) {
	onStage(t, 2, func(st *stage) {
		w := st.run(Config{}, takes(time.Minute, Completed(nil)))
		old, _, _ := st.first()
		old.ready(1)
		old.lend(20*time.Second, "a")
		old.refuseBeats(domain.ErrNotLeaseOwner)
		began := time.Now()
		old.drain("", grace)
		old.Closed()
		tookLess(t, began, moment, "the worker has left")
		if after(time.Minute); !errors.Is(w.onlyEnd(t), ErrLeaseLost) {
			t.Errorf("OnSettled was told %v", w.onlyEnd(t))
		}
	})
}

// The time of the node can be over before a handler is done. The worker goes on as after
// every stream that has broken off.
func TestANodeThatWaitsNoLonger(t *testing.T) {
	onStage(t, 2, func(st *stage) {
		w := st.run(Config{Concurrency: 2}, takes(40*time.Second, Completed(nil)))
		old, at, other := st.first()
		old.ready(2)
		old.lend(20*time.Second, "a")
		old.drain("", grace)
		old.Quiet(grace)
		old.end(codes.Unavailable, nil)
		at.Stop()
		began, next := time.Now(), other.knock()
		for ; time.Since(began) < time.Second; next = other.knock() {
			next.notLeader(at.Address)
		}
		next.welcome()
		next.ready(1)
		if event, _ := next.about("a"); event.GetResult().GetStatus() != "COMPLETED" || len(next.renewed()) < 2 {
			t.Errorf("the worker said %v after %d renewals at the next leader", event, len(next.renewed()))
		}
		if after(0); w.onlyEnd(t) != nil || w.logged("level=WARN") > 0 {
			t.Errorf("OnSettled was told %v, and the log has %s", w.onlyEnd(t), &w.log)
		}
	})
}

// A worker that stops as well may not have the time to wait for the next leader. It stays
// for its last results, whatever its leases are.
func TestAWorkerThatStopsWithItsNode(t *testing.T) {
	t.Run("the node first", func(t *testing.T) {
		onStage(t, 2, func(st *stage) {
			w := st.run(Config{Concurrency: 2}, takes(10*time.Second, Completed(nil)))
			s, _, _ := st.first()
			s.ready(2)
			s.lend(20*time.Second, "a")
			s.drain("", grace)
			time.Sleep(time.Second)
			w.cancel()
			time.Sleep(time.Second)
			s.hand("late") // a node does not do that, and the task is not lost
			if event, _ := s.about("late"); event.GetDefer() == nil {
				t.Errorf("the worker said %v, want the task back", event)
			}
			s.about("a")
			began := time.Now()
			if <-w.over; w.err != nil || w.onlyEnd(t) != nil {
				t.Errorf("Run returned %v, and OnSettled was told %v", w.err, w.onlyEnd(t))
			}
			tookLess(t, began, 0, "Run returned")
		})
	})
	t.Run("the worker first", func(t *testing.T) {
		onStage(t, 2, func(st *stage) {
			w := st.run(Config{}, takes(10*time.Second, Completed(nil)))
			s, _, _ := st.first()
			s.ready(1)
			s.lend(5*time.Minute, "a")
			after(time.Second)
			w.cancel()
			after(time.Second)
			s.drain("", grace)
			s.about("a")
			if <-w.over; w.err != nil || w.onlyEnd(t) != nil {
				t.Errorf("Run returned %v, and OnSettled was told %v", w.err, w.onlyEnd(t))
			}
		})
	})
	t.Run("the worker first, and it waits for a task", func(t *testing.T) {
		onStage(t, 2, func(st *stage) {
			w := st.run(Config{}, done)
			s, _, _ := st.first()
			s.ready(1)
			w.cancel()
			time.Sleep(time.Second) // the node could still answer with a task
			began := time.Now()
			s.drain("", grace)
			<-w.over
			tookLess(t, began, 0, "Run returned")
		})
	})
	t.Run("the worker first, on its last stream", func(t *testing.T) {
		onStage(t, 2, func(st *stage) {
			w := st.run(Config{Concurrency: 2}, takes(10*time.Second, Completed(nil)))
			s, at, _ := st.first()
			s.ready(2)
			s.lend(5*time.Minute, "a")
			after(time.Second)
			w.cancel()
			s.Closed()
			last := at.open()
			event, _ := last.told("a")
			last.drain("", grace)
			last.Quiet(time.Second)
			last.answer(event, nil)
			if <-w.over; w.err != nil || w.onlyEnd(t) != nil {
				t.Errorf("Run returned %v, and OnSettled was told %v", w.err, w.onlyEnd(t))
			}
		})
	})
}

// No node leads for a while after the leader has said that it stops. The log has a warning
// when that takes longer than it can, when something else is wrong, and when the next
// leader is gone too.
func TestTheLogAfterADrain(t *testing.T) {
	leave := func(st *stage) (w *worker, at, other *node) {
		w = st.run(Config{}, done)
		old, at, other := st.first()
		old.ready(1)
		old.drain("", grace)
		old.Closed()
		return w, at, other
	}
	t.Run("no node leads", func(t *testing.T) {
		onStage(t, 2, func(st *stage) {
			w, at, other := leave(st)
			at.Stop()
			other.each(func(s *side) { s.notLeader(at.Address) })
			if after(grace + succession - time.Millisecond); w.logged("level=WARN") > 0 {
				t.Errorf("the log has %s", &w.log)
			}
			if after(remote.LongestPause); w.logged("no tasks can be claimed") != 1 {
				t.Errorf("the log does not have the outage once: %s", &w.log)
			}
		})
	})
	t.Run("no node can check the token", func(t *testing.T) {
		onStage(t, 2, func(st *stage) {
			w, at, other := leave(st)
			for _, n := range []*node{at, other} {
				n.each(func(s *side) { s.end(codes.Unavailable, domain.ErrAuthUnavailable) })
			}
			if after(time.Second); w.logged("code=auth_unavailable") != 1 {
				t.Errorf("the log has %s", &w.log)
			}
		})
	})
	t.Run("the next leader is gone too", func(t *testing.T) {
		onStage(t, 2, func(st *stage) {
			w, at, other := leave(st)
			at.Stop()
			other.open().ready(1)
			other.Stop()
			if after(time.Second); w.logged("no tasks can be claimed") != 1 {
				t.Errorf("the log has %s", &w.log)
			}
		})
	})
}
