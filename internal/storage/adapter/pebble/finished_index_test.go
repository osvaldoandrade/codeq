package pebble

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/storage/queuekey"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// keepFinished opens the gate of the finished index on a store.
func keepFinished(db *DB) { db.SetFinishedIndex(func() error { return nil }) }

// newFinishFixture is a change fixture whose store keeps the finished index.
func newFinishFixture(t *testing.T) *changeFixture {
	t.Helper()
	f := newChangeFixture(t)
	keepFinished(f.db)
	return f
}

// finishedEntries returns the finished index of a store: status by key.
func finishedEntries(t *testing.T, db *DB) map[string]string {
	t.Helper()
	got := map[string]string{}
	for key, value := range storeContents(t, db) {
		if entry, ok := db.entryOf([]byte(key)); ok && entry.State == queuekey.Finished {
			got[key] = value
		}
	}
	return got
}

// checkFinishedIndex holds the finished index of a store to its tasks. Every
// task with a FinishedAt has one entry, under its own time and with its own
// status, and nothing else has any.
func checkFinishedIndex(t *testing.T, db *DB) {
	t.Helper()
	want := map[string]string{}
	for key, body := range storeContents(t, db) {
		if !strings.HasPrefix(key, pTasks) {
			continue
		}
		task, decoded := decodeTask([]byte(body))
		if !decoded {
			t.Fatalf("%s does not decode", key)
		}
		if task.FinishedAt == nil {
			continue
		}
		if !task.Status.Finished() {
			t.Errorf("task %s is %s and says it finished at %s", task.ID, task.Status, task.FinishedAt)
		}
		want[string(doneKey(task))] = string(task.Status)
	}
	if got := finishedEntries(t, db); !maps.Equal(got, want) {
		t.Errorf("the finished index is %q, want %q", got, want)
	}
}

// listed returns the IDs that a listing of a queue shows, page by page.
func (f *changeFixture) listed(t *testing.T, cmd domain.Command, state domain.QueueState) []string {
	t.Helper()
	var ids []string
	for cursor, more := "", true; more; more = cursor != "" {
		page, err := f.repo.ListTasks(context.Background(), cmd, countTenant, state, nil, 2, cursor)
		if err != nil {
			t.Fatalf("list %s of %s: %v", state, cmd, err)
		}
		for _, task := range page.Tasks {
			ids = append(ids, task.ID)
		}
		cursor = page.NextCursor
	}
	return ids
}

// attemptEnd is what a test expects of an entry of the attempt log.
type attemptEnd struct {
	n       int
	outcome domain.AttemptOutcome
	message string
}

func ends(log []domain.Attempt) []attemptEnd {
	out := make([]attemptEnd, len(log))
	for i, a := range log {
		out[i] = attemptEnd{a.N, a.Outcome, a.Error}
	}
	return out
}

var finishStates = []domain.QueueState{domain.QueueStateCompleted, domain.QueueStateFailed, domain.QueueStateCancelled}

// ways are all the ways a task finishes, from the delivery in which it does.
var finishWays = []struct {
	name   string
	end    func(f *changeFixture, task changed) error
	status domain.TaskStatus
	last   attemptEnd
}{
	{"result", completeIt.run, domain.StatusCompleted, attemptEnd{1, domain.AttemptCompleted, ""}},
	{"batch of results", batchIt.run, domain.StatusCompleted, attemptEnd{1, domain.AttemptCompleted, ""}},
	{"failed result", failIt.run, domain.StatusFailed, attemptEnd{1, domain.AttemptFailed, failureText}},
	{"nack of the last delivery", func(f *changeFixture, task changed) error {
		_, err := f.repo.Nack(context.Background(), task.id, countWorker, countTenant, coretask.Nack{Reason: "boom"}, coretask.Limits{})
		return err
	}, domain.StatusFailed, attemptEnd{1, domain.AttemptNacked, "boom"}},
	{"nack that wants no retry", func(f *changeFixture, task changed) error {
		_, err := f.repo.Nack(context.Background(), task.id, countWorker, countTenant, coretask.Nack{NotRetryable: true}, coretask.Limits{})
		return err
	}, domain.StatusFailed, attemptEnd{1, domain.AttemptNacked, ""}},
	{"lease found by the reaper", func(f *changeFixture, task changed) error {
		f.expireNow(task.id)
		return sweepIt.run(f, task)
	}, domain.StatusFailed, attemptEnd{1, domain.AttemptLeaseExpired, ""}},
	{"lease found by a claim", func(f *changeFixture, task changed) error {
		f.expireNow(task.id)
		_, _, err := f.repo.Claim(context.Background(), rivalWorker, []domain.Command{task.cmd}, 60, 50, 3, countTenant)
		return err
	}, domain.StatusFailed, attemptEnd{1, domain.AttemptLeaseExpired, ""}},
}

func (f *changeFixture) expireNow(id string) { expireLeaseOf(f.t, f.db, id) }

// TestEveryEndOfATaskIsListedAndLogged: whatever ends a task writes the index
// entry, the time and the last line of the log with it, in one commit.
func TestEveryEndOfATaskIsListedAndLogged(t *testing.T) {
	for _, way := range finishWays {
		t.Run(way.name, func(t *testing.T) {
			f := newFinishFixture(t)
			const cmd = domain.Command("ends")
			created := f.enqueue(t, cmd, 1)
			claimed := f.claim(t, cmd)
			if claimed == nil || claimed.ClaimedAt == nil || !claimed.ClaimedAt.Equal(claimed.UpdatedAt) {
				t.Fatalf("the claimed task is %+v", claimed)
			}
			checkFinishedIndex(t, f.db)
			commits := countWrites(f.db)
			start := time.Now()
			if err := way.end(f, changed{id: created.ID, cmd: cmd}); err != nil {
				t.Fatal(err)
			}
			if n := commits.Load(); n != 1 {
				t.Errorf("%d commits, want one", n)
			}
			got := f.stored(t, created.ID)
			if got.Status != way.status || got.ClaimedAt != nil || got.FinishedAt == nil {
				t.Fatalf("the task is %+v", got)
			}
			if got.FinishedAt.Before(start) || got.FinishedAt.After(time.Now()) || !got.FinishedAt.Equal(got.UpdatedAt) {
				t.Errorf("the task finished at %s, between %s and now", got.FinishedAt, start)
			}
			if len(got.AttemptLog) != 1 {
				t.Fatalf("the log is %+v", got.AttemptLog)
			}
			last := got.AttemptLog[0]
			if ends(got.AttemptLog)[0] != way.last || last.WorkerID != countWorker || !last.EndedAt.Equal(*got.FinishedAt) || last.ClaimedAt == nil || !last.ClaimedAt.Equal(*claimed.ClaimedAt) {
				t.Errorf("the log ends with %+v, want %+v by %s from %s on", last, way.last, countWorker, claimed.ClaimedAt)
			}
			checkFinishedIndex(t, f.db)
			for _, state := range finishStates {
				status, _ := state.FinishedStatus()
				if ids := f.listed(t, cmd, state); (len(ids) == 1 && ids[0] == created.ID) != (status == way.status) {
					t.Errorf("state=%s lists %q", state, ids)
				}
			}
		})
	}
}

// TestTheGateOfTheFinishedIndex: while the cluster may have members of the
// release before, nothing is stored that they do not know, and finished tasks
// cannot be listed. Once the gate opens, tasks from before go on as they are.
func TestTheGateOfTheFinishedIndex(t *testing.T) {
	ctx := context.Background()
	f := newChangeFixture(t)
	missing := domain.ErrFeatureUnavailable.Withf("a node is missing")
	available := error(missing)
	f.db.SetFinishedIndex(func() error { return available })
	const cmd = domain.Command("gate")
	old := map[string]string{}
	for _, way := range finishWays {
		task := changed{id: f.enqueue(t, cmd, 1).ID, cmd: cmd}
		if claimed := f.claim(t, cmd); claimed == nil || claimed.ID != task.id {
			t.Fatalf("claim: %+v", claimed)
		}
		if err := way.end(f, task); err != nil {
			t.Fatalf("%s: %v", way.name, err)
		}
		old[task.id] = string(way.status)
	}
	retried := f.claimNew(t, cmd)
	if _, err := f.repo.Nack(ctx, retried.ID, countWorker, countTenant, coretask.Nack{}, coretask.Limits{}); err != nil {
		t.Fatal(err)
	}
	if again := f.claimMany(t, cmd); again == nil || again.ID != retried.ID {
		t.Fatalf("claim of the retry: %+v", again)
	}
	for key, value := range storeContents(t, f.db) {
		for _, field := range []string{"claimedAt", "finishedAt", "attemptLog"} {
			if strings.Contains(value, field) {
				t.Errorf("%s has the field %s: %s", key, field, value)
			}
		}
	}
	if entries := finishedEntries(t, f.db); len(entries) != 0 {
		t.Errorf("the finished index has entries: %q", entries)
	}
	for _, state := range finishStates {
		if _, err := f.repo.ListTasks(ctx, cmd, countTenant, state, nil, 10, ""); err == nil || err.Error() != missing.Error() {
			t.Errorf("state=%s: %v, want %v", state, err, missing)
		}
	}

	available = nil
	// The task that is in progress was claimed before the log was kept.
	if err := completeIt.run(f, changed{id: retried.ID, cmd: cmd}); err != nil {
		t.Fatal(err)
	}
	got := f.stored(t, retried.ID)
	if len(got.AttemptLog) != 1 || ends(got.AttemptLog)[0] != (attemptEnd{2, domain.AttemptCompleted, ""}) || got.AttemptLog[0].ClaimedAt != nil {
		t.Errorf("the log of a task from before is %+v", got.AttemptLog)
	}
	if ids := f.listed(t, cmd, domain.QueueStateCompleted); !slices.Equal(ids, []string{retried.ID}) {
		t.Errorf("listed %q; want only the task that finished since", ids)
	}
	checkFinishedIndex(t, f.db)
	// What finished before is not listed and can still be requeued, deleted
	// and retained.
	for id, status := range old {
		if status == string(domain.StatusFailed) {
			if _, err := f.repo.RequeueDLQTask(ctx, id); err != nil {
				t.Fatalf("requeue: %v", err)
			}
		}
		if err := f.repo.DeleteTask(ctx, id); err != nil {
			t.Fatalf("delete: %v", err)
		}
	}
	checkFinishedIndex(t, f.db)
}

// TestAttemptLogTellsHowEachAttemptEnded takes one task through every way a
// delivery ends without ending the task.
func TestAttemptLogTellsHowEachAttemptEnded(t *testing.T) {
	ctx := context.Background()
	f := newFinishFixture(t)
	const cmd = domain.Command("history")
	limits := coretask.Limits{}
	id := f.enqueue(t, cmd, 9).ID
	deferral := func(d coretask.Deferral) func(*domain.Task) error {
		return func(task *domain.Task) error {
			_, err := f.repo.Defer(ctx, task.ID, countWorker, countTenant, d, limits)
			return err
		}
	}
	steps := []struct {
		end  func(claimed *domain.Task) error
		want attemptEnd
	}{
		{func(task *domain.Task) error {
			_, err := f.repo.Nack(ctx, task.ID, countWorker, countTenant, coretask.Nack{Reason: "no disk"}, limits)
			return err
		}, attemptEnd{1, domain.AttemptNacked, "no disk"}},
		{deferral(coretask.Deferral{DelaySeconds: 30, Reason: "no free slot"}), attemptEnd{2, domain.AttemptDeferred, "no free slot"}},
		{deferral(coretask.Deferral{Abandoned: true}), attemptEnd{2, domain.AttemptAbandoned, ""}},
		{func(task *domain.Task) error {
			_, err := f.repo.Release(ctx, task, limits)
			return err
		}, attemptEnd{2, domain.AttemptDeferred, "UNDELIVERED"}},
		{func(task *domain.Task) error {
			f.expireNow(task.ID)
			return sweepIt.run(f, changed{id: task.ID, cmd: cmd})
		}, attemptEnd{2, domain.AttemptLeaseExpired, ""}},
		{func(task *domain.Task) error {
			f.expireNow(task.ID)
			f.claim(t, cmd) // finds the lease expired
			return nil
		}, attemptEnd{3, domain.AttemptLeaseExpired, ""}},
		{func(task *domain.Task) error { return completeIt.run(f, changed{id: task.ID, cmd: cmd}) }, attemptEnd{4, domain.AttemptCompleted, ""}},
	}
	var want []attemptEnd
	for i, step := range steps {
		f.skew += time.Hour // whatever the task waits for is over
		take := f.claim
		if i%2 == 1 {
			take = f.claimMany
		}
		claimed := take(t, cmd)
		if claimed == nil || claimed.ID != id || claimed.ClaimedAt == nil {
			t.Fatalf("delivery %d: %+v", i+1, claimed)
		}
		if claimed.AttemptLog != nil {
			t.Errorf("delivery %d carries the attempt log %+v", i+1, claimed.AttemptLog)
		}
		if got := f.stored(t, id); !slices.Equal(ends(got.AttemptLog), want) || got.ClaimedAt == nil {
			t.Fatalf("during delivery %d the log is %+v and the claim is from %v, want %+v", i+1, got.AttemptLog, got.ClaimedAt, want)
		}
		if err := step.end(claimed); err != nil {
			t.Fatalf("end of delivery %d: %v", i+1, err)
		}
		want = append(want, step.want)
		got := f.stored(t, id)
		if !slices.Equal(ends(got.AttemptLog), want) || got.ClaimedAt != nil {
			t.Fatalf("after delivery %d the log is %+v, want %+v", i+1, got.AttemptLog, want)
		}
		if last := got.AttemptLog[i]; last.WorkerID != countWorker || last.ClaimedAt == nil || !last.ClaimedAt.Equal(*claimed.ClaimedAt) || last.EndedAt.Before(*last.ClaimedAt) {
			t.Fatalf("delivery %d is logged as %+v", i+1, last)
		}
		checkFinishedIndex(t, f.db)
	}
}

// TestAttemptLogKeepsTheLastTen, also across a requeue from the dead letters,
// which starts to count again.
func TestAttemptLogKeepsTheLastTen(t *testing.T) {
	ctx := context.Background()
	f := newFinishFixture(t)
	const cmd = domain.Command("long-history")
	id := f.enqueue(t, cmd, 7).ID
	for run := range 2 {
		for n := 1; n <= 7; n++ {
			f.claim(t, cmd)
			if _, err := f.repo.Nack(ctx, id, countWorker, countTenant, coretask.Nack{Reason: fmt.Sprintf("run %d", run)}, coretask.Limits{}); err != nil {
				t.Fatal(err)
			}
		}
		if ids := f.listed(t, cmd, domain.QueueStateFailed); !slices.Equal(ids, []string{id}) {
			t.Fatalf("after run %d state=failed lists %q", run, ids)
		}
		if _, err := f.repo.RequeueDLQTask(ctx, id); err != nil {
			t.Fatal(err)
		}
		if ids := f.listed(t, cmd, domain.QueueStateFailed); len(ids) != 0 {
			t.Fatalf("a requeued task is listed as failed: %q", ids)
		}
		checkFinishedIndex(t, f.db)
	}
	got := f.stored(t, id)
	want := make([]attemptEnd, 0, coretask.AttemptLogSize)
	for _, n := range []int{5, 6, 7} {
		want = append(want, attemptEnd{n, domain.AttemptNacked, "run 0"})
	}
	for n := 1; n <= 7; n++ {
		want = append(want, attemptEnd{n, domain.AttemptNacked, "run 1"})
	}
	if !slices.Equal(ends(got.AttemptLog), want) || got.FinishedAt != nil || got.Attempts != 0 {
		t.Fatalf("after two runs of seven attempts the task is %+v, want the log %+v", got, want)
	}
}

// TestDeferralWithoutDeferralsLeftIsLogged: the delivery counts then, and the
// log still says what the worker did.
func TestDeferralWithoutDeferralsLeftIsLogged(t *testing.T) {
	ctx := context.Background()
	f := newFinishFixture(t)
	const cmd = domain.Command("no-deferrals-left")
	limits := coretask.Limits{MaxDeferrals: 1}
	id := f.enqueue(t, cmd, 1).ID
	for range 2 {
		f.claim(t, cmd)
		if _, err := f.repo.Defer(ctx, id, countWorker, countTenant, coretask.Deferral{Reason: "busy"}, limits); err != nil {
			t.Fatal(err)
		}
	}
	got := f.stored(t, id)
	want := []attemptEnd{{1, domain.AttemptDeferred, "busy"}, {1, domain.AttemptDeferred, "busy"}}
	if got.Status != domain.StatusFailed || got.Error != coretask.ReasonMaxDeferrals || !slices.Equal(ends(got.AttemptLog), want) {
		t.Fatalf("the task is %+v", got)
	}
	checkFinishedIndex(t, f.db)
}

// TestACancelledTaskIsListedAndNotDeadLettered: a task can end CANCELLED (ADR
// 0019) while a worker holds it, which ends the attempt, and while it waits,
// when there is none.
func TestACancelledTaskIsListedAndNotDeadLettered(t *testing.T) {
	ctx := context.Background()
	f := newFinishFixture(t)
	const cmd, reason = domain.Command("withdrawn"), "nobody needs it"
	logs := map[string][]attemptEnd{
		f.claimNew(t, cmd).ID:   {{1, domain.AttemptCancelled, reason}},
		f.enqueue(t, cmd, 3).ID: {},
	}
	for id, log := range logs {
		task, now := f.stored(t, id), f.repo.now()
		b := f.db.Batch()
		_, err := f.db.stageCompletion(b, task, domain.ResultRecord{TaskID: id, Status: domain.StatusCancelled, Error: reason, CompletedAt: now}, "", now)
		if err := errors.Join(err, f.db.CommitBatch(b), b.Close()); err != nil {
			t.Fatal(err)
		}
		got := f.stored(t, id)
		if got.Status != domain.StatusCancelled || got.Error != reason || got.LastKnownLocation != domain.LocationNone || got.FinishedAt == nil || got.WorkerID != "" {
			t.Errorf("the cancelled task is %+v", got)
		}
		if !slices.Equal(ends(got.AttemptLog), log) {
			t.Errorf("the log is %+v, want %+v", got.AttemptLog, log)
		}
		if _, err := f.repo.RequeueDLQTask(ctx, id); !errors.Is(err, domain.ErrTaskNotInDLQ) || stored(t, f.db, KeyDLQ(cmd, countTenant, id)) {
			t.Errorf("a cancelled task is among the dead letters: %v", err)
		}
	}
	checkFinishedIndex(t, f.db)
	for _, state := range finishStates {
		want := slices.Sorted(maps.Keys(logs))
		if state != domain.QueueStateCancelled {
			want = nil
		}
		if ids := slices.Sorted(slices.Values(f.listed(t, cmd, state))); !slices.Equal(ids, want) {
			t.Errorf("state=%s lists %q, want %q", state, ids, want)
		}
	}
	if n, err := f.repo.CleanupFinished(ctx, countTenant, 100, time.Now().Add(taskRetention+time.Hour)); err != nil || n != len(logs) {
		t.Fatalf("retention removed %d tasks, %v", n, err)
	}
	if entries := finishedEntries(t, f.db); len(entries) != 0 {
		t.Errorf("after retention the finished index is %q", entries)
	}
}

// TestPurgedDeadLettersAreNotListed: a purge that takes several commits removes
// the entries of its tasks and no other.
func TestPurgedDeadLettersAreNotListed(t *testing.T) {
	f := newFinishFixture(t)
	const cmd, dead = domain.Command("purged"), purgeChunk + 6
	for range dead {
		finishAs(t, f.results, countWorker, countTenant, f.claimNew(t, cmd).ID, domain.StatusFailed)
	}
	completed := f.claimNew(t, cmd).ID
	finishAs(t, f.results, countWorker, countTenant, completed, domain.StatusCompleted)
	commits := countWrites(f.db)
	out, err := f.repo.PurgeQueue(context.Background(), cmd, countTenant, domain.QueueStateDLQ, dead)
	if err != nil || out.Purged != dead || out.Remaining || commits.Load() != 2 {
		t.Fatalf("purged %+v in %d commits, %v; want %d tasks in 2", out, commits.Load(), err, dead)
	}
	checkFinishedIndex(t, f.db)
	if ids := f.listed(t, cmd, domain.QueueStateFailed); len(ids) != 0 {
		t.Errorf("listed %d purged tasks", len(ids))
	}
	if ids := f.listed(t, cmd, domain.QueueStateCompleted); !slices.Equal(ids, []string{completed}) {
		t.Errorf("state=completed lists %q, want %q", ids, completed)
	}
}

// TestWhatRemovesATaskRemovesItsEntry: requeue, delete, purge and every form of
// retention.
func TestWhatRemovesATaskRemovesItsEntry(t *testing.T) {
	ctx := context.Background()
	f := newFinishFixture(t)
	later := func() time.Time { return time.Now().Add(taskRetention + time.Hour) }
	removals := []struct {
		name   string
		remove func(id string, cmd domain.Command) error
		kept   bool
	}{
		{"requeue", func(id string, _ domain.Command) error { _, err := f.repo.RequeueDLQTask(ctx, id); return err }, true},
		{"requeue of the queue", func(_ string, cmd domain.Command) error {
			_, err := f.repo.RequeueDLQ(ctx, cmd, countTenant, 10)
			return err
		}, true},
		{"delete", func(id string, _ domain.Command) error { return f.repo.DeleteTask(ctx, id) }, false},
		{"purge of the queue", func(_ string, cmd domain.Command) error {
			_, err := f.repo.PurgeQueue(ctx, cmd, countTenant, domain.QueueStateDLQ, 10)
			return err
		}, false},
		{"cleanup by the tenant", func(string, domain.Command) error {
			_, err := f.repo.CleanupFinished(ctx, countTenant, 100, later())
			return err
		}, false},
		{"cleanup across tenants", func(string, domain.Command) error {
			_, err := f.repo.CleanupExpired(ctx, 100, later())
			return err
		}, false},
		{"sweep of the reaper", func(string, domain.Command) error {
			f.reaper.now = later
			defer func() { f.reaper.now = f.repo.clock }()
			_, err := f.reaper.ttlSweep(ctx)
			return err
		}, false},
	}
	for i, removal := range removals {
		cmd := domain.Command(fmt.Sprintf("remove-%d", i))
		task := f.claimNew(t, cmd)
		finishAs(t, f.results, countWorker, countTenant, task.ID, domain.StatusFailed)
		if ids := f.listed(t, cmd, domain.QueueStateFailed); !slices.Equal(ids, []string{task.ID}) {
			t.Fatalf("%s: listed %q before", removal.name, ids)
		}
		if err := removal.remove(task.ID, cmd); err != nil {
			t.Fatalf("%s: %v", removal.name, err)
		}
		if ids := f.listed(t, cmd, domain.QueueStateFailed); len(ids) != 0 || stored(t, f.db, KeyTask(task.ID)) != removal.kept {
			t.Errorf("%s: listed %q, task kept %v", removal.name, ids, !removal.kept)
		}
		checkFinishedIndex(t, f.db)
	}
}

// TestAbsoluteExpiryTakesTheFinishedEntryAlong: a failed task with an absolute
// deadline is listed until the deadline. Its purge knows the entry from the
// manifest of the task or, for a restored task without one, from the task.
func TestAbsoluteExpiryTakesTheFinishedEntryAlong(t *testing.T) {
	for _, restored := range []bool{false, true} {
		db, repo, results, clock := absoluteFixture(t)
		keepFinished(db)
		task := enqueueAbsolute(t, repo, clock, "logs-failed", "", time.Time{}, 1)
		exerciseAbsoluteState(t, repo, results, task, absoluteFailedScenario)
		page, err := repo.ListTasks(context.Background(), absoluteTestTopic, "tenant-a", domain.QueueStateFailed, nil, 10, "")
		if err != nil || len(page.Tasks) != 1 {
			t.Fatalf("restored=%v: listed %+v, %v", restored, page, err)
		}
		checkFinishedIndex(t, db)
		if restored {
			b := db.Raw().NewBatch()
			manifest := absoluteRefs(task.ID)
			if err := errors.Join(b.DeleteRange(manifest, prefixUpper(manifest), nil), b.Commit(pebbledb.Sync)); err != nil {
				t.Fatal(err)
			}
		}
		clock.Store(task.ExpiresAt.Add(time.Second).UnixNano())
		if page, err = repo.ListTasks(context.Background(), absoluteTestTopic, "tenant-a", domain.QueueStateFailed, nil, 10, ""); err != nil || len(page.Tasks) != 0 {
			t.Fatalf("restored=%v: past the deadline listed %+v, %v", restored, page, err)
		}
		if _, err := repo.CleanupExpired(context.Background(), 100, db.expiryTime()); err != nil {
			t.Fatal(err)
		}
		if entries := finishedEntries(t, db); len(entries) != 0 || stored(t, db, KeyTask(task.ID)) {
			t.Fatalf("restored=%v: after the purge the finished index is %q", restored, entries)
		}
	}
}

// TestARefusedCompletionIsLoggedOnce: a deadline that passes before the commit
// refuses the batch, and the tasks next to it are finished by a second one.
// That one starts from the tasks as they were read.
func TestARefusedCompletionIsLoggedOnce(t *testing.T) {
	db, repo, results, clock := absoluteFixture(t)
	keepFinished(db)
	ctx := context.Background()
	expiring := enqueueAbsolute(t, repo, clock, "logs-expiring", "", time.Time{}, 100)
	if claimed, ok, err := repo.Claim(ctx, absoluteTestWorker, []domain.Command{absoluteTestTopic}, 60, 50, 3, "tenant-a"); err != nil || !ok || claimed.ID != expiring.ID {
		t.Fatalf("claim: %+v, %v, %v", claimed, ok, err)
	}
	lasting := leasedTask(t, repo, "lasting", "tenant-a")
	reads, now := 0, db.expiryNow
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
	if !errors.Is(out[0].Err, domain.ErrTaskExpired) || out[1].Err != nil {
		t.Fatalf("finished: %+v", out)
	}
	got := mustGet(t, repo, lasting.ID)
	if len(got.AttemptLog) != 1 || ends(got.AttemptLog)[0] != (attemptEnd{1, domain.AttemptCompleted, ""}) || got.AttemptLog[0].WorkerID != scopeWorker || got.AttemptLog[0].ClaimedAt == nil {
		t.Fatalf("the log is %+v, want one completed attempt of %s", got.AttemptLog, scopeWorker)
	}
	if !slices.Equal(ends(out[1].Task.AttemptLog), ends(got.AttemptLog)) || out[1].Task.Status != domain.StatusCompleted {
		t.Fatalf("the answer is %+v, the task %+v", out[1].Task, got)
	}
}
