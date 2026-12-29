package pebble

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// sweepAll runs everything the reaper does about old tasks, as one tick of it.
func (f *policyFixture) sweepAll(t *testing.T) {
	t.Helper()
	if _, err := f.reaper.ttlSweep(context.Background()); err != nil {
		t.Fatalf("sweep of the time index: %v", err)
	}
	if _, err := f.reaper.retentionSweep(context.Background()); err != nil {
		t.Fatalf("sweep of the finished index: %v", err)
	}
	if _, err := f.reaper.keySweep(context.Background()); err != nil {
		t.Fatalf("sweep of the idempotency keys: %v", err)
	}
}

// finishNew creates a task, lets it wait and ends it. One that is to end
// CANCELLED is cancelled while it waits.
func (f *policyFixture) finishNew(t *testing.T, cmd domain.Command, status domain.TaskStatus, wait time.Duration) *domain.Task {
	t.Helper()
	task, err := f.create(cmd, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	f.skew += wait
	if status == domain.StatusCancelled {
		f.cancel(t, task, cancelReason)
		return f.stored(t, task.ID)
	}
	if claimed := f.claim(t, cmd); claimed == nil || claimed.ID != task.ID {
		t.Fatalf("claim: %+v", claimed)
	}
	finishAs(t, f.results, countWorker, countTenant, task.ID, status)
	return f.stored(t, task.ID)
}

// gone reports whether nothing of a task is left, and fails when only a part
// of it is.
func (f *policyFixture) gone(t *testing.T, task *domain.Task) bool {
	t.Helper()
	body, result, entries := stored(t, f.db, KeyTask(task.ID)), stored(t, f.db, KeyResult(task.ID)), indexKeys(t, f.db, task.ID)
	if body != result || body != (len(entries) > 0) {
		t.Fatalf("a part of %s is left: body %v, result %v, entries %q", task.ID, body, result, entries)
	}
	return !body
}

// TestRetentionCountsFromTheEndOfTheTask: a finished task and its result are
// kept as long as its queue says, whatever it waited before. Until v0.7.0 a
// task that waited 23 hours lost its result an hour after it was done.
func TestRetentionCountsFromTheEndOfTheTask(t *testing.T) {
	day := 24 * time.Hour
	for _, tc := range []struct {
		cmd    domain.Command
		status domain.TaskStatus
		keep   time.Duration
	}{
		{"plain", domain.StatusCompleted, day},
		{"plain", domain.StatusFailed, 14 * day},
		{"plain", domain.StatusCancelled, day},
		{"short", domain.StatusCompleted, time.Minute},
		{"short", domain.StatusFailed, time.Hour},
		{"short", domain.StatusCancelled, time.Minute},
		{"long", domain.StatusCompleted, 30 * day},
		{"long", domain.StatusCancelled, 30 * day},
		{"long", domain.StatusFailed, 2 * day}, // shorter than for the others
	} {
		for _, wait := range []time.Duration{0, 23 * time.Hour, 10 * day} {
			f := newPolicyFixture(t)
			f.topic(t, "short", queuetopic.Policy{RetentionSeconds: 60, DLQRetentionSeconds: 3600})
			f.topic(t, "long", queuetopic.Policy{RetentionSeconds: 30 * 86400, DLQRetentionSeconds: 2 * 86400})
			task := f.finishNew(t, tc.cmd, tc.status, wait)
			ended := f.skew
			for _, at := range []time.Duration{0, tc.keep / 2, tc.keep - time.Second} {
				f.skew = ended + at
				f.sweepAll(t)
				if f.gone(t, task) {
					t.Fatalf("%s of %s, after a wait of %s: gone %s after its end, kept for %s", tc.status, tc.cmd, wait, at, tc.keep)
				}
			}
			f.skew = ended + tc.keep + 2*time.Second
			f.sweepAll(t)
			if !f.gone(t, task) {
				t.Fatalf("%s of %s, after a wait of %s: still there %s after its end", tc.status, tc.cmd, wait, tc.keep)
			}
			if stats, err := f.repo.QueueStats(context.Background(), tc.cmd, countTenant); err != nil || stats.DLQ != 0 {
				t.Fatalf("the queue counts %+v, %v", stats, err)
			}
			checkFinishedIndex(t, f.db)
		}
	}
}

// TestAKeyForASingleUseOutlivesItsTask: the retention takes the task of a slot
// and leaves its key, which goes on to say that the slot has fired. The key of a
// client makes a new task by then.
func TestAKeyForASingleUseOutlivesItsTask(t *testing.T) {
	const cmd = domain.Command("plain")
	key := schedule.SlotKey("acme.nightly", time.Now())
	plain, once := context.Background(), coretask.WithSingleUseKey(context.Background())
	for name, end := range map[string]func(f *policyFixture, task *domain.Task){
		"its retention is over": func(f *policyFixture, task *domain.Task) {
			f.skew += 24*time.Hour + 2*time.Second
			if f.sweepAll(t); !f.gone(t, task) {
				t.Fatal("the task is still there")
			}
		},
		"it was deleted": func(f *policyFixture, task *domain.Task) {
			if err := f.repo.DeleteTask(plain, task.ID); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPolicyFixture(t)
			create := func(ctx context.Context) (*domain.Task, error) {
				return f.repo.Enqueue(ctx, cmd, `{}`, 0, "", 5, key, "", "", time.Time{}, countTenant)
			}
			task, err := create(once)
			if err != nil {
				t.Fatal(err)
			}
			finishAs(t, f.results, countWorker, countTenant, f.claim(t, cmd).ID, domain.StatusCompleted)
			if again, err := create(once); err != nil || again.ID != task.ID || again.Status != domain.StatusCompleted {
				t.Fatalf("while the task is stored: %+v, %v", again, err)
			}
			end(f, task)
			var spent *coretask.SpentKeyError
			if again, err := create(once); again != nil || !errors.As(err, &spent) || spent.TaskID != task.ID {
				t.Fatalf("a second create of %s: %+v, %v", task.ID, again, err)
			}
			if again, err := create(plain); err != nil || again.ID == task.ID {
				t.Fatalf("a client that repeats its key: %+v, %v", again, err)
			}
		})
	}
	t.Run("it cannot be read", func(t *testing.T) {
		f := newPolicyFixture(t)
		task, err := f.repo.Enqueue(once, cmd, `{}`, 0, "", 5, key, "", "", time.Time{}, countTenant)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.db.Set(KeyTask(task.ID), []byte("{")); err != nil {
			t.Fatal(err)
		}
		// Nobody knows whether it has run, so the slot has to be tried again.
		if again, err := f.repo.Enqueue(once, cmd, `{}`, 0, "", 5, key, "", "", time.Time{}, countTenant); err == nil || errors.As(err, new(*coretask.SpentKeyError)) {
			t.Fatalf("a second create: %+v, %v", again, err)
		}
	})
}

// TestRetentionLeavesWaitingAndRunningTasksAlone, however old they are.
func TestRetentionLeavesUnfinishedTasksAlone(t *testing.T) {
	f := newPolicyFixture(t)
	const cmd = domain.Command("plain")
	running := f.claimNew(t, cmd)
	waiting, err := f.create(cmd, 0, 3)
	if err != nil {
		t.Fatal(err)
	}
	requeued := f.finishNew(t, "other", domain.StatusFailed, 0)
	if _, err := f.repo.RequeueDLQTask(context.Background(), requeued.ID); err != nil {
		t.Fatal(err)
	}
	f.skew += 100 * 24 * time.Hour
	f.sweepAll(t)
	for _, task := range []*domain.Task{running, waiting, requeued} {
		if !stored(t, f.db, KeyTask(task.ID)) {
			t.Errorf("task %s of %s is gone", task.ID, task.Command)
		}
	}
}

// TestTasksFromBeforeTheIndexKeepTheirRetention: a task that finished while the
// cluster had members of the release before goes a day after its last change,
// and not by the finished index, which does not have it. The reaper and the
// cleanup of a tenant agree about that.
func TestTasksFromBeforeTheIndexKeepTheirRetention(t *testing.T) {
	t.Run("reaper", func(t *testing.T) {
		f := newPolicyFixture(t)
		testTasksFromBeforeTheIndex(t, f, func() { f.sweepAll(t) })
	})
	t.Run("cleanup of the tenant", func(t *testing.T) {
		f := newPolicyFixture(t)
		testTasksFromBeforeTheIndex(t, f, func() {
			if _, err := f.repo.CleanupFinished(context.Background(), countTenant, 100, f.repo.now()); err != nil {
				t.Fatal(err)
			}
		})
	})
}

func testTasksFromBeforeTheIndex(t *testing.T, f *policyFixture, removeOld func()) {
	t.Helper()
	open, pending := false, error(domain.ErrFeatureUnavailable)
	f.db.SetFinishedIndex(func() error { return pending })
	f.db.SetPolicyEnforcement(func() bool { return open })
	old := f.finishNew(t, "plain", domain.StatusCompleted, 0)
	oldFailed := f.finishNew(t, "plain", domain.StatusFailed, 0)
	half, err := f.create("plain", 0, 1) // created before, finished after
	if err != nil {
		t.Fatal(err)
	}
	open, pending = true, nil // the cluster version rises
	f.skew += 23 * time.Hour
	removeOld()
	if f.gone(t, &domain.Task{ID: oldFailed.ID}) || !stored(t, f.db, KeyTask(old.ID)) {
		t.Fatal("a task from before went early")
	}
	f.claim(t, "plain")
	finishAs(t, f.results, countWorker, countTenant, half.ID, domain.StatusCompleted)
	f.skew += 2 * time.Hour
	removeOld()
	if stored(t, f.db, KeyTask(old.ID)) || !f.gone(t, oldFailed) {
		t.Error("a task from before is still there after a day")
	}
	if f.gone(t, half) {
		t.Error("the entry of its create took a task along two hours after its end")
	}
	f.skew += 23 * time.Hour
	removeOld()
	if !f.gone(t, half) {
		t.Error("a task that finished under the index is still there after a day")
	}
}

// TestTheReaperWalksTheFinishedIndex once it is started, in a loop of its own.
func TestTheReaperWalksTheFinishedIndex(t *testing.T) {
	f := newPolicyFixture(t)
	over := plantFinished(t, f.db, "plain", countTenant, time.Now().Add(-25*time.Hour), 1)[0]
	ctx, cancel := context.WithCancel(context.Background())
	stopped := NewReaper(f.db, time.UTC, nil, ReaperOptions{TTLInterval: time.Millisecond}).Start(ctx)
	defer stopped()
	defer cancel()
	wait.Until(t, wait.DefaultTimeout, "the reaper to remove the task", func() bool { return !stored(t, f.db, KeyTask(over.ID)) })
}

// TestOnlyTasksWithADeadlineHaveATimeEntry once the finished index ends the
// retention of the others.
func TestOnlyTasksWithADeadlineHaveATimeEntry(t *testing.T) {
	f := newPolicyFixture(t)
	task := f.claimNew(t, "plain")
	if _, err := f.repo.Heartbeat(context.Background(), task.ID, countWorker, countTenant, 60); err != nil {
		t.Fatal(err)
	}
	finishAs(t, f.results, countWorker, countTenant, task.ID, domain.StatusCompleted)
	if entries := retentionEntries(t, f.db, task.ID); len(entries) != 0 {
		t.Errorf("an ordinary task has %d entries in the time index", len(entries))
	}
	db, repo, _, clock := absoluteFixture(t)
	keepFinished(db)
	enforcePolicies(db)
	absolute := enqueueAbsolute(t, repo, clock, "logs-1", "", time.Time{}, 3)
	if entries := retentionEntries(t, db, absolute.ID); len(entries) == 0 {
		t.Error("a task with a deadline has no entry in the time index")
	}
}

// TestRetentionLeavesDeadlinesAlone: a failed task with an absolute deadline
// is not removed by the retention of dead letters, however short, and goes at
// its deadline.
func TestRetentionLeavesDeadlinesAlone(t *testing.T) {
	ctx := context.Background()
	db, repo, results, clock := absoluteFixture(t)
	keepFinished(db)
	enforcePolicies(db)
	db.SetPolicyDefaults(queuetopic.Policy{MaxAttempts: 5, RetentionSeconds: 1, DLQRetentionSeconds: 1})
	task := enqueueAbsolute(t, repo, clock, "logs-failed", "", time.Time{}, 1)
	exerciseAbsoluteState(t, repo, results, task, absoluteFailedScenario)
	reaper := NewReaper(db, time.UTC, nil, ReaperOptions{})
	at := func(when time.Time) {
		t.Helper()
		clock.Store(when.UnixNano())
		reaper.now = func() time.Time { return when }
		if _, err := reaper.retentionSweep(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := reaper.ttlSweep(ctx); err != nil {
			t.Fatal(err)
		}
	}
	at(task.ExpiresAt.Add(-time.Second))
	if !stored(t, db, KeyTask(task.ID)) || len(finishedEntries(t, db)) != 1 {
		t.Fatal("a dead letter went before its deadline")
	}
	at(task.ExpiresAt.Add(time.Second))
	assertNoPayloadIndexes(t, db, task.ID)
}

// plantFinished writes finished tasks past every hook: one per second from the
// given time on, each third of them failed.
func plantFinished(t *testing.T, db *DB, cmd domain.Command, tenant string, from time.Time, count int) []*domain.Task {
	t.Helper()
	b := db.Raw().NewBatch()
	defer b.Close()
	tasks := make([]*domain.Task, count)
	for i := range tasks {
		status := domain.StatusCompleted
		if i%3 == 2 {
			status = domain.StatusFailed
		}
		task := &domain.Task{ID: fmt.Sprintf("%s-%s-%d", strings.ReplaceAll(string(cmd), "/", "."), tenant, i), Command: cmd, TenantID: tenant, Status: domain.StatusInProgress, Attempts: 1, CreatedAt: from}
		if _, err := db.stageFinish(b, task, ending{status: status, attempt: coretask.EndAttempt(task, domain.AttemptCompleted, "")}, from.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
		if err := b.Set(KeyResult(task.ID), []byte(`{}`), nil); err != nil {
			t.Fatal(err)
		}
		tasks[i] = task
	}
	if err := b.Commit(pebbledb.NoSync); err != nil {
		t.Fatal(err)
	}
	return tasks
}

// TestRetentionWalkGoesThroughEveryQueue compares what a walk leaves with what
// each queue says it keeps, also when the walk has to stop after every chunk
// and go on with the next tick.
func TestRetentionWalkGoesThroughEveryQueue(t *testing.T) {
	ctx := context.Background()
	for _, budget := range []time.Duration{retentionBudget, 0} {
		f := newPolicyFixture(t)
		f.topic(t, "short", queuetopic.Policy{RetentionSeconds: 100, DLQRetentionSeconds: 50})
		start := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
		now := start.Add(400 * time.Second)
		f.db.SetPolicyDefaults(queuetopic.Policy{MaxAttempts: 5, RetentionSeconds: 200, DLQRetentionSeconds: 300})
		keep := func(task *domain.Task) time.Duration {
			policy, err := f.db.policyFor(ctx, task.Command, task.TenantID)
			if err != nil {
				t.Fatal(err)
			}
			if task.Status == domain.StatusFailed {
				return time.Duration(policy.DLQRetentionSeconds) * time.Second
			}
			return time.Duration(policy.RetentionSeconds) * time.Second
		}
		var all []*domain.Task
		// Releases before v0.6.0 accepted names with a slash. The keys of the
		// last three lie below the prefix of the queue "short" of a tenant.
		nested := domain.Command("short/" + countTenant)
		for _, cmd := range []domain.Command{"short", "plain", "a/b", "a/done/b", "z", nested + "/a", nested + "/dlq/c", nested + "/done/c"} {
			for _, tenant := range []string{countTenant, "other", ""} {
				all = append(all, plantFinished(t, f.db, cmd, tenant, start, 400)...)
				if _, err := f.repo.Enqueue(ctx, cmd, `{}`, 0, "", 1, "", "", "", time.Time{}, tenant); err != nil {
					t.Fatal(err)
				}
			}
		}
		walk := newRetentionWalk(f.db)
		walk.pace.budget = budget
		removed, ticks := 0, 0
		for {
			res, err := walk.run(ctx, now)
			if err != nil {
				t.Fatal(err)
			}
			removed += res.done
			if ticks++; len(walk.line) == 0 {
				break
			}
			if budget > 0 || ticks > 100_000 {
				t.Fatalf("the walk did not end within %d ticks", ticks)
			}
		}
		if budget == 0 && ticks == 1 {
			t.Error("a walk without any time did not stop after its first chunk")
		}
		want := 0
		for _, task := range all {
			over := task.FinishedAt.Add(keep(task)).Before(now)
			if over {
				want++
			}
			if left := stored(t, f.db, KeyTask(task.ID)); left == over || left != stored(t, f.db, KeyResult(task.ID)) {
				t.Fatalf("budget %s: %s %s of %s/%q finished %s before the walk and is kept %s: left %v", budget, task.Status, task.ID, task.Command, task.TenantID, now.Sub(*task.FinishedAt), keep(task), left)
			}
		}
		if removed != want || want == 0 {
			t.Errorf("budget %s: the walk counts %d tasks, want %d", budget, removed, want)
		}
		checkFinishedIndex(t, f.db)
		if again, err := walk.run(ctx, now); err != nil || again.due != 0 {
			t.Errorf("budget %s: a second walk finds %+v, %v", budget, again, err)
		}
	}
}

// TestRetentionTakesOnlyTheTasksOfItsQueue: the name of an old command can even
// look like the time at which a task finished. Its keys then lie between those of
// another queue, which keeps its tasks for a shorter time.
func TestRetentionTakesOnlyTheTasksOfItsQueue(t *testing.T) {
	f := newPolicyFixture(t)
	f.topic(t, "short", queuetopic.Policy{RetentionSeconds: 60, DLQRetentionSeconds: 60})
	hourAgo := time.Now().Add(-time.Hour)
	own := plantFinished(t, f.db, "short", countTenant, hourAgo, 3)
	between := plantFinished(t, f.db, domain.Command("short/"+countTenant+segDone+string(be8(1))), "other", hourAgo, 3)
	f.sweepAll(t)
	for _, task := range own {
		if !f.gone(t, task) {
			t.Errorf("task %s is still there after its minute", task.ID)
		}
	}
	for _, task := range between {
		if !stored(t, f.db, KeyTask(task.ID)) {
			t.Errorf("a task of %q went by the retention of another queue", task.Command)
		}
	}
	checkFinishedIndex(t, f.db)
}

// TestRetentionWalkRemembersHowFarItCame: it does not look again at what it
// has passed, which can be the failed tasks of two weeks. After an hour, or
// under a new leadership, it starts over.
func TestRetentionWalkRemembersHowFarItCame(t *testing.T) {
	ctx := context.Background()
	f := newPolicyFixture(t)
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	now := start.Add(48 * time.Hour)
	run := func(want int) {
		t.Helper()
		if res, err := f.reaper.retention.run(ctx, now); err != nil || res.done != want {
			t.Fatalf("the walk removed %+v, %v; want %d", res, err, want)
		}
	}
	plantFinished(t, f.db, "plain", countTenant, start, 3) // two completed, one failed
	run(2)
	plantFinished(t, f.db, "plain", countTenant, start, 3) // behind the walk
	now = now.Add(30 * time.Second)
	run(0)
	now = now.Add(retentionRestart)
	run(2)

	repl := &logReplicator{leadershipFeed: newLeadershipFeed(t), db: f.db.Raw(), log: &replicatedLog{}}
	repl.lead(1)
	f.db.AttachReplicator(repl)
	run(0)
	plantFinished(t, f.db, "plain", countTenant, start, 3)
	run(0)
	repl.lead(2)
	run(2)
}

// lead makes the replicator lead in a term.
func (r *logReplicator) lead(term uint64) {
	r.epoch.Store(term)
	r.leading.Store(true)
}

// TestRetentionFollowsAChangeOfThePolicy in both directions.
func TestRetentionFollowsAChangeOfThePolicy(t *testing.T) {
	ctx := context.Background()
	f := newPolicyFixture(t)
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	plantFinished(t, f.db, "render", countTenant, start, 2)
	run := func(retention int, after time.Duration, want int) {
		t.Helper()
		f.topic(t, "render", queuetopic.Policy{RetentionSeconds: retention})
		if res, err := f.reaper.retention.run(ctx, start.Add(after)); err != nil || res.done != want {
			t.Fatalf("kept for %d seconds, %s later: removed %+v, %v; want %d", retention, after, res, err, want)
		}
	}
	run(3600, 30*time.Minute, 0)
	run(7200, 90*time.Minute, 0) // longer than before, in time
	run(60, 91*time.Minute, 2)   // shorter
}

// TestWhatHappensToATaskWhileRetentionLooks: the walk finds its tasks in a scan
// and removes them later. One that was requeued or deleted in between, or whose
// entry is not its own, stays as it is.
func TestWhatHappensToATaskWhileRetentionLooks(t *testing.T) {
	ctx := context.Background()
	f := newPolicyFixture(t)
	requeued := f.finishNew(t, "plain", domain.StatusFailed, 0)
	deleted := f.finishNew(t, "plain", domain.StatusFailed, 0)
	kept := f.finishNew(t, "plain", domain.StatusCompleted, 0)
	late := KeyDone("plain", countTenant, unixSeconds(*kept.FinishedAt)-5, kept.ID)
	orphan := KeyDone("plain", countTenant, 77, "nobody")
	for _, key := range [][]byte{late, orphan} {
		if err := f.db.Raw().Set(key, []byte(domain.StatusCompleted), pebbledb.NoSync); err != nil {
			t.Fatal(err)
		}
	}
	entries := [][]byte{doneKey(requeued), doneKey(deleted), late, orphan}
	if _, err := f.repo.RequeueDLQTask(ctx, requeued.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.repo.DeleteTask(ctx, deleted.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := f.db.dropOverdue(f.db.leadershipEpoch(), entries); err != nil || n != 2 {
		t.Fatalf("removed %d, %v; want the two entries of nothing", n, err)
	}
	if got := f.stored(t, requeued.ID); got.Status != domain.StatusPending {
		t.Errorf("the requeued task is %+v", got)
	}
	if got := f.stored(t, kept.ID); got.Status != domain.StatusCompleted || !stored(t, f.db, KeyResult(kept.ID)) {
		t.Errorf("a task lost something to an entry that is not its own: %+v", got)
	}
	checkFinishedIndex(t, f.db)
}

// TestCleanupOfATenantFollowsThePolicies: what the tenant asks for goes by the
// retention of each queue, up to the limit, and touches nobody else's tasks.
func TestCleanupOfATenantFollowsThePolicies(t *testing.T) {
	ctx := context.Background()
	f := newPolicyFixture(t)
	f.topic(t, "short", queuetopic.Policy{RetentionSeconds: 10, DLQRetentionSeconds: 10})
	start := time.Now().Add(-25 * time.Hour).Truncate(time.Second)
	plantFinished(t, f.db, "short", countTenant, start, 6)
	plantFinished(t, f.db, "plain", countTenant, start, 6)
	plantFinished(t, f.db, "plain", "other", start, 6)
	plantFinished(t, f.db, "plain/other/x", countTenant, start, 2) // a name from before v0.6.0
	clean := func(limit int, before time.Time, want int) {
		t.Helper()
		if n, err := f.repo.CleanupFinished(ctx, countTenant, limit, before); err != nil || n != want {
			t.Fatalf("cleanup of %d before %s removed %d, %v; want %d", limit, before, n, err, want)
		}
	}
	clean(100, start.Add(12*time.Second), 2) // the first two of "short"
	clean(3, time.Now(), 3)
	clean(100, time.Now(), 7) // one of "short", the four completed of "plain" and the two of the old command
	clean(100, time.Now(), 0)
	left := 0
	for key := range finishedEntries(t, f.db) {
		if strings.HasPrefix(key, "codeq/q/plain/other/done/") {
			left++
		}
	}
	if left != 6 {
		t.Errorf("the other tenant has %d of 6 tasks left", left)
	}
	checkFinishedIndex(t, f.db)
}

// TestFinishedQueuesAreFoundOnce, whatever they are called, and none that has
// only work.
func TestFinishedQueuesAreFoundOnce(t *testing.T) {
	t.Parallel()
	db, repo, queues := awkwardStore(t)
	name := func(cmd, tenantID string) string { return cmd + "|" + tenantID }
	want := make([]string, 0, len(queues))
	for i, q := range queues {
		if i%3 == 0 { // its failed task waits again
			if _, err := repo.RequeueDLQTask(context.Background(), q.failed); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want = append(want, name(string(q.cmd), q.tenant))
	}
	old, err := db.oldCommands()
	if err != nil {
		t.Fatal(err)
	}
	found, err := db.finishedQueues(context.Background(), old)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, len(found))
	for i, q := range found {
		got[i] = name(q.command, q.tenantID)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("found %d queues, want %d", len(got), len(want))
	}
}

// TestNamesBelow: a seek leads from one name to the next and must not pass one
// that sorts right before or behind it. The ID of a task is no name, and the
// name of a tenant can begin with it.
func TestNamesBelow(t *testing.T) {
	db := openTestDB(t)
	for _, key := range []string{
		"a/t/dlq/1", "a-b/t/dlq/1", "a.b/t/dlq/1", "a0/t/dlq/1", "b/t/dlq/1",
		"a/t-1/dlq/1", "a/t0/dlq/1", "a/t/dlq/x", "a/t/dlq/x-1/dlq/1",
	} {
		if err := db.Raw().Set([]byte(pQueue+key), nil, pebbledb.NoSync); err != nil {
			t.Fatal(err)
		}
	}
	it, err := db.Iter([]byte(pQueue), prefixUpper([]byte(pQueue)))
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	for path, want := range map[string][]string{
		"":         {"a-b", "a.b", "a", "a0", "b"},
		"a/":       {"t-1", "t", "t0"},
		"a/t/dlq/": {"x-1"},
		"c/":       nil,
	} {
		if got := namesBelow(it, path); !slices.Equal(got, want) {
			t.Errorf("below %q are %q, want %q", path, got, want)
		}
	}
}

// TestAQueueThatFailsHoldsUpNobody: a walk ends at a queue whose policy cannot
// be read, and the next one goes on behind it.
func TestAQueueThatFailsHoldsUpNobody(t *testing.T) {
	ctx := context.Background()
	f := newPolicyFixture(t)
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	f.topic(t, "broken", queuetopic.Policy{})
	plantFinished(t, f.db, "broken", countTenant, start, 1)
	plantFinished(t, f.db, "plain", countTenant, start, 1)
	policies := f.db.policyReader
	f.db.SetTopicPolicyReader(brokenTopic{TopicPolicyReader: policies, name: "broken"})
	walk := newRetentionWalk(f.db)
	run := func(want int, fails bool) {
		t.Helper()
		if res, err := walk.run(ctx, start.Add(48*time.Hour)); res.done != want || (err != nil) != fails {
			t.Fatalf("the walk removed %d, %v; want %d", res.done, err, want)
		}
	}
	run(0, true) // "broken" comes first
	run(1, false)
	f.db.SetTopicPolicyReader(policies)
	run(1, false)
}

// brokenTopic is a catalog that cannot read one of its topics.
type brokenTopic struct {
	TopicPolicyReader
	name string
}

func (b brokenTopic) Get(ctx context.Context, tenant, name string) (queuetopic.Topic, error) {
	if name == b.name {
		return queuetopic.Topic{}, errors.New("broken")
	}
	return b.TopicPolicyReader.Get(ctx, tenant, name)
}
