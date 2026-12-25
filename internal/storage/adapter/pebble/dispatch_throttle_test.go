package pebble

import (
	"context"
	"math"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// These tests run the store under virtual time. The clock moves only when every
// goroutine sleeps, so it says exactly when a task was delivered. A claim that
// is woken gets up without any time passing; one that nobody wakes shows as the
// five seconds of claimFallback.

// throttled opens stores that share one dispatch and give waitCmd a policy.
func throttled(t *testing.T, shards int, policy queuetopic.Dispatch) (*ShardedTaskRepository, []*TaskRepository, *policyBook) {
	t.Helper()
	shared := NewInFlight(0)
	repos := make([]*TaskRepository, shards)
	dbs := make([]*DB, shards)
	for i := range repos {
		dbs[i] = openTestDB(t)
		dbs[i].ShareInFlight(shared)
		repos[i] = NewTaskRepository(dbs[i], time.UTC, "fixed", 1, 5)
	}
	book := withPolicy(string(waitCmd), queuetopic.Policy{Dispatch: policy}, dbs...)
	return mustShardedTasks(repos), repos, book
}

func enqueueMany(t *testing.T, repo repository.TaskRepository, n int) {
	t.Helper()
	for range n {
		waitEnqueue(t, repo, waitCmd, time.Time{})
	}
}

// deliveries runs workers that claim, waiting, until the time is over. It
// returns when each task was delivered, counted from now, and how often a worker
// looked for one.
func deliveries(t *testing.T, repo repository.TaskRepository, workers int, during time.Duration) (at []time.Duration, looks int) {
	t.Helper()
	start := time.Now()
	ctx, cancel := context.WithDeadline(t.Context(), start.Add(during))
	defer cancel()
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			w := repo.ClaimWaiter([]domain.Command{waitCmd}, waitTenant)
			defer func() { w.Close() }()
			for {
				task, ok, err := repo.Claim(ctx, waitWorker, []domain.Command{waitCmd}, 600, 50, 5, waitTenant)
				mu.Lock()
				looks++
				if ok {
					at = append(at, time.Since(start))
				}
				mu.Unlock()
				if err != nil && ctx.Err() == nil {
					t.Errorf("claim: %v", err)
					return
				}
				if ok {
					// The next claim is one of its own, as over HTTP.
					w.Close()
					w = repo.ClaimWaiter([]domain.Command{waitCmd}, waitTenant)
					if task.Command != waitCmd {
						t.Errorf("claimed a task of %s", task.Command)
					}
				} else if !w.Wait(ctx) {
					return
				}
			}
		})
	}
	wg.Wait()
	slices.Sort(at)
	return at, looks
}

// requirePace checks that no stretch of time holds more deliveries than the rate
// and the burst allow.
func requirePace(t *testing.T, at []time.Duration, rate, burst float64) {
	t.Helper()
	for i := range at {
		for j := i; j < len(at); j++ {
			allowed := burst + rate*(at[j]-at[i]).Seconds()
			if n := float64(j - i + 1); n > allowed+1e-6 {
				t.Fatalf("%v deliveries between %s and %s; %v tasks a second and a burst of %v allow %v", n, at[i], at[j], rate, burst, allowed)
			}
		}
	}
}

// Over a minute the deliveries stay at the rate plus the burst, and lose none
// of it: waiting claims are served at the very moment a token comes, and look
// for a task only then.
func TestThrottleKeepsThePaceForAMinute(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		shards  int
		workers int
		policy  queuetopic.Dispatch
		want    int
	}{
		{"ten a second", 1, 4, queuetopic.Dispatch{MaxDispatchPerSecond: 10}, 10 + 600},
		{"three shards", 3, 4, queuetopic.Dispatch{MaxDispatchPerSecond: 10}, 10 + 600},
		{"one worker", 1, 1, queuetopic.Dispatch{MaxDispatchPerSecond: 10, DispatchBurst: 1}, 1 + 600},
		{"one every four seconds", 2, 3, queuetopic.Dispatch{MaxDispatchPerSecond: 0.25}, 1 + 15},
		{"a large burst", 1, 2, queuetopic.Dispatch{MaxDispatchPerSecond: 2, DispatchBurst: 50}, 50 + 120},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				repo, shards, _ := throttled(t, tc.shards, tc.policy)
				enqueueMany(t, repo, tc.want+20)
				at, looks := deliveries(t, repo, tc.workers, time.Minute+time.Millisecond)
				if len(at) != tc.want {
					t.Fatalf("%d tasks delivered in a minute, want %d", len(at), tc.want)
				}
				requirePace(t, at, tc.policy.MaxDispatchPerSecond, tc.policy.Burst())
				// One look takes the token, and the one after it is turned away.
				// The fallback adds to that when tokens are rare.
				ticks := tc.workers * int(math.Ceil(float64(time.Minute)/float64(claimFallback)))
				if most := 2*len(at) + 2*tc.workers + ticks; looks > most {
					t.Fatalf("%d looks for %d tasks, want at most %d", looks, len(at), most)
				}
				requireNobodyWaits(t, shards...)
			})
		})
	}
}

// A claim that waits gets the next token at once, and a batch gets as many tasks
// as there are tokens.
func TestThrottledClaimIsServedAtTheNextToken(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		repo, _, _ := throttled(t, 2, queuetopic.Dispatch{MaxDispatchPerSecond: 4, DispatchBurst: 3})
		enqueueMany(t, repo, 10)
		take := func(want int, after time.Duration) {
			t.Helper()
			start := time.Now()
			got, err := batchWaiting(t.Context(), repo, 5, waitCmd)
			if err != nil || len(got) != want || time.Since(start) != after {
				t.Fatalf("%d tasks after %s (%v), want %d after %s", len(got), time.Since(start), err, want, after)
			}
		}
		take(3, 0)
		take(1, 250*time.Millisecond)
		time.Sleep(600 * time.Millisecond) // two tokens and 100 ms toward the third
		take(2, 0)
		take(1, 150*time.Millisecond)
	})
}

// A hint without a task costs no token: the claim goes on to the next one.
func TestStaleHintsCostNoToken(t *testing.T) {
	t.Parallel()
	for name, claim := range map[string]func(context.Context, *TaskRepository) (*domain.Task, error){
		"claim": func(ctx context.Context, repo *TaskRepository) (*domain.Task, error) {
			return claimWaiting(ctx, repo, waitCmd)
		},
		"batch claim": func(ctx context.Context, repo *TaskRepository) (*domain.Task, error) {
			tasks, err := batchWaiting(ctx, repo, 5, waitCmd)
			if len(tasks) == 0 {
				return nil, err
			}
			return tasks[0], err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				_, shards, _ := throttled(t, 1, queuetopic.Dispatch{MaxDispatchPerSecond: 0.1})
				repo := shards[0]
				for range 3 {
					gone := waitEnqueue(t, repo, waitCmd, time.Time{})
					if err := repo.db.Delete(KeyTask(gone.ID)); err != nil {
						t.Fatal(err)
					}
				}
				live := waitEnqueue(t, repo, waitCmd, time.Time{})
				start := time.Now()
				task, err := claim(t.Context(), repo)
				if err != nil || task == nil || task.ID != live.ID {
					t.Fatalf("claimed %+v (%v), want %s", task, err, live.ID)
				}
				if waited := time.Since(start); waited != 0 {
					t.Fatalf("the stale hints cost %s", waited)
				}
				if used := repo.leases.inFlight.usage(refOf(waitCmd, waitTenant)); used.places != 1 || !used.outOfTokens {
					t.Fatalf("one task was delivered: %+v", used)
				}
			})
		})
	}
}

// The token belongs to whoever comes: if the claim it woke goes away, the next
// one gets it, in whichever shard its task is.
func TestTokenIsPassedOnWhenItsClaimGoesAway(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		repo, shards, _ := throttled(t, 2, queuetopic.Dispatch{MaxDispatchPerSecond: 1})
		waitEnqueue(t, shards[0], waitCmd, time.Time{})
		if _, ok := waitClaim(t, repo, waitCmd); !ok {
			t.Fatal("setup: nothing to claim")
		}
		waitEnqueue(t, shards[0], waitCmd, time.Time{})
		gone, next := awake(t, repo, waitCmd), awake(t, repo, waitCmd)
		if task, ok := waitClaim(t, repo, waitCmd); ok {
			t.Fatalf("took %s without a token", task.ID)
		}
		if !gone.sleep() || !next.sleep() {
			t.Fatal("setup: a claim does not sleep")
		}
		time.Sleep(time.Second - time.Nanosecond)
		synctest.Wait()
		if gone.woken() || next.woken() {
			t.Fatal("a claim was woken before there was a token")
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if !gone.woken() || next.woken() {
			t.Fatalf("one token woke %v and %v, want only the first", gone.woken(), next.woken())
		}
		closeAll([]*claimWaiter{gone})
		if !next.woken() {
			t.Fatal("the token is there and the claim that is left sleeps")
		}
		closeAll([]*claimWaiter{next})
		requireNobodyWaits(t, shards...)
	})
}

// A policy applies to the next claim. A claim that waits already notices a
// higher rate when it looks again on its own, and a lower one takes nothing away
// that was delivered.
func TestThrottleFollowsThePolicy(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		repo, shards, book := throttled(t, 1, queuetopic.Dispatch{MaxDispatchPerSecond: 0.001})
		enqueueMany(t, repo, 40)
		if _, ok := waitClaim(t, repo, waitCmd); !ok {
			t.Fatal("setup: nothing to claim")
		}
		requireInFlight(t, repo, waitCmd, waitTenant, domain.DispatchStats{InFlight: 1, MaxDispatchPerSecond: 0.001, Throttled: true})
		start := time.Now()
		changed := time.AfterFunc(time.Second, func() {
			book.set(string(waitCmd), queuetopic.Policy{Dispatch: queuetopic.Dispatch{MaxDispatchPerSecond: 10, DispatchBurst: 2}})
		})
		defer changed.Stop()
		if _, err := claimWaiting(t.Context(), repo, waitCmd); err != nil {
			t.Fatal(err)
		}
		// It looks again after the fallback, and the token comes at the new rate.
		if waited := time.Since(start); waited < claimFallback || waited > claimFallback+100*time.Millisecond {
			t.Fatalf("the claim was served at the new rate after %s, want about %s", waited, claimFallback)
		}
		at, _ := deliveries(t, repo, 2, time.Second)
		requirePace(t, at, 10, 2)
		if len(at) < 9 {
			t.Fatalf("%d deliveries in a second at the new rate", len(at))
		}

		book.set(string(waitCmd), queuetopic.Policy{}) // no rate at all
		if at, _ = deliveries(t, repo, 1, time.Second); len(at) < 20 || at[len(at)-1] != 0 {
			t.Fatalf("without a rate %d tasks came until %s", len(at), at[len(at)-1])
		}
		requireInFlight(t, repo, waitCmd, waitTenant, domain.DispatchStats{InFlight: 40})
		if used := shards[0].leases.inFlight.usage(refOf(waitCmd, waitTenant)); used.outOfTokens {
			t.Fatal("a queue without a rate is out of tokens")
		}
	})
}

// The caps come first: a claim that finds no room keeps no token from the claim
// that will.
func TestCapComesBeforeTheToken(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		repo, _, book := throttled(t, 1, queuetopic.Dispatch{MaxDispatchPerSecond: 0.1, DispatchBurst: 2})
		book.set(string(waitCmd), queuetopic.Policy{MaxConsumers: 1, Dispatch: queuetopic.Dispatch{MaxDispatchPerSecond: 0.1, DispatchBurst: 2}})
		enqueueMany(t, repo, 3)
		held, _ := waitClaim(t, repo, waitCmd)
		for range 5 {
			if _, ok := waitClaim(t, repo, waitCmd); ok {
				t.Fatal("took a task over the cap")
			}
		}
		if err := tryNack(repo, held.ID, 3600); err != nil {
			t.Fatal(err)
		}
		if _, ok := waitClaim(t, repo, waitCmd); !ok {
			t.Fatal("the claims that the cap turned away used up the tokens")
		}
	})
}

// A pause comes before both limits: the claims of a paused queue take no place
// and no token and are not counted as throttled, and the ones that wait get their
// tasks at the resume, as many as the limits allow.
func TestPauseComesBeforeTheLimits(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const cmd = domain.Command("paused-and-limited") // the metric is of the whole process
		repo, shards, book := throttled(t, 2, queuetopic.Dispatch{})
		book.set(string(cmd), queuetopic.Policy{MaxConsumers: 2, Dispatch: queuetopic.Dispatch{MaxDispatchPerSecond: 0.001, DispatchBurst: 2}})
		states := openStates(t, shards[0].db, shards[1].db)
		for range 4 {
			waitEnqueue(t, repo, cmd, time.Time{})
		}
		mustPause(t, states, cmd, waitTenant)

		type served struct {
			after time.Duration
			err   error
		}
		start, got := time.Now(), make(chan served, 2)
		for range cap(got) {
			go func() {
				_, err := claimWaiting(t.Context(), repo, cmd)
				got <- served{time.Since(start), err}
			}()
		}
		time.Sleep(3 * claimFallback) // each of them looks again and again
		if tasks, err := repo.ClaimMany(t.Context(), waitWorker, []domain.Command{cmd}, 60, 5, 50, 5, waitTenant); err != nil || len(tasks) != 0 {
			t.Fatalf("a paused queue delivered %d tasks (%v)", len(tasks), err)
		}
		if used := shards[0].leases.inFlight.usage(refOf(cmd, waitTenant)); used != (queueUsage{}) {
			t.Fatalf("the claims of a paused queue used up its limits: %+v", used)
		}
		if n := metricOf(t, "codeq_dispatch_throttled_total", cmd); n != 0 {
			t.Fatalf("%v claims of a paused queue count as throttled", n)
		}

		resumed := time.Since(start)
		mustResume(t, states, cmd, waitTenant)
		for range cap(got) {
			if s := <-got; s.err != nil || s.after != resumed {
				t.Fatalf("a claim was served after %s (%v), and the queue was resumed after %s", s.after, s.err, resumed)
			}
		}
		if _, ok := waitClaim(t, repo, cmd); ok {
			t.Fatal("the limits do not apply after the resume")
		}
		requireInFlight(t, repo, cmd, waitTenant, domain.DispatchStats{InFlight: 2, MaxInFlight: 2, MaxDispatchPerSecond: 0.001, Throttled: true})
		requireNobodyWaits(t, shards...)
	})
}

// The metric counts the claims that found tasks and no token. Claims on an
// empty queue, and the looks that wake others, are none.
func TestThrottledClaimsAreCounted(t *testing.T) {
	t.Parallel()
	const cmd, name = domain.Command("throttle-counted"), "codeq_dispatch_throttled_total"
	db := openTestDB(t)
	withPolicy(string(cmd), queuetopic.Policy{Dispatch: queuetopic.Dispatch{MaxDispatchPerSecond: 0.001}}, db)
	repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	look := func(want float64, claim func() int) {
		t.Helper()
		before := metricOf(t, name, cmd)
		claim()
		if got := metricOf(t, name, cmd) - before; got != want {
			t.Fatalf("counted %v throttled claims, want %v", got, want)
		}
	}
	single := func() int { _, _ = waitClaim(t, repo, cmd); return 0 }
	batch := func() int {
		tasks, err := repo.ClaimMany(context.Background(), waitWorker, []domain.Command{cmd}, 60, 5, 50, 5, waitTenant)
		if err != nil {
			t.Fatal(err)
		}
		return len(tasks)
	}
	look(0, single) // nothing to claim
	for _, prio := range []int{0, 3, 3, 9} {
		if _, err := repo.Enqueue(context.Background(), cmd, `{}`, prio, "", 5, "", "", "", time.Time{}, waitTenant); err != nil {
			t.Fatal(err)
		}
	}
	look(1, batch) // got one of the four tasks, and was cut short
	look(1, single)
	look(1, batch)
	look(0, func() int {
		repo.passOn(cmd, waitTenant)
		repo.signalUnseen([]domain.Command{cmd}, waitTenant)
		return 0
	})
}

// The bucket of a queue whose tasks are done stays until it is full again.
// Otherwise a queue could come back with a new burst.
func TestThrottleSurvivesTidying(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := NewInFlight(3)
		slow := dispatchLimits{queue: refOf("slow", "t"), rate: 0.01, burst: 1, tenantMaxInFlight: 3}
		place, _ := f.take("slow", slow)
		f.giveUp(place)
		f.dropIdleLocked()
		if _, refused := f.take("slow", slow); refused != outOfTokens {
			t.Fatalf("a queue got a new burst: %v", refused)
		}
		if f.tenants["t"] == nil || f.tenants["t"] != place.tenant {
			t.Fatal("the queue counts for a tenant that is gone")
		}
		time.Sleep(100 * time.Second)
		f.dropIdleLocked()
		if len(f.queues) != 0 || len(f.tenants) != 0 {
			t.Fatalf("%d queues and %d tenants are kept with a full bucket and no task", len(f.queues), len(f.tenants))
		}
	})
}
