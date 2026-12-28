package pebble

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func openStates(t *testing.T, catalog *DB, others ...*DB) *QueueStateStore {
	t.Helper()
	states, err := OpenQueueStateStore(catalog, others...)
	if err != nil {
		t.Fatalf("open the queue states: %v", err)
	}
	return states
}

// pauseBy is a pause by somebody at testNow.
func pauseBy(who string) domain.QueuePause {
	at := testNow
	return domain.QueuePause{PausedAt: &at, PausedBy: who, PauseReason: "bad deploy"}
}

func mustPause(t *testing.T, states *QueueStateStore, cmd domain.Command, tenant string) {
	t.Helper()
	if _, changed, err := states.Pause(context.Background(), cmd, tenant, pauseBy("ops")); err != nil || !changed {
		t.Fatalf("pause %s of %q: changed=%v err=%v", cmd, tenant, changed, err)
	}
}

func mustResume(t *testing.T, states *QueueStateStore, cmd domain.Command, tenant string) {
	t.Helper()
	if ended, err := states.Resume(context.Background(), cmd, tenant); err != nil || !ended.Paused {
		t.Fatalf("resume %s of %q: ended %+v err=%v", cmd, tenant, ended, err)
	}
}

// samePause compares two pauses by what they say.
func samePause(a, b domain.QueuePause) bool {
	if (a.PausedAt == nil) != (b.PausedAt == nil) || a.PausedAt != nil && !a.PausedAt.Equal(*b.PausedAt) {
		return false
	}
	a.PausedAt, b.PausedAt = nil, nil
	return a == b
}

func TestPauseOutlivesARestartAndIsOfOneQueue(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db := openScheduleDB(t, dir)
	states := openStates(t, db)
	first := pauseBy("alice")
	first.Paused = true

	stored, changed, err := states.Pause(ctx, "Render", "acme", pauseBy("alice"))
	if err != nil || !changed || !samePause(stored, first) {
		t.Fatalf("pause: %+v changed=%v err=%v", stored, changed, err)
	}
	// The one who comes second learns who was first.
	if stored, changed, err = states.Pause(ctx, "render", "acme", pauseBy("bob")); err != nil || changed || !samePause(stored, first) {
		t.Fatalf("pause of a paused queue: %+v changed=%v err=%v", stored, changed, err)
	}
	mustPause(t, states, "acme.render", "acme")
	mustPause(t, states, "old/name of a queue", "acme")
	mustPause(t, states, "render", "")

	check := func(when string) {
		t.Helper()
		for _, q := range []struct {
			cmd    domain.Command
			tenant string
			paused bool
		}{
			// A command names the same queue in any case, as in its keys.
			{"render", "acme", true},
			{"RENDER", "acme", true},
			{"acme.render", "acme", true},
			{"old/name of a queue", "acme", true},
			{"render", "", true},
			{"render", "other", false},
			{"renderer", "acme", false},
			{"old", "acme", false},
			{"acme.render", "", false},
		} {
			if got := db.queuePause(q.cmd, q.tenant); got.Paused != q.paused {
				t.Errorf("%s: %q of %q: %+v, want paused=%v", when, q.cmd, q.tenant, got, q.paused)
			}
		}
		if got := db.queuePause("render", "acme"); !samePause(got, first) {
			t.Errorf("%s: %+v, want %+v", when, got, first)
		}
	}
	check("after the pauses")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openScheduleDB(t, dir)
	defer db.Close()
	states = openStates(t, db)
	check("after a restart")

	if ended, err := states.Resume(ctx, "RENDER", "acme"); err != nil || !samePause(ended, first) {
		t.Fatalf("resume ended %+v err=%v, want %+v", ended, err, first)
	}
	if ended, err := states.Resume(ctx, "render", "acme"); err != nil || ended.Paused {
		t.Fatalf("resume of a queue that is not paused ended %+v err=%v", ended, err)
	}
	if has(t, db, refOf("render", "acme").stateKey()) || db.queuePause("render", "acme").Paused {
		t.Fatal("the resumed queue is still paused")
	}
	if !db.queuePause("render", "").Paused || !db.queuePause("acme.render", "acme").Paused {
		t.Fatal("the resume ended the pause of another queue")
	}
}

// Nothing that a claim does hands out a task of a paused queue, and everything
// else works as before.
func TestPausedQueueHandsOutNothing(t *testing.T) {
	ctx := context.Background()
	claims := map[string]func(*TaskRepository, ...domain.Command) ([]*domain.Task, error){
		"claim": func(r *TaskRepository, commands ...domain.Command) ([]*domain.Task, error) {
			task, ok, err := r.Claim(ctx, countWorker, commands, 60, 50, 3, countTenant)
			if !ok {
				return nil, err
			}
			return []*domain.Task{task}, err
		},
		"batch claim": func(r *TaskRepository, commands ...domain.Command) ([]*domain.Task, error) {
			return r.ClaimMany(ctx, countWorker, commands, 60, 10, 50, 3, countTenant)
		},
	}
	for name, claim := range claims {
		t.Run(name, func(t *testing.T) {
			const held, open = domain.Command("held"), domain.Command("open")
			f := newCountFixture(t)
			results := NewResultRepository(f.db, time.UTC)
			states := openStates(t, f.db)
			take := func(commands ...domain.Command) []*domain.Task {
				t.Helper()
				tasks, err := claim(f.repo, commands...)
				if err != nil {
					t.Fatal(err)
				}
				return tasks
			}
			// Four tasks are in progress when the queue is paused.
			inHand := make([]*domain.Task, 4)
			for i := range inHand {
				inHand[i] = f.claimNew(t, held)
			}
			mustPause(t, states, held, countTenant)

			ready := f.enqueue(t, held, 5)
			if _, err := f.repo.Enqueue(ctx, held, `{}`, 9, "", 5, "", "", "", f.repo.now().Add(time.Hour), countTenant); err != nil {
				t.Fatalf("a delayed create: %v", err)
			}
			finishAs(t, results, countWorker, countTenant, inHand[0].ID, domain.StatusCompleted)
			if _, err := f.repo.Heartbeat(ctx, inHand[1].ID, countWorker, countTenant, 60); err != nil {
				t.Fatalf("heartbeat: %v", err)
			}
			if _, err := f.repo.Nack(ctx, inHand[1].ID, countWorker, countTenant, coretask.Nack{}, coretask.Limits{}); err != nil {
				t.Fatalf("nack: %v", err)
			}
			if _, err := f.repo.Defer(ctx, inHand[2].ID, countWorker, countTenant, coretask.Deferral{}, coretask.Limits{}); err != nil {
				t.Fatalf("defer: %v", err)
			}
			if got := take(held); len(got) != 0 {
				t.Fatalf("claimed %+v from a paused queue", got)
			}

			// The delay ends and a lease runs out. Claims still see to both.
			f.expireLease(t, inHand[3])
			f.skew += 2 * time.Hour
			if got := take(held); len(got) != 0 {
				t.Fatalf("claimed %+v from a paused queue", got)
			}
			f.skew += time.Hour
			if got := take(held); len(got) != 0 {
				t.Fatalf("claimed %+v from a paused queue", got)
			}
			stats, err := f.repo.QueueStats(ctx, held, countTenant)
			if err != nil || stats.Ready != 5 || stats.Delayed != 0 || stats.InProgress != 0 || !stats.Paused || stats.PausedBy != "ops" {
				t.Fatalf("counters of the paused queue %+v err=%v, want 5 ready tasks", stats, err)
			}

			// It does not stand in the way of the other queues of a claim.
			other := f.enqueue(t, open, 5)
			if got := take(held, open); len(got) != 1 || got[0].ID != other.ID {
				t.Fatalf("claimed %+v, want %s of the queue that is not paused", got, other.ID)
			}

			mustResume(t, states, held, countTenant)
			delivered := map[string]bool{}
			for range 5 {
				for _, task := range take(held) {
					delivered[task.ID] = true
				}
			}
			if len(delivered) != 5 || !delivered[ready.ID] {
				t.Fatalf("the resumed queue delivered %v, want its five tasks", delivered)
			}
		})
	}
}

func TestPauseIsOfOneTenant(t *testing.T) {
	repo, db := newDLQRepo(t)
	states := openStates(t, db)
	mustPause(t, states, dlqCmd, dlqOtherTenant)
	task := enqueueTask(t, repo, 0, time.Time{}, dlqTenant)
	if got, ok := claimOne(t, repo); !ok || got.ID != task.ID {
		t.Fatalf("claim %+v ok=%v: held back by the pause of another tenant", got, ok)
	}
}

// storeWithPauses returns a store of so many shards that keeps the finished index, and
// the paused queues in it.
func storeWithPauses(t *testing.T, shards int) (repository.TaskRepository, *QueueStateStore) {
	t.Helper()
	dbs, repos := make([]*DB, shards), make([]*TaskRepository, shards)
	for i := range dbs {
		dbs[i] = openTestDB(t)
		keepFinished(dbs[i])
		repos[i] = NewTaskRepository(dbs[i], time.UTC, "fixed", 1, 5)
	}
	states := openStates(t, dbs[0], dbs[1:]...)
	if shards == 1 {
		return repos[0], states
	}
	return mustShardedTasks(repos), states
}

// The list of the queues has a paused one once, whether it has tasks or not and
// however many shards there are, for the tenant it belongs to and for the operator.
func TestTheListOfTheQueuesNamesThePausedOnes(t *testing.T) {
	for _, shards := range []int{1, 3} {
		t.Run(fmt.Sprintf("%d shards", shards), func(t *testing.T) {
			repo, states := storeWithPauses(t, shards)
			if _, err := repo.Enqueue(t.Context(), "Render", `{}`, 0, "", 3, "", "", "", time.Time{}, scopeTenantA); err != nil {
				t.Fatal(err)
			}
			mustPause(t, states, "Render", scopeTenantA)
			mustPause(t, states, "old/name", scopeTenantB)
			mustPause(t, states, "mail", "")

			const task, paused = "codeq:q:render:tenant-a:pending:0", "codeq:q:render:tenant-a:paused"
			for tenant, want := range map[string]map[string]int64{
				scopeTenantA: {task: 1, paused: 1},
				scopeTenantB: {"codeq:q:old/name:tenant-b:paused": 1},
				"":           {"codeq:q:mail:paused": 1},
				"tenant-c":   {},
			} {
				if got := queueCounts(t, repo, tenant); !maps.Equal(got, want) {
					t.Errorf("%q has the queues %v, want %v", tenant, got, want)
				}
			}
			mustResume(t, states, "Render", scopeTenantA)
			want := map[string]int64{task: 1, "codeq:q:old/name:tenant-b:paused": 1, "codeq:q:mail:paused": 1}
			if all := allQueueCounts(t, repo); !maps.Equal(all, want) {
				t.Errorf("the operator sees %v, want %v", all, want)
			}
		})
	}
}

// ---------------- claims that wait ----------------

// A claim that waits for a paused queue goes on waiting, whatever arrives there,
// and the resume wakes it. One task per shard has nobody on the way to it but the
// claim the resume wakes there.
func TestResumeWakesTheClaimsThatWait(t *testing.T) {
	t.Parallel()
	for _, shardCount := range []int{1, 3} {
		t.Run(fmt.Sprintf("%d shards", shardCount), func(t *testing.T) {
			t.Parallel()
			repo, shards := newShardedDLQRepo(t, shardCount)
			dbs := make([]*DB, len(shards))
			for i, shard := range shards {
				shard.claimFallback = time.Hour
				dbs[i] = shard.db
			}
			states := openStates(t, dbs[0], dbs[1:]...)
			mustPause(t, states, waitCmd, waitTenant)

			const tasks = 12
			want, queued := map[string]bool{}, 0
			for i := 0; i < tasks || queued < shardCount; i++ {
				task := waitEnqueue(t, repo, waitCmd, time.Time{})
				want[task.ID] = true
				queued = 0
				for _, shard := range shards {
					if stats, err := shard.QueueStats(context.Background(), waitCmd, waitTenant); err == nil && stats.Ready > 0 {
						queued++
					}
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), wait.DefaultTimeout)
			defer cancel()
			var looks atomic.Int64
			got := make(chan *domain.Task, len(want))
			var claims sync.WaitGroup
			for range want {
				claims.Go(func() {
					w := repo.ClaimWaiter([]domain.Command{waitCmd}, waitTenant)
					defer w.Close()
					for {
						task, ok, err := repo.Claim(ctx, waitWorker, []domain.Command{waitCmd}, 60, 50, 5, waitTenant)
						if err != nil {
							t.Errorf("claim: %v", err)
						}
						looks.Add(1)
						if ok || err != nil || !w.Wait(ctx) {
							got <- task
							return
						}
					}
				})
			}
			wait.Until(t, wait.DefaultTimeout, "every claim to look at the queue", func() bool { return looks.Load() >= int64(len(want)) })
			extra := waitEnqueue(t, repo, waitCmd, time.Time{})
			want[extra.ID] = true
			select {
			case task := <-got:
				t.Fatalf("a claim got %+v from a paused queue", task)
			default:
			}

			mustResume(t, states, waitCmd, waitTenant)
			for range len(want) - 1 {
				task := <-got
				if task == nil {
					t.Fatal("a claim still slept after the resume")
				}
				if !want[task.ID] {
					t.Fatalf("%s was delivered twice", task.ID)
				}
				delete(want, task.ID)
			}
			claims.Wait() // a claim hands its task over before it leaves its place
			requireNobodyWaits(t, shards...)
		})
	}
}

// A claim that leaves tasks behind wakes the next one for them. For a paused
// queue that would go round in circles.
func TestNobodyIsWokenForAPausedQueue(t *testing.T) {
	t.Parallel()
	repo := newWaitRepo(t)
	states := openStates(t, repo.db)
	waitEnqueue(t, repo, waitCmd, time.Time{})
	mustPause(t, states, waitCmd, waitTenant)
	waiters := manyAsleep(t, repo, 3)
	repo.db.NoteQueueActivity(waitCmd, waitTenant)
	requireWoken(t, "activity", waiters, 0)
	waiters[0].rise()
	waiters[0].Close() // the wake-up was not used
	requireWoken(t, "a claim passed its wake-up on", waiters[1:])
	repo.signalUnseen([]domain.Command{waitCmd}, waitTenant)
	requireWoken(t, "a claim stopped early", waiters[1:])
	mustResume(t, states, waitCmd, waitTenant)
	requireWoken(t, "the resume", waiters[1:], 0)
	closeAll(waiters[1:])
	requireNobodyWaits(t, repo)
}

// ---------------- claims that are under way ----------------

// A claim that has a task in hand when the queue is paused may still commit.
// AwaitClaims returns after it, and after no other: an administrator that holds
// a task claims nothing.
func TestAwaitClaimsWaitsForTheClaimsUnderWay(t *testing.T) {
	ctx := context.Background()
	for name, claim := range map[string]func(*TaskRepository) (int, error){
		"claim": func(r *TaskRepository) (int, error) {
			_, ok, err := r.Claim(ctx, dlqWorker, []domain.Command{dlqCmd}, 60, 50, 3, dlqTenant)
			if ok {
				return 1, err
			}
			return 0, err
		},
		"batch claim": func(r *TaskRepository) (int, error) {
			tasks, err := r.ClaimMany(ctx, dlqWorker, []domain.Command{dlqCmd}, 60, 10, 50, 3, dlqTenant)
			return len(tasks), err
		},
	} {
		t.Run(name, func(t *testing.T) {
			repo, db := newDLQRepo(t)
			states := openStates(t, db)
			enqueueTask(t, repo, 0, time.Time{}, dlqTenant)
			byAdmin := enqueueTask(t, repo, 0, time.Now().Add(time.Hour), dlqTenant)
			if !repo.tryReserve(byAdmin.ID) {
				t.Fatal("reserve")
			}
			defer repo.release(byAdmin.ID)

			inCommit, goOn := make(chan struct{}), make(chan struct{})
			var stopped atomic.Bool
			db.onWrite = func() {
				if stopped.CompareAndSwap(false, true) { // the claim, and not the pause
					close(inCommit)
					<-goOn
				}
			}
			type outcome struct {
				tasks int
				err   error
			}
			claimed := make(chan outcome, 1)
			go func() { n, err := claim(repo); claimed <- outcome{n, err} }()
			<-inCommit

			mustPause(t, states, dlqCmd, dlqTenant)
			short, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
			defer cancel()
			if err := repo.AwaitClaims(short); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("AwaitClaims = %v while a claim commits a task of the paused queue", err)
			}
			settled := make(chan error, 1)
			go func() { settled <- repo.AwaitClaims(ctx) }()
			close(goOn)
			if err := <-settled; err != nil {
				t.Fatal(err)
			}
			if st := mustStats(t, repo); st.InProgress != 1 || st.Ready != 0 {
				t.Fatalf("AwaitClaims returned before the claim was committed: %+v", st)
			}
			if got := <-claimed; got.err != nil || got.tasks != 1 {
				t.Fatalf("the claim that came first: %+v", got)
			}
		})
	}
}

// A claim asks whether the queue is paused before it looks for a task. When the
// pause comes in between, it takes none.
func TestPauseBetweenTheLookAndTheTask(t *testing.T) {
	repo, db := newDLQRepo(t)
	states := openStates(t, db)
	enqueueTask(t, repo, 0, time.Time{}, dlqTenant)
	if repo.readyPriorities(dlqCmd, dlqTenant) == 0 {
		t.Fatal("setup: no ready task")
	}
	mustPause(t, states, dlqCmd, dlqTenant)
	if err := repo.AwaitClaims(context.Background()); err != nil {
		t.Fatal(err)
	}
	if h, ok := repo.popHint(context.Background(), dlqCmd, dlqTenant, 0); ok {
		t.Fatalf("a claim took %+v of a paused queue", h)
	}
	mustResume(t, states, dlqCmd, dlqTenant)
	if _, ok := claimOne(t, repo); !ok {
		t.Fatal("the task is not claimable after the resume")
	}
}

// Claims of every kind run while a queue is paused and resumed over and over.
// From the moment a pause is complete until the resume, no lease begins.
func TestNoLeaseBeginsWhileAQueueIsPaused(t *testing.T) {
	t.Parallel()
	const rounds = 25
	for _, shardCount := range []int{1, 3} {
		t.Run(fmt.Sprintf("%d shards", shardCount), func(t *testing.T) {
			t.Parallel()
			repo, shards := newShardedDLQRepo(t, shardCount)
			dbs := make([]*DB, len(shards))
			for i, shard := range shards {
				shard.claimFallback = time.Hour
				dbs[i] = shard.db
			}
			states := openStates(t, dbs[0], dbs[1:]...)
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			var looks, taken atomic.Int64
			var work sync.WaitGroup
			work.Go(func() {
				for created := int64(0); ctx.Err() == nil; {
					if created > taken.Load()+100 { // enough to choose from
						time.Sleep(100 * time.Microsecond)
						continue
					}
					if _, err := tryEnqueue(repo, waitCmd, time.Time{}); err != nil {
						t.Errorf("enqueue: %v", err)
						return
					}
					created++
				}
			})
			for i := range 6 {
				work.Go(func() {
					for ctx.Err() == nil {
						n, err := claimInSomeWay(ctx, repo, i)
						if err != nil && ctx.Err() == nil {
							t.Errorf("claim: %v", err)
							return
						}
						taken.Add(int64(n))
						looks.Add(1)
					}
				})
			}
			// Nobody finishes a task, so the leases that began are the ones there are.
			leases := func() (total int64) {
				for _, shard := range shards {
					n, err := shard.db.entriesOf(waitCmd, waitTenant, domain.QueueStateInProgress).count()
					if err != nil {
						t.Fatal(err)
					}
					total += n
				}
				return total
			}
			moreLooks := func(n int64) {
				t.Helper()
				from := looks.Load()
				wait.Until(t, wait.DefaultTimeout, "claims to look at the queue", func() bool { return looks.Load() >= from+n })
			}
			for round := range rounds {
				mustPause(t, states, waitCmd, waitTenant)
				if err := repo.AwaitClaims(ctx); err != nil {
					t.Fatal(err)
				}
				before := leases()
				moreLooks(20)
				if after := leases(); after != before {
					t.Fatalf("round %d: %d leases began while the queue was paused", round, after-before)
				}
				mustResume(t, states, waitCmd, waitTenant)
				wait.Until(t, wait.DefaultTimeout, "leases to begin after the resume", func() bool { return leases() > before })
			}
			cancel()
			work.Wait()
		})
	}
}

// claimInSomeWay claims alone, in a batch or as a claim that waits a moment, by
// the number of the worker, and returns how many tasks it got.
func claimInSomeWay(ctx context.Context, repo *ShardedTaskRepository, worker int) (int, error) {
	commands := []domain.Command{waitCmd}
	one := func() (int, error) {
		_, ok, err := repo.Claim(ctx, waitWorker, commands, 600, 50, 5, waitTenant)
		if !ok {
			return 0, err
		}
		return 1, err
	}
	switch worker % 3 {
	case 0:
		return one()
	case 1:
		tasks, err := repo.ClaimMany(ctx, waitWorker, commands, 600, 4, 50, 5, waitTenant)
		return len(tasks), err
	}
	short, cancel := context.WithTimeout(ctx, 2*time.Millisecond)
	defer cancel()
	w := repo.ClaimWaiter(commands, waitTenant)
	defer w.Close()
	for {
		if n, err := one(); n > 0 || err != nil || !w.Wait(short) {
			return n, err
		}
	}
}

// ---------------- the set and the store ----------------

// The set follows every way a record can change without the store being asked.
func TestAppliedWritesPauseAndResumeQueues(t *testing.T) {
	db, other := openTestDB(t), openTestDB(t)
	repo := NewTaskRepository(other, time.UTC, "fixed", 1, 5) // the claims of another shard
	openStates(t, db, other)
	key, second := refOf("render", "acme").stateKey(), refOf("export", "acme").stateKey()
	pause := []byte(`{"paused":true,"pausedBy":"ops"}`)
	for _, tc := range []struct {
		name string
		fill func(b *pebbledb.Batch) error
		// render and export say whether the queues are paused afterwards. Both
		// are before.
		render, export bool
	}{
		{"a pause among other writes", func(b *pebbledb.Batch) error {
			return errors.Join(b.Set(KeyTask("t1"), []byte(`{}`), nil), b.Set(key, pause, nil), b.Delete(KeyTask("t1"), nil))
		}, true, true},
		{"the end of a pause", func(b *pebbledb.Batch) error { return b.Delete(key, nil) }, false, true},
		{"a pause and its end", func(b *pebbledb.Batch) error { return errors.Join(b.Set(key, pause, nil), b.Delete(key, nil)) }, false, true},
		{"an end and a new pause", func(b *pebbledb.Batch) error { return errors.Join(b.Delete(key, nil), b.Set(key, pause, nil)) }, true, true},
		{"a record of a queue that is not paused", func(b *pebbledb.Batch) error { return b.Set(key, []byte(`{"paused":false}`), nil) }, false, true},
		{"a record that does not decode", func(b *pebbledb.Batch) error { return b.Set(key, []byte(`{"paused":`), nil) }, true, true},
		{"the end of the pauses of a tenant", func(b *pebbledb.Batch) error {
			return b.DeleteRange([]byte(queueStateKeyPrefix+"acme/"), []byte(queueStateKeyPrefix+"acme0"), nil)
		}, false, false},
		{"the deletion of the whole state", func(b *pebbledb.Batch) error { return b.DeleteRange([]byte("codeq/"), []byte("codeq0"), nil) }, false, false},
		{"the deletion of a range before", func(b *pebbledb.Batch) error {
			return b.DeleteRange([]byte("codeq/a"), queueStateKeysStart, nil)
		}, true, true},
		{"the deletion of a range after", func(b *pebbledb.Batch) error { return b.DeleteRange(queueStateKeysEnd, []byte("codeq/b"), nil) }, true, true},
		{"a task that mentions the key", func(b *pebbledb.Batch) error { return b.Set(KeyTask("t1"), key, nil) }, true, true},
	} {
		raftWrite(t, db, func(b *pebbledb.Batch) error { return errors.Join(b.Set(key, pause, nil), b.Set(second, pause, nil)) })
		w, isWoken := repo.ClaimWaiter([]domain.Command{"render"}, "acme").(*claimWaiter)
		if !isWoken || !w.sleep() {
			t.Fatal("setup: the claim cannot sleep")
		}
		raftWrite(t, db, tc.fill)
		for _, shard := range []*DB{db, other} {
			if render, export := shard.queuePause("render", "acme").Paused, shard.queuePause("EXPORT", "acme").Paused; render != tc.render || export != tc.export {
				t.Errorf("%s: paused render=%v export=%v, want %v and %v", tc.name, render, export, tc.render, tc.export)
			}
		}
		if w.woken() == tc.render {
			t.Errorf("%s: the claim that waits for the queue was woken: %v", tc.name, w.woken())
		}
		closeAll([]*claimWaiter{w})
	}

	// Without a list of the writes, any record may have changed.
	for name, repr := range map[string][]byte{"a replaced state": nil, "writes that cannot be read": append(make([]byte, 12), 0xff, 0xff)} {
		if err := db.Raw().Set(key, pause, pebbledb.NoSync); err != nil {
			t.Fatal(err)
		}
		db.NoteApplied(repr)
		if !db.queuePause("render", "acme").Paused {
			t.Errorf("%s: a new pause was missed", name)
		}
		if err := db.Raw().Delete(key, pebbledb.NoSync); err != nil {
			t.Fatal(err)
		}
		db.NoteApplied(repr)
		if db.queuePause("render", "acme").Paused {
			t.Errorf("%s: the end of a pause was missed", name)
		}
	}
}

// The records are in one shard. The writes of the others are none of its
// business, and are not looked at.
func TestOnlyTheShardWithTheRecordsLooksAtAppliedWrites(t *testing.T) {
	catalog, other := openTestDB(t), openTestDB(t)
	openStates(t, catalog, other)
	key := refOf("render", "acme").stateKey()
	raftWrite(t, other, func(b *pebbledb.Batch) error { return b.Set(key, []byte(`{"paused":true}`), nil) })
	if catalog.queuePause("render", "acme").Paused || other.queuePause("render", "acme").Paused {
		t.Fatal("a record in another shard paused the queue")
	}
	if other.pausedHere() != nil || catalog.pausedHere() == nil {
		t.Fatal("the wrong shard keeps the set right")
	}
}

// A pause whose details cannot be read still holds, and a resume ends it.
func TestAPauseThatDoesNotDecodeHolds(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	if err := db.Set(refOf("render", "acme").stateKey(), []byte("not JSON")); err != nil {
		t.Fatal(err)
	}
	states := openStates(t, db)
	want := domain.QueuePause{Paused: true}
	if got := db.queuePause("render", "acme"); got != want {
		t.Fatalf("after the start: %+v", got)
	}
	if got, changed, err := states.Pause(ctx, "render", "acme", pauseBy("ops")); err != nil || changed || got != want {
		t.Fatalf("pause: %+v changed=%v err=%v", got, changed, err)
	}
	if ended, err := states.Resume(ctx, "render", "acme"); err != nil || ended != want {
		t.Fatalf("resume: %+v err=%v", ended, err)
	}
	if db.queuePause("render", "acme").Paused {
		t.Fatal("still paused")
	}
}

// A write that fails may have reached the store all the same: the claims go by
// what is there.
func TestFailedPauseLeavesTheClaimsWithWhatIsStored(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	arrives := &ambiguousAbsoluteReplicator{db: db.Raw()}
	arrives.fail.Store(true)
	db.AttachReplicator(arrives)
	states := openStates(t, db)

	if _, _, err := states.Pause(ctx, "render", "acme", pauseBy("ops")); err == nil {
		t.Fatal("the failed write was not reported")
	}
	if !db.queuePause("render", "acme").Paused {
		t.Fatal("the pause is stored and the claims go on")
	}
	if _, err := states.Resume(ctx, "render", "acme"); err == nil {
		t.Fatal("the failed write was not reported")
	}
	if db.queuePause("render", "acme").Paused {
		t.Fatal("the pause is gone and the claims are held back")
	}

	lost := &switchReplicator{db: db.Raw()}
	lost.fail.Store(true)
	db.AttachReplicator(lost)
	if _, _, err := states.Pause(ctx, "render", "acme", pauseBy("ops")); err == nil || db.queuePause("render", "acme").Paused {
		t.Fatalf("a pause that was never stored: err=%v, paused=%v", err, db.queuePause("render", "acme").Paused)
	}
}

func TestOneOfManyPausesIsStored(t *testing.T) {
	db := openTestDB(t)
	states := openStates(t, db)
	const callers = 32
	var first atomic.Pointer[domain.QueuePause]
	got := make([]domain.QueuePause, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Go(func() {
			stored, changed, err := states.Pause(context.Background(), "render", "acme", pauseBy(fmt.Sprintf("caller-%d", i)))
			if err != nil {
				t.Errorf("pause: %v", err)
			}
			if changed && !first.CompareAndSwap(nil, &stored) {
				t.Error("two callers paused the queue")
			}
			got[i] = stored
		})
	}
	wg.Wait()
	for i := range got {
		if !samePause(got[i], *first.Load()) {
			t.Fatalf("caller %d was told %+v, want %+v", i, got[i], *first.Load())
		}
	}
}

func TestFollowerChangesNoQueueState(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	states := openStates(t, db)
	mustPause(t, states, "render", "acme")
	db.AttachReplicator(followerReplicator{})
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	for name, act := range map[string]func(context.Context) error{
		"pause": func(ctx context.Context) error {
			_, _, err := states.Pause(ctx, "new", "acme", pauseBy("ops"))
			return err
		},
		"pause of a paused queue": func(ctx context.Context) error {
			_, _, err := states.Pause(ctx, "render", "acme", pauseBy("ops"))
			return err
		},
		"resume":                          func(ctx context.Context) error { _, err := states.Resume(ctx, "render", "acme"); return err },
		"resume of a queue nobody paused": func(ctx context.Context) error { _, err := states.Resume(ctx, "new", "acme"); return err },
	} {
		if err := act(ctx); !errors.Is(err, ErrNotLeader) {
			t.Errorf("%s on a follower: %v", name, err)
		}
		if err := act(canceled); !errors.Is(err, context.Canceled) {
			t.Errorf("%s after the caller left: %v", name, err)
		}
	}
	if !db.queuePause("render", "acme").Paused || db.queuePause("new", "acme").Paused {
		t.Fatal("a follower changed a queue state")
	}
}

// ---------------- a new leader ----------------

// The voters of this harness do not report what they apply, so the new leader
// remembers the queues as they were. Its first gate looks at the store, and
// nothing is claimed before that.
func TestNewLeaderHoldsTheQueuesItsStoreSays(t *testing.T) {
	f := newFailover(t)
	before, after := openStates(t, f.before.db), openStates(t, f.after.db)
	mustPause(t, before, "resumed-later", gateTenant)
	f.share(t)
	f.after.db.NoteApplied(nil)
	mustResume(t, before, "resumed-later", gateTenant)
	f.before.create(t, "t1")
	mustPause(t, before, gateCommand, gateTenant)
	f.elect()
	if !f.after.db.queuePause("resumed-later", gateTenant).Paused || f.after.db.queuePause(gateCommand, gateTenant).Paused {
		t.Fatal("setup: the new leader has heard of the last writes")
	}
	if task, ok, err := f.after.tasks.Claim(context.Background(), gateWorker, []domain.Command{gateCommand}, 60, 10, 3, gateTenant); err != nil || ok {
		t.Fatalf("the new leader handed out %+v of a paused queue, err=%v", task, err)
	}
	if f.after.db.queuePause("resumed-later", gateTenant).Paused {
		t.Fatal("the new leader still holds a queue that was resumed")
	}
	mustResume(t, after, gateCommand, gateTenant)
	f.after.claim(t, gateWorker)
}

// queueStateCases are the operations of the queue states in the matrix of
// TestNewLeaderDecidesFromItsWholeLog.
func queueStateCases() []gateCase {
	ctx := context.Background()
	open := func(r *gateRun, v *voter) *QueueStateStore {
		r.t.Helper()
		states, err := OpenQueueStateStore(v.db)
		r.must(err)
		return states
	}
	paused := func(r *gateRun) {
		_, _, err := open(r, r.before).Pause(ctx, gateCommand, gateTenant, pauseBy("alice"))
		r.must(err)
	}
	return []gateCase{
		{name: "pause of a paused queue", acked: paused, act: func(r *gateRun) {
			if stored, changed, err := open(r, r.after).Pause(ctx, gateCommand, gateTenant, pauseBy("bob")); err != nil || changed || stored.PausedBy != "alice" {
				r.t.Fatalf("pause: %+v changed=%v err=%v; want the one that was acknowledged", stored, changed, err)
			}
		}},
		{name: "resume", acked: paused, act: func(r *gateRun) {
			if ended, err := open(r, r.after).Resume(ctx, gateCommand, gateTenant); err != nil || ended.PausedBy != "alice" {
				r.t.Fatalf("resume ended %+v err=%v; want the pause that was acknowledged", ended, err)
			}
		}},
	}
}
