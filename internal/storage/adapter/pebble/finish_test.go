package pebble

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// TestFinishIsOneCommit: the result of a task and the end of the task are
// written together. Until the commit neither shows, and after it both do.
func TestFinishIsOneCommit(t *testing.T) {
	ctx := context.Background()
	for _, status := range []domain.TaskStatus{domain.StatusCompleted, domain.StatusFailed} {
		for _, count := range []int{1, 5} {
			t.Run(fmt.Sprintf("%s, %d tasks", status, count), func(t *testing.T) {
				f := newCountFixture(t)
				results := NewResultRepository(f.db, time.UTC)
				const cmd = domain.Command("finish-once")
				submissions := make([]coretask.Submission, count)
				for i := range submissions {
					submissions[i] = submissionBy(countWorker, countTenant, f.claimNew(t, cmd).ID, status)
				}
				expect := func(when string, finished bool) {
					t.Helper()
					want := domain.StatusInProgress
					if finished {
						want = status
					}
					for _, s := range submissions {
						if task := f.stored(t, s.Result.TaskID); task.Status != want || (task.ResultKey != "") != finished || stored(t, f.db, KeyResult(task.ID)) != finished {
							t.Fatalf("%s the task is %+v, result stored: %v", when, task, stored(t, f.db, KeyResult(task.ID)))
						}
					}
				}
				commits := 0
				f.db.onWrite = func() { commits++; expect("before the commit", false) }
				for i, finished := range results.FinishMany(ctx, submissions) {
					if finished.Err != nil || finished.Task.ID != submissions[i].Result.TaskID || finished.Task.Status != status {
						t.Fatalf("item %d: %+v", i, finished)
					}
				}
				f.db.onWrite = nil
				if commits != 1 {
					t.Fatalf("%d commits, want one", commits)
				}
				expect("after the commit", true)
				for _, s := range submissions {
					if _, held := f.db.Leases.Get(s.Result.TaskID); held {
						t.Fatalf("finished task %s still has a lease", s.Result.TaskID)
					}
					if entries := retentionEntries(t, f.db, s.Result.TaskID); len(entries) == 0 {
						t.Fatalf("finished task %s has no retention", s.Result.TaskID)
					}
				}
			})
		}
	}
}

// TestFinishThatFailsChangesNothing: neither the result nor the end of the
// task is written, and the worker still holds the task.
func TestFinishThatFailsChangesNothing(t *testing.T) {
	f := newCountFixture(t)
	results := NewResultRepository(f.db, time.UTC)
	task := f.claimNew(t, "finish-fails")
	f.db.AttachReplicator(&failingReplicator{err: domain.ErrLeaderUnavailable, leadsAfter: true})
	finished, err := results.Finish(context.Background(), submissionBy(countWorker, countTenant, task.ID, domain.StatusCompleted))
	if !errors.Is(err, domain.ErrLeaderUnavailable) || finished.Task != nil {
		t.Fatalf("finish: %+v, %v; want ErrLeaderUnavailable", finished, err)
	}
	f.db.AttachReplicator(nil)
	if got := f.stored(t, task.ID); got.Status != domain.StatusInProgress || got.WorkerID != countWorker || got.ResultKey != "" || stored(t, f.db, KeyResult(task.ID)) {
		t.Fatalf("after a finish that failed the task is %+v", got)
	}
	if _, held := f.db.Leases.Get(task.ID); !held {
		t.Fatal("a finish that failed dropped the lease")
	}
}

// TestFinishAnswersEachSubmission: what is wrong with one item is its answer
// alone, and a task named twice is finished by the first item.
func TestFinishAnswersEachSubmission(t *testing.T) {
	f := newCountFixture(t)
	results := NewResultRepository(f.db, time.UTC)
	const cmd = domain.Command("finish-each")
	held, other := f.claimNew(t, cmd), f.claimNew(t, cmd)
	waiting := f.enqueue(t, cmd, 5)
	submit := func(worker, tenant, id string) coretask.Submission {
		return submissionBy(worker, tenant, id, domain.StatusCompleted)
	}
	again := submit(countWorker, countTenant, held.ID)
	again.Result.Result = map[string]any{"second": true}
	wants := []error{nil, domain.ErrTaskNotInProgress, domain.ErrTaskNotFound, domain.ErrTaskNotFound, domain.ErrNotLeaseOwner, domain.ErrTaskNotInProgress}
	for i, finished := range results.FinishMany(context.Background(), []coretask.Submission{
		submit(countWorker, countTenant, held.ID),
		again,
		submit(countWorker, countTenant, "no-such-task"),
		submit(countWorker, "another-tenant", other.ID),
		submit("another-worker", countTenant, other.ID),
		submit(countWorker, countTenant, waiting.ID),
	}) {
		if !errors.Is(finished.Err, wants[i]) || (finished.Task != nil) != (wants[i] == nil) {
			t.Errorf("item %d: %+v, want %v", i, finished, wants[i])
		}
	}
	if rec, err := results.GetResult(context.Background(), held.ID); err != nil || rec.Result["task"] != held.ID {
		t.Fatalf("stored result %+v, %v; want the first one", rec, err)
	}
	if got := f.stored(t, other.ID); got.Status != domain.StatusInProgress {
		t.Fatalf("a refused submission changed the task: %+v", got)
	}
}

// TestFinishManyKeepsOnlyTheExpiredTaskBack: a deadline that passes between
// the read and the commit refuses the batch. The tasks next to it are finished
// all the same, or their workers would drop work that is done.
func TestFinishManyKeepsOnlyTheExpiredTaskBack(t *testing.T) {
	db, repo, results, clock := absoluteFixture(t)
	ctx := context.Background()
	expiring := enqueueAbsolute(t, repo, clock, "logs-expiring", "", time.Time{}, 100)
	if claimed, ok, err := repo.Claim(ctx, absoluteTestWorker, []domain.Command{absoluteTestTopic}, 60, 50, 3, "tenant-a"); err != nil || !ok || claimed.ID != expiring.ID {
		t.Fatalf("claim: %+v, %v, %v", claimed, ok, err)
	}
	lasting := leasedTask(t, repo, "lasting", "tenant-a")

	// The deadline passes while the batch is prepared: every read of the task
	// is before it, the check at the commit after it.
	reads := 0
	now := db.expiryNow
	db.expiryNow = func() time.Time {
		if reads++; reads > 1 {
			return expiring.ExpiresAt.Add(time.Second)
		}
		return now()
	}
	out := results.FinishMany(ctx, []coretask.Submission{
		submissionBy(absoluteTestWorker, "tenant-a", expiring.ID, domain.StatusFailed),
		submissionBy(scopeWorker, "tenant-a", lasting.ID, domain.StatusCompleted),
	})
	if !errors.Is(out[0].Err, domain.ErrTaskExpired) || out[0].Task != nil {
		t.Fatalf("task past its deadline: %+v, want ErrTaskExpired", out[0])
	}
	if out[1].Err != nil || mustGet(t, repo, lasting.ID).Status != domain.StatusCompleted {
		t.Fatalf("task without a deadline: %+v, want it completed", out[1])
	}
}

// TestFinishManyAcrossShardsLedElsewhere: a shard this node does not lead
// answers for its own tasks, with the address of its leader. The others are
// finished.
func TestFinishManyAcrossShardsLedElsewhere(t *testing.T) {
	const cmd, tasks = domain.Command("finish-shards"), 12
	taskShards, resultShards := make([]*TaskRepository, 3), make([]*ResultRepository, 3)
	for i := range taskShards {
		db := openTestDB(t)
		taskShards[i], resultShards[i] = NewTaskRepository(db, time.UTC, "fixed", 1, 5), NewResultRepository(db, time.UTC)
	}
	repo, results := mustShardedTasks(taskShards), mustShardedResults(resultShards)
	submissions := make([]coretask.Submission, tasks)
	for i := range submissions {
		submissions[i] = submissionBy(scopeWorker, countTenant, leasedTask(t, repo, cmd, countTenant).ID, domain.StatusCompleted)
	}
	elsewhere := repo.shardOf(submissions[0].Result.TaskID)
	taskShards[elsewhere].db.AttachReplicator(&failingReplicator{failed: true})

	for i, finished := range results.FinishMany(context.Background(), submissions) {
		id := submissions[i].Result.TaskID
		if repo.shardOf(id) != elsewhere {
			if finished.Err != nil || finished.Task.ID != id {
				t.Errorf("item %d: %+v, want it finished", i, finished)
			}
			continue
		}
		var hint domain.LeaderHint
		if !errors.As(finished.Err, &hint) || hint.LeaderHTTPAddr() != "http://new-leader" || finished.Task != nil {
			t.Errorf("item %d of a shard led elsewhere: %+v, want an error that names the leader", i, finished)
		}
	}
}
