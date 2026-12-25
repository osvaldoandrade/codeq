package pebble

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/limits"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// limits.maxQueuedPerQueue: a new task needs a place in its queue.

// The dead letters of copiedCommand go to quotaCommand (worldTopics).
const (
	quotaCommand  = domain.Command("second")
	copiedCommand = domain.Command("first")
	quotaTenant   = "tenant-a"
)

// add creates a task in the bounded queue.
func (w *waitingWorld) add(visibleAt time.Time) error {
	_, err := w.tasks.Enqueue(context.Background(), quotaCommand, `{}`, 0, "", 3, "", "", "", visibleAt, quotaTenant)
	return err
}

// take claims a task of the bounded queue.
func (w *waitingWorld) take(t *testing.T) *domain.Task {
	t.Helper()
	task, ok, err := w.tasks.Claim(context.Background(), countWorker, []domain.Command{quotaCommand}, 60, 50, 3, quotaTenant)
	if err != nil || !ok {
		t.Fatalf("claim: %v, %v", ok, err)
	}
	return task
}

func (w *waitingWorld) requireFull(t *testing.T, when string) {
	t.Helper()
	if err := w.add(time.Time{}); !errors.Is(err, domain.ErrQueueFull) {
		t.Fatalf("%s: create: %v, want %s", when, err, domain.ErrQueueFull.Code)
	}
}

func (w *waitingWorld) fill(t *testing.T, n int) {
	t.Helper()
	for i := range n {
		visibleAt := time.Time{}
		if i%2 == 1 {
			visibleAt = w.now().Add(time.Hour)
		}
		if err := w.add(visibleAt); err != nil {
			t.Fatalf("create %d of %d: %v", i+1, n, err)
		}
	}
}

// addAtOnce creates n tasks from as many goroutines and returns how many the
// queue took.
func (w *waitingWorld) addAtOnce(t *testing.T, n int) int64 {
	t.Helper()
	var taken atomic.Int64
	var clients sync.WaitGroup
	for range n {
		clients.Go(func() {
			switch err := w.add(time.Time{}); {
			case err == nil:
				taken.Add(1)
			case !errors.Is(err, domain.ErrQueueFull):
				t.Errorf("create: %v", err)
			}
		})
	}
	clients.Wait()
	return taken.Load()
}

// TestQuotaIsExactForConcurrentCreates: as many creates succeed as there are
// places, no more and no fewer, whichever shard their tasks go to.
func TestQuotaIsExactForConcurrentCreates(t *testing.T) {
	for mode, replicated := range worldModes {
		t.Run(mode, func(t *testing.T) {
			const quota = 40
			w := newWaitingWorld(t, 3, replicated, quota)
			if got := w.addAtOnce(t, quota); got != quota {
				t.Fatalf("%d of %d creates found a place, one for each", got, quota)
			}
			for round := range 5 {
				if got := w.addAtOnce(t, 20); got != 0 {
					t.Fatalf("round %d: a full queue took %d tasks", round, got)
				}
				w.take(t)
				w.take(t)
				w.take(t)
				if got := w.addAtOnce(t, 20); got != 3 {
					t.Fatalf("round %d: %d of 20 creates found one of 3 places", round, got)
				}
			}
			requireCounted(t, "at the end", w.waiting, w.dbs()...)
		})
	}
}

// TestQuotaRefusesOnlyNewTasks: what is on the server goes back to its queue
// however full that is, and then the queue has to drain before it takes more.
func TestQuotaRefusesOnlyNewTasks(t *testing.T) {
	const quota = 4
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		back func(w *waitingWorld, id string) error
	}{
		{"nack", func(w *waitingWorld, id string) error {
			_, err := w.tasks.Nack(ctx, id, countWorker, quotaTenant, coretask.Nack{}, coretask.Limits{MaxAttempts: 3})
			return err
		}},
		{"nack with a delay", func(w *waitingWorld, id string) error {
			_, err := w.tasks.Nack(ctx, id, countWorker, quotaTenant, coretask.Nack{DelaySeconds: 5}, coretask.Limits{MaxAttempts: 3})
			return err
		}},
		{"defer", func(w *waitingWorld, id string) error {
			_, err := w.tasks.Defer(ctx, id, countWorker, quotaTenant, coretask.Deferral{DelaySeconds: 5}, coretask.Limits{MaxAttempts: 3})
			return err
		}},
		{"a claim that did not reach its worker", func(w *waitingWorld, id string) error {
			task, err := w.tasks.Get(ctx, id)
			if err == nil {
				_, err = w.tasks.Release(ctx, task, coretask.Limits{MaxAttempts: 3})
			}
			return err
		}},
		{"expired lease", func(w *waitingWorld, _ string) error {
			w.clock.Add(int64(2 * time.Minute))
			for _, shard := range w.shards {
				if _, err := shard.reaper.sweepLeases(ctx); err != nil {
					return err
				}
			}
			return nil
		}},
		{"requeue of a dead letter", func(w *waitingWorld, id string) error {
			if _, err := w.tasks.Nack(ctx, id, countWorker, quotaTenant, coretask.Nack{NotRetryable: true}, coretask.Limits{MaxAttempts: 3}); err != nil {
				return err
			}
			_, err := w.tasks.RequeueDLQTask(ctx, id)
			return err
		}},
		{"requeue of the dead letters", func(w *waitingWorld, id string) error {
			if _, err := w.tasks.Nack(ctx, id, countWorker, quotaTenant, coretask.Nack{NotRetryable: true}, coretask.Limits{MaxAttempts: 3}); err != nil {
				return err
			}
			_, err := w.tasks.RequeueDLQ(ctx, quotaCommand, quotaTenant, 5)
			return err
		}},
		{"copy of a dead letter of another queue", func(w *waitingWorld, _ string) error {
			if _, err := w.tasks.Enqueue(ctx, copiedCommand, `{}`, 0, "", 3, "", "", "", time.Time{}, quotaTenant); err != nil {
				return err
			}
			task, ok, err := w.tasks.Claim(ctx, countWorker, []domain.Command{copiedCommand}, 60, 50, 3, quotaTenant)
			if err != nil || !ok {
				return errors.Join(err, errNothing)
			}
			_, err = w.tasks.Nack(ctx, task.ID, countWorker, quotaTenant, coretask.Nack{NotRetryable: true}, coretask.Limits{MaxAttempts: 3})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWaitingWorld(t, 2, false, quota)
			w.fill(t, quota)
			w.requireFull(t, "ready and delayed tasks")
			task := w.take(t)
			// The task in progress has left its place.
			if err := w.add(time.Time{}); err != nil {
				t.Fatalf("create after a claim: %v", err)
			}
			if err := tc.back(w, task.ID); err != nil {
				t.Fatalf("back to a full queue: %v", err)
			}
			if got := w.waiting.Of(quotaCommand, quotaTenant).Total(); got != quota+1 {
				t.Fatalf("%d tasks wait, want %d", got, quota+1)
			}
			w.requireFull(t, "over the quota")
			w.take(t)
			w.requireFull(t, "at the quota again")
			w.take(t)
			if err := w.add(time.Time{}); err != nil {
				t.Fatalf("create below the quota: %v", err)
			}
			requireCounted(t, "at the end", w.waiting, w.dbs()...)
		})
	}
}

// TestPurgedTasksLeaveTheirPlaces: a full queue takes as many new tasks as a
// purge has removed.
func TestPurgedTasksLeaveTheirPlaces(t *testing.T) {
	const quota = 6
	w := newWaitingWorld(t, 2, false, quota)
	w.fill(t, quota)
	for _, state := range []domain.QueueState{domain.QueueStateDelayed, domain.QueueStateReady} {
		w.requireFull(t, "before the purge of the "+string(state)+" tasks")
		out, err := w.tasks.PurgeQueue(context.Background(), quotaCommand, quotaTenant, state, purgeAll)
		if err != nil || out.Purged == 0 {
			t.Fatalf("purge of the %s tasks: %+v, %v", state, out, err)
		}
		if got := w.addAtOnce(t, 2*quota); got != int64(out.Purged) {
			t.Fatalf("%d creates found a place after a purge of %d %s tasks", got, out.Purged, state)
		}
	}
	requireCounted(t, "at the end", w.waiting, w.dbs()...)
}

// TestFullQueueStillAnswersRepeatedCreates: a client that did not hear of its
// create sends it again and gets the task, which needs no other place.
func TestFullQueueStillAnswersRepeatedCreates(t *testing.T) {
	type keys struct{ idempotency, deduplication, id string }
	w := newWaitingWorld(t, 2, false, 3)
	create := func(k keys) (*domain.Task, error) {
		return w.tasks.Enqueue(context.Background(), quotaCommand, `{}`, 0, "", 3, k.idempotency, k.deduplication, k.id, time.Time{}, quotaTenant)
	}
	created := map[keys]*domain.Task{}
	for _, k := range []keys{{idempotency: "key"}, {deduplication: "same"}, {id: "named"}} {
		task, err := create(k)
		if err != nil {
			t.Fatalf("%+v: %v", k, err)
		}
		created[k] = task
	}
	for _, k := range []keys{{idempotency: "other"}, {deduplication: "other"}, {id: "other"}, {}} {
		if _, err := create(k); !errors.Is(err, domain.ErrQueueFull) {
			t.Errorf("%+v is new: %v, want %s", k, err, domain.ErrQueueFull.Code)
		}
	}
	for k, first := range created {
		if again, err := create(k); err != nil || again.ID != first.ID {
			t.Errorf("%+v repeated on a full queue: %v, %v; want task %s", k, again, err, first.ID)
		}
	}
}

func quotaRefusals(t *testing.T) float64 {
	t.Helper()
	return counterOf(t, "codeq_quota_refused_total", map[string]string{"quota": "maxQueuedPerQueue"})
}

// TestQuotaIsPerQueue: another command and another tenant have places of their
// own, and the case of a command makes no difference.
func TestQuotaIsPerQueue(t *testing.T) {
	w := newWaitingWorld(t, 2, false, 1)
	create := func(cmd domain.Command, tenant string) error {
		_, err := w.tasks.Enqueue(context.Background(), cmd, `{}`, 0, "", 3, "", "", "", time.Time{}, tenant)
		return err
	}
	for _, q := range []struct {
		cmd    domain.Command
		tenant string
	}{{"one", "tenant-a"}, {"two", "tenant-a"}, {"one", "tenant-b"}, {"one", ""}} {
		if err := create(q.cmd, q.tenant); err != nil {
			t.Fatalf("first task of %v: %v", q, err)
		}
		refused := quotaRefusals(t)
		err := create(domain.Command(strings.ToUpper(string(q.cmd))), q.tenant)
		if !errors.Is(err, domain.ErrQueueFull) || !strings.Contains(err.Error(), "limits.maxQueuedPerQueue") {
			t.Fatalf("second task of %v: %v", q, err)
		}
		if got := quotaRefusals(t); got != refused+1 {
			t.Fatalf("codeq_quota_refused_total went from %v to %v", refused, got)
		}
	}
}

// TestQuotaAfterARestart: the first create after a start is decided by what is
// in the store.
func TestQuotaAfterARestart(t *testing.T) {
	w := newWaitingWorld(t, 3, false, 10)
	w.fill(t, 9)
	w.close()
	w.open(t)
	if err := w.add(time.Time{}); err != nil {
		t.Fatalf("the last place after the restart: %v", err)
	}
	w.requireFull(t, "after the restart")
	w.close()
	w.quota = 0
	w.open(t)
	if err := w.add(time.Time{}); err != nil {
		t.Fatalf("create without a quota: %v", err)
	}
}

// TestCreateHasItsPlaceWhileItWrites: nobody else gets the place of a create
// that is on its way, and it is free again if the create fails.
func TestCreateHasItsPlaceWhileItWrites(t *testing.T) {
	for name, outcome := range map[string]error{
		"and succeeds": nil,
		"and fails":    domain.ErrLeaderUnavailable.Withf("no quorum"),
	} {
		t.Run(name, func(t *testing.T) {
			w := newWaitingWorld(t, 1, true, 1)
			writing, finish, first := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			w.shards[0].leader.before = func() error {
				close(writing)
				<-finish
				return outcome
			}
			go func() { first <- w.add(time.Time{}) }()
			<-writing
			w.requireFull(t, "the first create writes")
			w.requireFull(t, "the first create still writes")
			close(finish)
			if err := <-first; !errors.Is(err, outcome) {
				t.Fatalf("the first create: %v, want %v", err, outcome)
			}
			if outcome != nil {
				w.fill(t, 1)
			}
			w.requireFull(t, "one task waits")
			requireCounted(t, "at the end", w.waiting, w.dbs()...)
		})
	}
}

// TestFailedCreateGivesItsPlaceBack: the queue does not fill up with creates
// that wrote nothing.
func TestFailedCreateGivesItsPlaceBack(t *testing.T) {
	w := newWaitingWorld(t, 1, true, 2)
	refusal := domain.ErrLeaderUnavailable.Withf("the queue of the log is full")
	for i := range 5 {
		w.shards[0].leader.before = func() error { return refusal }
		if err := w.add(time.Time{}); !errors.Is(err, refusal) {
			t.Fatalf("create %d: %v, want %v", i, err, refusal)
		}
	}
	w.fill(t, 2)
	w.requireFull(t, "after two that worked")
	requireCounted(t, "at the end", w.waiting, w.dbs()...)
}

// ---------------- leadership ----------------

// TestQuotaCountsEveryShardThisNodeLeads: a create goes to one shard and its
// queue is on all of them. When this node has just become the leader of another
// shard and nobody has used that one, the create counts it first.
func TestQuotaCountsEveryShardThisNodeLeads(t *testing.T) {
	w := newWaitingWorld(t, 2, true, 6)
	own, other := w.shards[0], w.shards[1]
	create := func(repo *TaskRepository) error {
		_, err := repo.Enqueue(context.Background(), quotaCommand, `{}`, 0, "", 3, "", "", "", time.Time{}, quotaTenant)
		return err
	}
	for _, repo := range []*TaskRepository{own.repo, other.repo, own.repo, other.repo, own.repo} {
		if err := create(repo); err != nil {
			t.Fatal(err)
		}
	}
	// Before this node led the other shard again, another leader took a task.
	last := KeyPending(quotaCommand, quotaTenant, 0, 1<<20, "from-another-leader")
	if err := other.db.Raw().Set(last, nil, pebbledb.NoSync); err != nil {
		t.Fatal(err)
	}
	other.leader.epoch.Add(1)
	if err := create(own.repo); !errors.Is(err, domain.ErrQueueFull) {
		t.Fatalf("3 tasks on each shard: %v", err)
	}

	// Somebody else leads the other shard now, with the tasks in it.
	other.leader.lose(t, other.db)
	for i := range 3 {
		if err := create(own.repo); err != nil {
			t.Fatalf("place %d of the 3 left on the own shard: %v", i+1, err)
		}
	}
	if err := create(own.repo); !errors.Is(err, domain.ErrQueueFull) {
		t.Fatalf("6 of 6 tasks on the own shard: %v", err)
	}
	if _, ok, err := own.repo.Claim(context.Background(), countWorker, []domain.Command{quotaCommand}, 60, 50, 3, quotaTenant); err != nil || !ok {
		t.Fatalf("claim: %v, %v", ok, err)
	}

	// Back again, but the state of the shard cannot be brought up to date.
	other.leader.barrierErr = domain.ErrLeaderUnavailable.Withf("no quorum")
	other.leader.epoch.Add(1)
	other.leader.follower.Store(false)
	if err := create(own.repo); !errors.Is(err, domain.ErrLeaderUnavailable) {
		t.Fatalf("a shard that cannot be counted: %v", err)
	}
	other.leader.barrierErr = nil
	if err := create(own.repo); !errors.Is(err, domain.ErrQueueFull) {
		t.Fatalf("5 tasks on the own shard and 3 on the other: %v", err)
	}
	if got := w.waiting.Of(quotaCommand, quotaTenant); got != (WaitingCount{Ready: 8}) {
		t.Fatalf("counted %+v", got)
	}
}

// TestNextLeaderAppliesTheQuota, with Raft: the node that takes over refuses the
// first create that is one too many.
func TestNextLeaderAppliesTheQuota(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	voters := openRaftVoters(t, ctx, 3)
	const quota = 6
	for _, v := range voters {
		v.db.waiting.tasks.declared = limits.Limits{MaxQueuedPerQueue: quota}
	}
	create := func(v *raftVoter, id string) error {
		_, err := v.tasks.Enqueue(ctx, gateCommand, `{}`, 0, "", 3, "", "", id, time.Time{}, gateTenant)
		return err
	}
	old, _ := raftLeader(t, voters)
	for i := range quota - 1 {
		if err := create(old, fmt.Sprintf("task-%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	old.close()
	next, _ := raftLeader(t, voters)
	if err := create(next, "last"); err != nil {
		t.Fatalf("the last place: %v", err)
	}
	if err := create(next, "too many"); !errors.Is(err, domain.ErrQueueFull) {
		t.Fatalf("one too many: %v, want %s", err, domain.ErrQueueFull.Code)
	}
}
