package pebble

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	waitCmd      domain.Command = "wait-topic"
	waitOtherCmd domain.Command = "wait-other-topic"
	waitTenant                  = "tenant-a"
	waitWorker                  = "w-wait"
)

// newWaitRepo opens a repository whose fallback tick never fires, so that
// only a signal can wake a claim.
func newWaitRepo(t *testing.T) *TaskRepository {
	t.Helper()
	repo := NewTaskRepository(openTestDB(t), time.UTC, "fixed", 1, 5)
	repo.claimFallback = time.Hour
	return repo
}

// awake returns a claim that is about to look at its queues.
func awake(t *testing.T, repo repository.TaskRepository, commands ...domain.Command) *claimWaiter {
	t.Helper()
	w, ok := repo.ClaimWaiter(commands, waitTenant).(*claimWaiter)
	if !ok {
		t.Fatal("not a claimWaiter")
	}
	return w
}

// asleep returns a claim that looked, found nothing and sleeps, as it is in
// the middle of Wait. rise ends its sleep.
func asleep(t *testing.T, repo repository.TaskRepository, commands ...domain.Command) *claimWaiter {
	t.Helper()
	w := awake(t, repo, commands...)
	if !w.sleep() {
		t.Fatal("setup: the queue had activity before the claim slept")
	}
	return w
}

func manyAsleep(t *testing.T, repo repository.TaskRepository, n int) []*claimWaiter {
	t.Helper()
	waiters := make([]*claimWaiter, n)
	for i := range waiters {
		waiters[i] = asleep(t, repo, waitCmd)
	}
	return waiters
}

// woken reports whether a sleeping claim has been woken. The call that wakes
// it returns after the fact, so this needs no waiting.
func (w *claimWaiter) woken() bool { return len(w.wake) == 1 }

// requireWoken checks which of the sleeping claims have been woken.
func requireWoken(t *testing.T, when string, waiters []*claimWaiter, want ...int) {
	t.Helper()
	got := []int{}
	for i, w := range waiters {
		if w.woken() {
			got = append(got, i)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("%s: woken claims %v, want %v", when, got, want)
	}
}

func closeAll(waiters []*claimWaiter) {
	for _, w := range waiters {
		w.rise()
		w.Close()
	}
}

func tryEnqueue(repo repository.TaskRepository, cmd domain.Command, visibleAt time.Time) (*domain.Task, error) {
	return repo.Enqueue(context.Background(), cmd, `{}`, 0, "", 5, "", "", "", visibleAt, waitTenant)
}

func waitEnqueue(t *testing.T, repo repository.TaskRepository, cmd domain.Command, visibleAt time.Time) *domain.Task {
	t.Helper()
	task, err := tryEnqueue(repo, cmd, visibleAt)
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	return task
}

func waitClaim(t *testing.T, repo repository.TaskRepository, commands ...domain.Command) (*domain.Task, bool) {
	t.Helper()
	task, ok, err := repo.Claim(context.Background(), waitWorker, commands, 60, 50, 5, waitTenant)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	return task, ok
}

func tryNack(repo repository.TaskRepository, id string, delaySeconds int) error {
	_, err := repo.Nack(context.Background(), id, waitWorker, waitTenant, coretask.Nack{DelaySeconds: delaySeconds}, coretask.Limits{MaxAttempts: 5})
	return err
}

func tryDefer(repo repository.TaskRepository, id string, delaySeconds int) error {
	_, err := repo.Defer(context.Background(), id, waitWorker, waitTenant, coretask.Deferral{DelaySeconds: delaySeconds}, coretask.Limits{MaxAttempts: 5})
	return err
}

func tryAbandon(repo repository.TaskRepository, id string) error { return tryDefer(repo, id, 0) }

// requireNobodyWaits fails if a closed claim left anything behind.
func requireNobodyWaits(t *testing.T, repos ...*TaskRepository) {
	t.Helper()
	for i, r := range repos {
		a := &r.db.activity
		a.mu.Lock()
		queues := len(a.queues)
		a.mu.Unlock()
		if n := a.waiting.Load(); n != 0 || queues != 0 {
			t.Fatalf("shard %d: %d places and %d queues left after every claim was closed", i, n, queues)
		}
	}
}

// Everything that may let a claim succeed reaches the claims that wait: one that
// sleeps is woken, and one that is still looking does not go to sleep.
func TestWaitingClaimLearnsOfEveryWayATaskBecomesReady(t *testing.T) {
	t.Parallel()
	taken := func(t *testing.T, repo *TaskRepository) *domain.Task {
		t.Helper()
		waitEnqueue(t, repo, waitCmd, time.Time{})
		task, ok := waitClaim(t, repo, waitCmd)
		if !ok {
			t.Fatal("setup: nothing to claim")
		}
		return task
	}
	dead := func(t *testing.T, repo *TaskRepository) *domain.Task {
		t.Helper()
		return deadLetter(t, repo, waitCmd, waitTenant, 0)
	}
	// busy is a ready task that somebody else looks at, so claims pass it by.
	busy := func(t *testing.T, repo *TaskRepository) *domain.Task {
		t.Helper()
		task := waitEnqueue(t, repo, waitCmd, time.Time{})
		if !repo.tryReserve(task.ID) {
			t.Fatal("setup: the task is in flight already")
		}
		if got, ok := waitClaim(t, repo, waitCmd); ok {
			t.Fatalf("setup: a claim took %s although it is in flight", got.ID)
		}
		return task
	}
	none := func(*testing.T, *TaskRepository) *domain.Task { return nil }
	tests := []struct {
		name  string
		setup func(*testing.T, *TaskRepository) *domain.Task
		act   func(*TaskRepository, *domain.Task) error
	}{
		{"enqueue", none, func(r *TaskRepository, _ *domain.Task) error {
			_, err := tryEnqueue(r, waitCmd, time.Time{})
			return err
		}},
		{"enqueue in another case", none, func(r *TaskRepository, _ *domain.Task) error {
			_, err := tryEnqueue(r, "WAIT-Topic", time.Time{})
			return err
		}},
		{"nack without delay", taken, func(r *TaskRepository, task *domain.Task) error {
			return tryNack(r, task.ID, 0)
		}},
		{"abandon", taken, func(r *TaskRepository, task *domain.Task) error {
			return tryAbandon(r, task.ID)
		}},
		{"a claim that is taken back", taken, func(r *TaskRepository, task *domain.Task) error {
			_, err := r.Release(context.Background(), task, coretask.Limits{MaxAttempts: 5})
			return err
		}},
		{"the end of a refused requeue", busy, func(r *TaskRepository, task *domain.Task) error {
			r.release(task.ID)
			return nil
		}},
		{"requeue of a dead-lettered task", dead, func(r *TaskRepository, task *domain.Task) error {
			_, err := r.RequeueDLQTask(context.Background(), task.ID)
			return err
		}},
		{"requeue of a dead-letter queue", dead, func(r *TaskRepository, _ *domain.Task) error {
			_, err := r.RequeueDLQ(context.Background(), waitCmd, waitTenant, 10)
			return err
		}},
		{"a hint a failed claim gives back", none, func(r *TaskRepository, _ *domain.Task) error {
			r.finishHint(waitCmd, waitTenant, 0, pendingHint{seq: 1, id: "given-back"}, true)
			return nil
		}},
		{"a change of leader", none, func(r *TaskRepository, _ *domain.Task) error {
			r.db.activity.signalAll()
			return nil
		}},
		{"activity another part of the server reports", none, func(r *TaskRepository, _ *domain.Task) error {
			r.db.NoteQueueActivity(waitCmd, waitTenant)
			return nil
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			repo := newWaitRepo(t)
			task := tt.setup(t, repo)
			sleeping, looking := asleep(t, repo, waitCmd), awake(t, repo, waitCmd)
			if err := tt.act(repo, task); err != nil {
				t.Fatal(err)
			}
			if !sleeping.woken() {
				t.Error("the sleeping claim was not woken")
			}
			if looking.sleep() {
				t.Error("the claim that was looking went to sleep")
			}
			closeAll([]*claimWaiter{sleeping, looking})
			requireNobodyWaits(t, repo)
		})
	}
}

// The signal comes after the hint: a claim woken before it would look, find
// nothing and sleep in front of the task.
func TestClaimIsWokenOnceItCanSeeTheTask(t *testing.T) {
	t.Parallel()
	publish := map[string]func(*TaskRepository){
		"publish":   func(r *TaskRepository) { r.publishPending(waitCmd, waitTenant, 0, 1, "task-1") },
		"give back": func(r *TaskRepository) { r.finishHint(waitCmd, waitTenant, 0, pendingHint{seq: 1, id: "task-1"}, true) },
	}
	for name, act := range publish {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			repo := newWaitRepo(t)
			w := asleep(t, repo, waitCmd)
			repo.dispatchMu.Lock() // the hint cannot be queued yet
			go act(repo)
			early := wait.Poll(100*time.Millisecond, w.woken)
			repo.dispatchMu.Unlock()
			if early {
				t.Fatal("woken before the hint was queued")
			}
			wait.Until(t, wait.DefaultTimeout, "the claim to be woken", w.woken)
			if repo.readyPriorities(waitCmd, waitTenant) == 0 {
				t.Fatal("woken without a hint")
			}
			closeAll([]*claimWaiter{w})
		})
	}
}

// Activity of another tenant or command is not the waiting claim's business.
func TestWaitingClaimSleepsThroughOtherQueues(t *testing.T) {
	t.Parallel()
	repo := newWaitRepo(t)
	sleeping, looking := asleep(t, repo, waitCmd), awake(t, repo, waitCmd)
	repo.db.NoteQueueActivity(waitOtherCmd, waitTenant)
	repo.db.NoteQueueActivity(waitCmd, "tenant-b")
	repo.db.NoteQueueActivity(waitCmd, "")
	if sleeping.woken() || !looking.sleep() {
		t.Fatal("disturbed by another queue")
	}
	closeAll([]*claimWaiter{sleeping, looking})
}

// One claim at a time is on its way to a queue. It wakes the next when it
// takes a task and leaves others, before it commits its own.
func TestClaimsAreWokenOneAfterAnother(t *testing.T) {
	t.Parallel()
	repo := newWaitRepo(t)
	waiters := manyAsleep(t, repo, 5)
	for range 3 {
		waitEnqueue(t, repo, waitCmd, time.Time{})
	}
	requireWoken(t, "three tasks", waiters, 0)

	next := []int{1, 2, -1}
	for i, want := range next {
		waiters[i].rise()
		if _, ok := waitClaim(t, repo, waitCmd); !ok {
			t.Fatalf("claim %d found nothing", i)
		}
		if want >= 0 {
			requireWoken(t, fmt.Sprintf("claim %d took a task", i), waiters, want)
		} else {
			requireWoken(t, "the last task was taken", waiters)
		}
		waiters[i].Close()
	}
	requireWoken(t, "no task is left", waiters)
	closeAll(waiters[3:])
	requireNobodyWaits(t, repo)
}

// The claim that has slept longest is woken first, and one that found nothing
// starts over at the end.
func TestLongestAsleepIsWokenFirst(t *testing.T) {
	t.Parallel()
	repo := newWaitRepo(t)
	waiters := manyAsleep(t, repo, 3)
	for _, want := range []int{0, 1, 2, 0} {
		repo.db.NoteQueueActivity(waitCmd, waitTenant)
		requireWoken(t, "activity without a task", waiters, want)
		waiters[want].rise()
		if !waiters[want].sleep() {
			t.Fatal("a claim that has looked again cannot sleep")
		}
	}
	closeAll(waiters)
	requireNobodyWaits(t, repo)
}

// A claim that waits for two queues sleeps at both and is woken once. While it
// is on its way, activity of the other queue wakes somebody else.
func TestClaimOfTwoQueuesIsWokenOnce(t *testing.T) {
	t.Parallel()
	repo := newWaitRepo(t)
	both := asleep(t, repo, waitCmd, waitOtherCmd, waitCmd) // a repeated command counts once
	other := asleep(t, repo, waitOtherCmd)
	waiters := []*claimWaiter{both, other}
	if got := repo.db.activity.waiting.Load(); got != 3 {
		t.Fatalf("%d places, want 3", got)
	}
	repo.db.NoteQueueActivity(waitCmd, waitTenant)
	requireWoken(t, "activity of the first queue", waiters, 0)
	repo.db.NoteQueueActivity(waitOtherCmd, waitTenant)
	requireWoken(t, "activity of the second queue", waiters, 0, 1)
	closeAll(waiters)
	requireNobodyWaits(t, repo)
}

// A claim that is getting up is out of one queue before the other, and can be
// woken a second time in between. It answers for both wake-ups: a queue whose
// wake-up got lost would wait for this claim for good and wake nobody else.
func TestSecondWakeUpWhileAClaimGetsUp(t *testing.T) {
	t.Parallel()
	repo := newWaitRepo(t)
	both := asleep(t, repo, waitCmd, waitOtherCmd)
	next, nextOther := asleep(t, repo, waitCmd), asleep(t, repo, waitOtherCmd)
	waitEnqueue(t, repo, waitCmd, time.Time{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	both.block(ctx) // takes the first wake-up, as in the middle of Wait
	waitEnqueue(t, repo, waitOtherCmd, time.Time{})
	if !both.woken() {
		t.Fatal("setup: no second wake-up")
	}
	both.rise()
	both.Close() // without a look at either queue
	if !next.woken() || !nextOther.woken() {
		t.Fatalf("passed on to the next claim of the first queue: %v, of the second: %v", next.woken(), nextOther.woken())
	}
	closeAll([]*claimWaiter{next, nextOther})
	requireNobodyWaits(t, repo)
}

// A woken claim may not get to the queue it was woken for. If a task is left
// there, the next claim is woken, unless one is on its way already.
func TestUnusedWakeUpGoesToTheNextClaim(t *testing.T) {
	t.Parallel()
	t.Run("the caller went away", func(t *testing.T) {
		t.Parallel()
		repo := newWaitRepo(t)
		waiters := manyAsleep(t, repo, 2)
		waitEnqueue(t, repo, waitCmd, time.Time{})
		waiters[0].rise()
		waiters[0].Close() // without a look at the queue
		requireWoken(t, "a task is left", waiters, 1)
		closeAll(waiters[1:])
	})
	t.Run("a task of another queue came first", func(t *testing.T) {
		t.Parallel()
		repo := newWaitRepo(t)
		first, second := asleep(t, repo, waitOtherCmd, waitCmd), asleep(t, repo, waitCmd)
		waitEnqueue(t, repo, waitCmd, time.Time{})
		waitEnqueue(t, repo, waitOtherCmd, time.Time{})
		first.rise()
		if task, ok := waitClaim(t, repo, waitOtherCmd, waitCmd); !ok || task.Command != waitOtherCmd {
			t.Fatalf("setup: claimed %+v", task)
		}
		if second.woken() {
			t.Fatal("setup: the second claim was woken early")
		}
		first.Close()
		if !second.woken() {
			t.Fatal("the task of the first queue has nobody on the way to it")
		}
		closeAll([]*claimWaiter{second})
	})
	t.Run("the task was taken", func(t *testing.T) {
		t.Parallel()
		repo := newWaitRepo(t)
		waiters := manyAsleep(t, repo, 2)
		waitEnqueue(t, repo, waitCmd, time.Time{})
		waiters[0].rise()
		if _, ok := waitClaim(t, repo, waitCmd); !ok {
			t.Fatal("setup: nothing to claim")
		}
		waiters[0].Close()
		requireWoken(t, "no task is left", waiters)
		closeAll(waiters[1:])
	})
	t.Run("another claim is on its way", func(t *testing.T) {
		t.Parallel()
		repo := newWaitRepo(t)
		waiters := manyAsleep(t, repo, 3)
		waitEnqueue(t, repo, waitCmd, time.Time{})
		waiters[0].rise()
		waitEnqueue(t, repo, waitCmd, time.Time{})
		requireWoken(t, "a second task", waiters, 1)
		waiters[0].Close()
		requireWoken(t, "the first claim left", waiters, 1)
		closeAll(waiters[1:])
	})
}

// One report is enough for any number of tasks. A resumed queue or a raised
// limit relies on it.
func TestOneSignalReachesEveryReadyTask(t *testing.T) {
	t.Parallel()
	// With a cap of one hint, the other tasks are known to storage only and
	// come back one at a time.
	for name, hintCap := range map[string]int{"queue in memory": maxHintsPerQueue, "queue beyond the hint cap": 1} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			repo := newTaskRepository(openTestDB(t), time.UTC, "fixed", 1, 5, hintCap)
			repo.claimFallback = time.Hour
			const tasks = 5
			for range tasks {
				waitEnqueue(t, repo, waitCmd, time.Time{}) // nobody waits, so nobody is told
			}
			waiters := manyAsleep(t, repo, tasks+2)
			repo.db.NoteQueueActivity(waitCmd, waitTenant)
			for i, w := range waiters[:tasks] {
				if !w.woken() {
					t.Fatalf("claim %d was not woken", i)
				}
				w.rise()
				if _, ok := waitClaim(t, repo, waitCmd); !ok {
					t.Fatalf("claim %d found nothing", i)
				}
				w.Close()
			}
			requireWoken(t, "no task is left", waiters)
			closeAll(waiters[tasks:])
			requireNobodyWaits(t, repo)
		})
	}
}

// A batch claim wakes the next claim when it is full, because more may follow.
func TestFullBatchWakesTheNextClaim(t *testing.T) {
	t.Parallel()
	repo := newWaitRepo(t)
	for range 5 {
		waitEnqueue(t, repo, waitCmd, time.Time{})
	}
	waiters := manyAsleep(t, repo, 4)
	repo.db.NoteQueueActivity(waitCmd, waitTenant)
	for i, want := range []int{2, 2, 1} {
		requireWoken(t, "tasks are left", waiters, i)
		waiters[i].rise()
		tasks, err := repo.ClaimMany(context.Background(), waitWorker, []domain.Command{waitCmd}, 60, 2, 50, 5, waitTenant)
		if err != nil || len(tasks) != want {
			t.Fatalf("batch %d: %d tasks, %v; want %d", i, len(tasks), err, want)
		}
	}
	requireWoken(t, "no task is left", waiters)
	closeAll(waiters)
	requireNobodyWaits(t, repo)
}

// A claim that spends its inspection budget on stale hints has not seen the
// whole queue. It goes on at once instead of sleeping in front of a live task.
func TestClaimThatStoppedEarlyGoesOn(t *testing.T) {
	t.Parallel()
	const stale, budget = 5, 2
	commands := []domain.Command{waitCmd}
	attempts := map[string]func(context.Context, *TaskRepository) ([]*domain.Task, error){
		"one task": func(ctx context.Context, r *TaskRepository) ([]*domain.Task, error) {
			task, ok, err := r.Claim(ctx, waitWorker, commands, 60, budget, 5, waitTenant)
			if !ok {
				return nil, err
			}
			return []*domain.Task{task}, err
		},
		"batch": func(ctx context.Context, r *TaskRepository) ([]*domain.Task, error) {
			return r.ClaimMany(ctx, waitWorker, commands, 60, budget, 50, 5, waitTenant)
		},
	}
	for name, attempt := range attempts {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			repo := newWaitRepo(t)
			for range stale {
				makeClaimHintGhost(t, repo.db, enqueueClaimHint(t, repo, waitCmd, waitTenant, 0))
			}
			live := enqueueClaimHint(t, repo, waitCmd, waitTenant, 0)
			ctx, cancel := context.WithTimeout(context.Background(), wait.DefaultTimeout)
			defer cancel()
			w := awake(t, repo, waitCmd)
			defer w.Close()
			for {
				tasks, err := attempt(ctx, repo)
				if err != nil {
					t.Fatal(err)
				}
				if len(tasks) > 0 {
					if len(tasks) != 1 || tasks[0].ID != live.ID {
						t.Fatalf("claimed %+v, want %s", tasks, live.ID)
					}
					return
				}
				if !w.Wait(ctx) {
					t.Fatal("the claim sleeps in front of a live task")
				}
			}
		})
	}
}

// Wait returns at once when something happened while the claim looked, and
// only then: a claim that has seen it sleeps again.
func TestWaitReturnsOnceForWhatTheClaimMissed(t *testing.T) {
	t.Parallel()
	repo := newWaitRepo(t)
	w := awake(t, repo, waitCmd)
	defer w.Close()
	repo.db.NoteQueueActivity(waitCmd, waitTenant)
	if !w.Wait(context.Background()) {
		t.Fatal("the claim slept through activity it had not seen")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if w.Wait(ctx) {
		t.Fatal("Wait returned again without new activity")
	}
}

func TestWaitEndsWithItsContextAndLeavesNoPlace(t *testing.T) {
	t.Parallel()
	repo := newWaitRepo(t)
	ctx, cancel := context.WithCancel(context.Background())
	const claims = 20
	ended := make(chan bool, claims)
	for range claims {
		go func() {
			w := repo.ClaimWaiter([]domain.Command{waitCmd, waitOtherCmd}, waitTenant)
			defer func() { ended <- true }()
			defer w.Close()
			if w.Wait(ctx) {
				t.Error("Wait reported activity on an idle queue")
			}
		}()
	}
	wait.Until(t, wait.DefaultTimeout, "every claim to wait", func() bool {
		return repo.db.activity.waiting.Load() == 2*claims
	})
	cancel()
	for range claims {
		<-ended
	}
	requireNobodyWaits(t, repo)
}

func TestWaitTriesAgainWithoutASignal(t *testing.T) {
	t.Parallel()
	repo := newWaitRepo(t)
	repo.claimFallback = 10 * time.Millisecond
	for name, commands := range map[string][]domain.Command{"a queue": {waitCmd}, "no queue": nil} {
		w := awake(t, repo, commands...)
		for range 3 {
			if !w.Wait(context.Background()) {
				t.Fatalf("%s: the fallback tick did not end the wait", name)
			}
		}
		w.Close()
	}
	requireNobodyWaits(t, repo)
}

// ---------------- delayed tasks ----------------

// claimWaiting is the loop of the claim service on one repository.
func claimWaiting(ctx context.Context, repo repository.TaskRepository, commands ...domain.Command) (*domain.Task, error) {
	w := repo.ClaimWaiter(commands, waitTenant)
	defer w.Close()
	for {
		task, ok, err := repo.Claim(ctx, waitWorker, commands, 60, 50, 5, waitTenant)
		if err != nil || ok {
			return task, err
		}
		if !w.Wait(ctx) {
			return nil, ctx.Err()
		}
	}
}

// startClaim runs claimWaiting and returns once the claim waits.
func startClaim(t *testing.T, repo repository.TaskRepository, activity *queueActivity) <-chan *domain.Task {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait.DefaultTimeout)
	t.Cleanup(cancel)
	got := make(chan *domain.Task, 1)
	go func() {
		task, err := claimWaiting(ctx, repo, waitCmd)
		if err != nil {
			t.Errorf("waiting claim: %v", err)
		}
		got <- task
	}()
	wait.Until(t, wait.DefaultTimeout, "the claim to wait", func() bool { return activity.waiting.Load() > 0 })
	return got
}

// A delayed task reaches a claim that waits within a second of its due time,
// whichever came first and whatever else is delayed.
func TestDelayedTaskReachesAWaitingClaimWhenDue(t *testing.T) {
	t.Parallel()
	const delay = 2 * time.Second
	arrives := func(t *testing.T, got <-chan *domain.Task, want *domain.Task, due time.Time) {
		t.Helper()
		task := <-got
		if task == nil || task.ID != want.ID {
			t.Fatalf("claimed %+v, want %s", task, want.ID)
		}
		// Delayed tasks are due by the second, so up to one second early.
		if late := time.Since(due); late > time.Second || late < -time.Second {
			t.Fatalf("delivered %s after its due time", late)
		}
	}
	t.Run("task first", func(t *testing.T) {
		t.Parallel()
		repo := newWaitRepo(t)
		due := time.Now().Add(delay)
		task := waitEnqueue(t, repo, waitCmd, due)
		arrives(t, startClaim(t, repo, &repo.db.activity), task, due)
		requireNobodyWaits(t, repo)
	})
	t.Run("claim first", func(t *testing.T) {
		t.Parallel()
		repo := newWaitRepo(t)
		got := startClaim(t, repo, &repo.db.activity)
		due := time.Now().Add(delay)
		arrives(t, got, waitEnqueue(t, repo, waitCmd, due), due)
	})
	t.Run("due before the one that was expected", func(t *testing.T) {
		t.Parallel()
		repo := newWaitRepo(t)
		waitEnqueue(t, repo, waitCmd, time.Now().Add(time.Hour))
		got := startClaim(t, repo, &repo.db.activity)
		due := time.Now().Add(delay)
		arrives(t, got, waitEnqueue(t, repo, waitCmd, due), due)
	})
	for name, giveBack := range map[string]func(repository.TaskRepository, string, int) error{
		"nack with a delay":  tryNack,
		"defer with a delay": tryDefer,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			repo := newWaitRepo(t)
			task := waitEnqueue(t, repo, waitCmd, time.Time{})
			if _, ok := waitClaim(t, repo, waitCmd); !ok {
				t.Fatal("setup: nothing to claim")
			}
			got := startClaim(t, repo, &repo.db.activity)
			due := time.Now().Add(delay)
			if err := giveBack(repo, task.ID, int(delay/time.Second)); err != nil {
				t.Fatal(err)
			}
			arrives(t, got, task, due)
		})
	}
	t.Run("a lease the reaper ended", func(t *testing.T) {
		t.Parallel()
		repo := newWaitRepo(t)
		task := waitEnqueue(t, repo, waitCmd, time.Time{})
		if _, ok := waitClaim(t, repo, waitCmd); !ok {
			t.Fatal("setup: nothing to claim")
		}
		got := startClaim(t, repo, &repo.db.activity)
		expireLeaseOf(t, repo.db, task.ID)
		reaper := NewReaper(repo.db, time.UTC, slog.Default(), ReaperOptions{
			BackoffPolicy: "fixed", BackoffBaseSeconds: 1, BackoffMaxSeconds: 5, OnDelayed: repo.NoteDelayed,
		})
		due := time.Now().Add(time.Second)
		if _, err := reaper.sweepLeases(context.Background()); err != nil {
			t.Fatal(err)
		}
		arrives(t, got, task, due)
	})
	t.Run("on one of several shards", func(t *testing.T) {
		t.Parallel()
		sharded, shards := newShardedDLQRepo(t, 4)
		for _, r := range shards {
			r.claimFallback = time.Hour
		}
		got := startClaim(t, sharded, &shards[3].db.activity)
		due := time.Now().Add(delay)
		arrives(t, got, waitEnqueue(t, sharded, waitCmd, due), due)
		requireNobodyWaits(t, shards...)
	})
}

// The due time wakes one claim, not all that wait for the queue, and another
// one if the first left without looking.
func TestDueTimeWakesOneClaimAndThenTheNext(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T, recheck time.Duration) (*TaskRepository, []*claimWaiter) {
		t.Helper()
		repo := newWaitRepo(t)
		repo.delayedRecheck = recheck
		waiters := manyAsleep(t, repo, 5)
		waitEnqueue(t, repo, waitCmd, time.Now().Add(time.Second))
		wait.Until(t, wait.DefaultTimeout, "the first claim to be woken", waiters[0].woken)
		return repo, waiters
	}
	t.Run("one", func(t *testing.T) {
		t.Parallel()
		repo, waiters := setup(t, time.Hour)
		requireWoken(t, "one due task", waiters, 0)
		// The task stays in the delayed set until the woken claim has moved
		// it. Until then it must not wake the others one by one.
		waiters[0].rise()
		if wait.Poll(100*time.Millisecond, waiters[1].woken) {
			t.Fatal("a second claim was woken for the same due task")
		}
		closeAll(waiters)
		requireNobodyWaits(t, repo)
	})
	t.Run("the next", func(t *testing.T) {
		t.Parallel()
		_, waiters := setup(t, 10*time.Millisecond)
		closeAll(waiters[:1])
		wait.Until(t, wait.DefaultTimeout, "the next claim to be woken", waiters[1].woken)
		closeAll(waiters[1:])
	})
}

// alarmOf returns the alarm set for ref, nil when there is none.
func alarmOf(repo *TaskRepository, ref queueRef) *delayedAlarm {
	a := &repo.db.activity
	a.mu.Lock()
	defer a.mu.Unlock()
	if q := a.queues[ref]; q != nil {
		return q.alarm
	}
	return nil
}

// The alarm of a queue ends with the last claim that waits for it.
func TestAlarmEndsWithTheLastClaim(t *testing.T) {
	t.Parallel()
	repo := newWaitRepo(t)
	ref := refOf(waitCmd, waitTenant)
	alarm := func() *delayedAlarm { return alarmOf(repo, ref) }
	far := time.Now().Add(time.Hour).Truncate(time.Second)
	waitEnqueue(t, repo, waitCmd, far)
	first, second := awake(t, repo, waitCmd), awake(t, repo, waitCmd)
	if a := alarm(); a == nil || !a.at.Equal(far) {
		t.Fatalf("alarm %+v, want one at %s", a, far)
	}
	near := far.Add(-time.Minute)
	waitEnqueue(t, repo, waitCmd, near)
	set := alarm()
	if set == nil || !set.at.Equal(near) {
		t.Fatalf("alarm %+v, want it moved to %s", set, near)
	}
	waitEnqueue(t, repo, waitCmd, far.Add(time.Minute))
	if alarm() != set {
		t.Fatal("a later task replaced the alarm of an earlier one")
	}
	first.Close()
	if alarm() != set {
		t.Fatal("the alarm ended while a claim still waits")
	}
	second.Close()
	if repo.db.activity.takeAlarm(ref, set) || alarm() != nil {
		t.Fatal("the alarm outlived the last claim")
	}
	// It rings for nobody, and for a queue that emptied in the meantime.
	repo.delayedDue(ref)
	repo.delayedDue(refOf(waitOtherCmd, waitTenant))
	requireNobodyWaits(t, repo)
}

// A server that stops cancels its streams and closes the store without waiting
// for their handlers, so an alarm may ring and a claim may get up when the
// store is gone. Neither may read it: Pebble panics on a read after Close.
func TestClaimGetsUpAfterTheStoreClosed(t *testing.T) {
	t.Parallel()
	db, err := Open(Options{Path: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	waitEnqueue(t, repo, waitCmd, time.Now().Add(time.Hour))
	sleeper := asleep(t, repo, waitCmd)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	ref := refOf(waitCmd, waitTenant)
	if !db.activity.takeAlarm(ref, alarmOf(repo, ref)) {
		t.Fatal("setup: no alarm for the delayed task")
	}
	repo.delayedDue(ref)
	closeAll([]*claimWaiter{sleeper, awake(t, repo, waitCmd)})
	requireNobodyWaits(t, repo)
}

// ---------------- leadership ----------------

// electedReplicator is a Raft stand-in whose leadership the test decides.
type electedReplicator struct {
	*barrierReplicator
	follower atomic.Bool
}

func (r *electedReplicator) IsLeader() bool         { return !r.follower.Load() }
func (r *electedReplicator) LeaderHTTPAddr() string { return "http://new-leader:8080" }

// A change of leader wakes every waiting claim at once: the ones on a node
// that lost it get the not-leader error, which names the new leader, and the
// ones on a node that gained it see what the earlier leader accepted.
func TestLeadershipChangeWakesEveryWaitingClaim(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	repl := &electedReplicator{barrierReplicator: &barrierReplicator{
		ambiguousAbsoluteReplicator: &ambiguousAbsoluteReplicator{db: db.Raw()},
		leadershipFeed:              newLeadershipFeed(t),
	}}
	repl.epoch.Store(1)
	db.AttachReplicator(repl)
	repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	repo.claimFallback = time.Hour
	if err := repo.EnsureLeaderDispatch(context.Background()); err != nil {
		t.Fatal(err)
	}

	const claims = 10
	ctx, cancel := context.WithTimeout(context.Background(), wait.DefaultTimeout)
	defer cancel()
	failed := make(chan error, claims)
	for range claims {
		go func() {
			_, err := claimWaiting(ctx, repo, waitCmd)
			failed <- err
		}()
	}
	wait.Until(t, wait.DefaultTimeout, "every claim to wait", func() bool { return db.activity.waiting.Load() == claims })
	repl.follower.Store(true)
	repl.observe <- false
	for range claims {
		var notLeader *NotLeaderError
		if err := <-failed; !errors.As(err, &notLeader) || notLeader.LeaderURL != "http://new-leader:8080" {
			t.Fatalf("waiting claim ended with %v, want the not-leader error", err)
		}
	}
	requireNobodyWaits(t, repo)

	// A claim over several shards goes on waiting where another node leads.
	// The alarm of a delayed task there is not its business until then.
	due := KeyDelayed(waitCmd, waitTenant, unixSeconds(time.Now().Add(-time.Minute)), "accepted-elsewhere")
	if err := db.Raw().Set(due, nil, nil); err != nil {
		t.Fatal(err)
	}
	w := asleep(t, repo, waitCmd)
	repo.delayedDue(refOf(waitCmd, waitTenant))
	if w.woken() {
		t.Fatal("woken for a shard another node leads")
	}
	repl.epoch.Add(1)
	repl.follower.Store(false)
	repl.observe <- true
	wait.Until(t, wait.DefaultTimeout, "the claim to be woken by the new leader", w.woken)
	closeAll([]*claimWaiter{w})
}

// ---------------- no lost wake-up ----------------

// batchWaiting is claimWaiting for up to max tasks.
func batchWaiting(ctx context.Context, repo repository.TaskRepository, max int, commands ...domain.Command) ([]*domain.Task, error) {
	batches, ok := repo.(interface {
		ClaimMany(ctx context.Context, workerID string, commands []domain.Command, leaseSeconds int, max int, inspectLimit int, maxAttemptsDefault int, tenantID string) ([]*domain.Task, error)
	})
	if !ok {
		return nil, errors.New("the repository has no batch claims")
	}
	w := repo.ClaimWaiter(commands, waitTenant)
	defer w.Close()
	for {
		tasks, err := batches.ClaimMany(ctx, waitWorker, commands, 60, max, 50, 5, waitTenant)
		if err != nil || len(tasks) > 0 {
			return tasks, err
		}
		if !w.Wait(ctx) {
			return nil, ctx.Err()
		}
	}
}

// Tasks are created, given back and claimed, alone and in batches, while claims
// come and go, with no fallback tick. If a wake-up were lost, a task would stay
// in its queue with the remaining claims asleep, and the round would not end.
func TestNoWakeUpIsLost(t *testing.T) {
	t.Parallel()
	const rounds = 150
	commands := []domain.Command{"lost-a", "lost-b", "lost-c"}
	repos := map[string]func(t *testing.T) (repository.TaskRepository, []*TaskRepository){
		"one shard": func(t *testing.T) (repository.TaskRepository, []*TaskRepository) {
			t.Helper()
			repo := newWaitRepo(t)
			return repo, []*TaskRepository{repo}
		},
		"three shards": func(t *testing.T) (repository.TaskRepository, []*TaskRepository) {
			t.Helper()
			sharded, shards := newShardedDLQRepo(t, 3)
			for _, r := range shards {
				r.claimFallback = time.Hour
			}
			return sharded, shards
		},
	}
	for name, open := range repos {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			repo, shards := open(t)
			for round := range rounds {
				lostWakeUpRound(t, repo, commands, round)
				requireNobodyWaits(t, shards...)
			}
		})
	}
}

func lostWakeUpRound(t *testing.T, repo repository.TaskRepository, commands []domain.Command, round int) {
	t.Helper()
	const steady, passing = 4, 6
	tasks := int64(1 + rand.IntN(6))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	claim := func(ctx context.Context, commands []domain.Command) ([]*domain.Task, error) {
		if rand.IntN(3) == 0 {
			return batchWaiting(ctx, repo, 1+rand.IntN(3), commands...)
		}
		task, err := claimWaiting(ctx, repo, commands...)
		if task == nil {
			return nil, err
		}
		return []*domain.Task{task}, err
	}
	var done atomic.Int64
	take := func(ctx context.Context, commands []domain.Command) {
		got, err := claim(ctx, commands)
		if err != nil && ctx.Err() == nil {
			t.Errorf("round %d: claim: %v", round, err)
		}
		for _, task := range got {
			if rand.IntN(4) == 0 { // back to the queue, for somebody else
				if err := tryAbandon(repo, task.ID); err != nil {
					t.Errorf("round %d: abandon: %v", round, err)
				}
			} else if done.Add(1) == tasks {
				cancel()
			}
		}
	}
	var wg sync.WaitGroup
	for i := range steady { // together these wait for every queue, to the end
		wg.Go(func() {
			mine := slices.Clone(commands)
			if i > 0 {
				mine = mine[i-1 : i]
			}
			for ctx.Err() == nil {
				take(ctx, mine)
			}
		})
	}
	for range passing { // these give up after a moment
		wg.Go(func() {
			short, stop := context.WithTimeout(ctx, rand.N(2*time.Millisecond))
			defer stop()
			mine := slices.Clone(commands)
			rand.Shuffle(len(mine), func(a, b int) { mine[a], mine[b] = mine[b], mine[a] })
			take(short, mine[:1+rand.IntN(len(mine))])
		})
	}
	for i := range tasks {
		wg.Go(func() {
			time.Sleep(rand.N(2 * time.Millisecond))
			cmd := commands[rand.IntN(len(commands))]
			if _, err := repo.Enqueue(context.Background(), cmd, fmt.Sprintf(`{"i":%d}`, i), rand.IntN(10), "", 100, "", "", "", time.Time{}, waitTenant); err != nil {
				t.Errorf("round %d: enqueue: %v", round, err)
			}
		})
	}
	wg.Wait()
	if got := done.Load(); got != tasks {
		t.Fatalf("round %d: %d of %d tasks delivered: a task is queued and every claim sleeps", round, got, tasks)
	}
}

// seenLeader is what a node knows about the leader of a shard: the node itself
// leads it, or the one with the address does.
type seenLeader struct {
	here bool
	addr string
}

func (l seenLeader) IsLeader() bool         { return l.here }
func (l seenLeader) LeaderHTTPAddr() string { return l.addr }
func (l seenLeader) Replicate([]byte) error { return ErrNotLeader }

// A claim goes to another node only if every task it could get is there.
func TestLeaderElsewhereIsTheOneThatLeadsEveryShard(t *testing.T) {
	const one, other = "http://node-2:8080", "http://node-3:8080"
	for name, tc := range map[string]struct {
		leaders []seenLeader
		want    string
	}{
		"another node leads every shard":     {[]seenLeader{{addr: one}, {addr: one}, {addr: one}}, one},
		"this node leads one of the shards":  {[]seenLeader{{addr: one}, {here: true}, {addr: one}}, ""},
		"this node leads every shard":        {[]seenLeader{{here: true}, {here: true}}, ""},
		"the leaders are on different nodes": {[]seenLeader{{addr: one}, {addr: one}, {addr: other}}, ""},
		"a shard elects its leader":          {[]seenLeader{{addr: one}, {}, {addr: one}}, ""},
		"no address is known":                {[]seenLeader{{}, {}}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			sharded, shards := newShardedDLQRepo(t, len(tc.leaders))
			for i, leader := range tc.leaders {
				shards[i].db.AttachReplicator(leader)
			}
			err := sharded.LeaderElsewhere()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("a claim is sent away: %v", err)
				}
				return
			}
			var elsewhere *NotLeaderError
			if !errors.As(err, &elsewhere) || elsewhere.LeaderURL != tc.want {
				t.Fatalf("err = %v, want the way to %s", err, tc.want)
			}
		})
	}
}
