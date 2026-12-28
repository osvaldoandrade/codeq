package pebble

import (
	"context"
	"errors"
	"math/rand/v2"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const purgeAll = 1000

func mustPurge(t *testing.T, repo interface {
	PurgeQueue(context.Context, domain.Command, string, domain.QueueState, int) (*domain.QueuePurge, error)
}, state domain.QueueState, limit int,
) domain.QueuePurge {
	t.Helper()
	out, err := repo.PurgeQueue(context.Background(), dlqCmd, dlqTenant, state, limit)
	if err != nil {
		t.Fatalf("purge %s: %v", state, err)
	}
	return *out
}

func inAnHour() time.Time { return time.Now().Add(time.Hour) }

// requireGone checks that nothing is left of a task that a claim, a listing or
// a create could meet.
func requireGone(t *testing.T, repo *TaskRepository, id string) {
	t.Helper()
	if _, err := repo.Get(context.Background(), id); !errors.Is(err, domain.ErrTaskNotFound) {
		t.Fatalf("task %s is still there (err %v)", id, err)
	}
	if keys := indexKeys(t, repo.db, id); len(keys) != 0 || has(t, repo.db, KeyResult(id)) {
		t.Fatalf("task %s left entries %q or a result", id, keys)
	}
}

// A purge removes the tasks of the state it is asked for. The other states of
// the queue, its tasks in progress and the queues next to it keep theirs.
func TestPurgeRemovesTheTasksOfOneState(t *testing.T) {
	repo, db := newDLQRepo(t)
	results := NewResultRepository(db, time.UTC)

	inProgress := enqueueTask(t, repo, 9, time.Time{}, dlqTenant)
	if got, ok := claimOne(t, repo); !ok || got.ID != inProgress.ID {
		t.Fatalf("setup: claimed %+v", got)
	}
	done := enqueueTask(t, repo, 9, time.Time{}, dlqTenant)
	if got, ok := claimOne(t, repo); !ok || got.ID != done.ID {
		t.Fatalf("setup: claimed %+v", got)
	}
	finishAs(t, results, dlqWorker, dlqTenant, done.ID, domain.StatusCompleted)
	in := map[domain.QueueState][]*domain.Task{}
	for range 2 {
		dead := deadLetter(t, repo, dlqCmd, dlqTenant, 0)
		if err := db.Set(KeyResult(dead.ID), []byte(`{"old":true}`)); err != nil {
			t.Fatal(err)
		}
		in[domain.QueueStateDLQ] = append(in[domain.QueueStateDLQ], dead)
	}
	for _, prio := range []int{0, 4, 9} {
		in[domain.QueueStateReady] = append(in[domain.QueueStateReady], enqueueTask(t, repo, prio, time.Time{}, dlqTenant))
		in[domain.QueueStateDelayed] = append(in[domain.QueueStateDelayed], enqueueTask(t, repo, prio, inAnHour(), dlqTenant))
	}
	stay := []*domain.Task{
		inProgress, done,
		enqueueTask(t, repo, 0, time.Time{}, dlqOtherTenant),
		enqueueTask(t, repo, 0, inAnHour(), dlqOtherTenant),
		deadLetter(t, repo, domain.CmdGenerateCreative, dlqTenant, 0),
	}

	if _, err := repo.PurgeQueue(context.Background(), dlqCmd, dlqTenant, domain.QueueStateInProgress, purgeAll); !errors.Is(err, domain.ErrInvalidPurgeState) {
		t.Fatalf("purge of the tasks in progress: %v", err)
	}
	if _, err := repo.PurgeQueue(context.Background(), dlqCmd, dlqTenant, "finished", purgeAll); !errors.Is(err, domain.ErrInvalidPurgeState) {
		t.Fatalf("purge of an unknown state: %v", err)
	}
	want := domain.QueueStats{
		Command: dlqCmd, Ready: 3, Delayed: 3, InProgress: 1, DLQ: 2,
		ReadyByPriority: []domain.PriorityCount{{Priority: 9, Count: 1}, {Priority: 4, Count: 1}, {Priority: 0, Count: 1}},
	}
	if st := mustStats(t, repo); !reflect.DeepEqual(st, want) {
		t.Fatalf("setup: %+v, want %+v", st, want)
	}
	for state, counter := range map[domain.QueueState]*int64{
		domain.QueueStateReady: &want.Ready, domain.QueueStateDelayed: &want.Delayed, domain.QueueStateDLQ: &want.DLQ,
	} {
		if got := mustPurge(t, repo, state, purgeAll); got.Purged != len(in[state]) || got.Remaining {
			t.Fatalf("purge %s: %+v, want %d tasks and nothing remaining", state, got, len(in[state]))
		}
		*counter = 0
		if state == domain.QueueStateReady {
			want.ReadyByPriority = nil
		}
		if st := mustStats(t, repo); !reflect.DeepEqual(st, want) {
			t.Fatalf("after the purge of %s: %+v, want %+v", state, st, want)
		}
		for _, task := range in[state] {
			requireGone(t, repo, task.ID)
		}
		if got := mustPurge(t, repo, state, purgeAll); got.Purged != 0 || got.Remaining {
			t.Fatalf("second purge of %s: %+v", state, got)
		}
	}
	if n := delayedIn(repo, dlqCmd, dlqTenant); n != 0 {
		t.Fatalf("%d delayed tasks are still counted", n)
	}
	if got, ok := claimOne(t, repo); ok {
		t.Fatalf("claimed the purged task %+v", got)
	}
	for _, task := range stay {
		mustGet(t, repo, task.ID)
	}
	// The worker finishes the task it holds as if nothing had happened.
	finishAs(t, results, dlqWorker, dlqTenant, inProgress.ID, domain.StatusCompleted)
}

// The keys of purged tasks are free. A dead letter gave its key back when it was
// first claimed, and somebody else may hold it by now.
func TestPurgeReleasesTheDeduplicationKeys(t *testing.T) {
	repo, _ := newDLQRepo(t)
	create := func(key string, visibleAt time.Time, maxAttempts int) *domain.Task {
		t.Helper()
		task, err := repo.Enqueue(context.Background(), dlqCmd, `{}`, 0, "", maxAttempts, "", key, "", visibleAt, dlqTenant)
		if err != nil {
			t.Fatal(err)
		}
		return task
	}
	dead := create("k-dead", time.Time{}, 1)
	if _, ok := claimOne(t, repo); !ok {
		t.Fatal("setup: claim")
	}
	finishAs(t, NewResultRepository(repo.db, time.UTC), dlqWorker, dlqTenant, dead.ID, domain.StatusFailed)
	successor := create("k-dead", inAnHour(), 1)
	ready, delayed := create("k-ready", time.Time{}, 1), create("k-delayed", inAnHour(), 1)

	if got := mustPurge(t, repo, domain.QueueStateDLQ, purgeAll); got.Purged != 1 {
		t.Fatalf("purge of the dead letters: %+v", got)
	}
	if again := create("k-dead", inAnHour(), 1); again.ID != successor.ID {
		t.Fatalf("the purge of %s released the key that %s holds", dead.ID, successor.ID)
	}
	mustPurge(t, repo, domain.QueueStateReady, purgeAll)
	mustPurge(t, repo, domain.QueueStateDelayed, purgeAll)
	for key, old := range map[string]*domain.Task{"k-ready": ready, "k-delayed": delayed, "k-dead": successor} {
		if has(t, repo.db, KeyDedupe(dlqCmd, dlqTenant, key)) {
			t.Errorf("%s: the mapping is still stored", key)
		}
		if task := create(key, time.Time{}, 1); task.ID == old.ID {
			t.Errorf("%s: a create joined the purged task", key)
		}
	}
}

func TestPurgeInPagesFollowsTheListing(t *testing.T) {
	repo, _ := newDLQRepo(t)
	for _, state := range []domain.QueueState{domain.QueueStateReady, domain.QueueStateDelayed, domain.QueueStateDLQ} {
		for i := range 5 {
			switch state {
			case domain.QueueStateReady:
				enqueueTask(t, repo, i%2, time.Time{}, dlqTenant)
			case domain.QueueStateDelayed:
				enqueueTask(t, repo, 0, inAnHour().Add(-time.Duration(i)*time.Minute), dlqTenant)
			default:
				deadLetter(t, repo, dlqCmd, dlqTenant, 0)
			}
		}
		listed := func() []string {
			t.Helper()
			page, err := repo.ListTasks(context.Background(), dlqCmd, dlqTenant, state, nil, 100, "")
			if err != nil {
				t.Fatal(err)
			}
			ids := []string{}
			for _, task := range page.Tasks {
				ids = append(ids, task.ID)
			}
			return ids
		}
		if got := mustPurge(t, repo, state, 0); got.Purged != 0 || !got.Remaining {
			t.Fatalf("%s: limit 0 answered %+v, want a report only", state, got)
		}
		order := listed()
		for call, want := range []domain.QueuePurge{{Purged: 2, Remaining: true}, {Purged: 2, Remaining: true}, {Purged: 1}} {
			if got := mustPurge(t, repo, state, 2); got != want {
				t.Fatalf("%s, call %d: %+v, want %+v", state, call, got, want)
			}
			order = order[want.Purged:]
			if left := listed(); !slices.Equal(left, order) {
				t.Fatalf("%s, call %d: %v is left, want %v", state, call, left, order)
			}
		}
	}
}

func TestPurgeSpansCommitChunks(t *testing.T) {
	repo, db := newDLQRepo(t)
	const n = 2*purgeChunk + 6
	for range n {
		deadLetter(t, repo, dlqCmd, dlqTenant, 0)
	}
	for i := range n {
		enqueueTask(t, repo, i%3, time.Time{}, dlqTenant)
	}
	commits := 0
	db.onWrite = func() { commits++ }
	if got := mustPurge(t, repo, domain.QueueStateDLQ, purgeAll); got.Purged != n || got.Remaining || commits != 3 {
		t.Fatalf("purged %+v in %d commits, want %d dead letters in 3", got, commits, n)
	}
	commits = 0
	// 45, 45 and 44 tasks per priority: one commit each.
	if got := mustPurge(t, repo, domain.QueueStateReady, purgeAll); got.Purged != n || got.Remaining || commits != 3 {
		t.Fatalf("purged %+v in %d commits, want %d ready tasks in 3", got, commits, n)
	}
	if mustPurge(t, repo, domain.QueueStateReady, purgeAll); commits != 3 {
		t.Fatal("a purge of nothing was replicated")
	}
}

func TestPurgeSkipsTasksInHand(t *testing.T) {
	repo, _ := newDLQRepo(t)
	for state, create := range map[domain.QueueState]func() *domain.Task{
		domain.QueueStateReady:   func() *domain.Task { return enqueueTask(t, repo, 0, time.Time{}, dlqTenant) },
		domain.QueueStateDelayed: func() *domain.Task { return enqueueTask(t, repo, 0, inAnHour(), dlqTenant) },
		domain.QueueStateDLQ:     func() *domain.Task { return deadLetter(t, repo, dlqCmd, dlqTenant, 0) },
	} {
		inHand, free := create(), create()
		if !repo.tryReserve(inHand.ID) {
			t.Fatal("setup: reserve")
		}
		if got := mustPurge(t, repo, state, purgeAll); got.Purged != 1 || !got.Remaining {
			t.Fatalf("%s: %+v, want one task and more remaining", state, got)
		}
		requireGone(t, repo, free.ID)
		mustGet(t, repo, inHand.ID)
		repo.release(inHand.ID)
		if got := mustPurge(t, repo, state, purgeAll); got.Purged != 1 || got.Remaining {
			t.Fatalf("%s after the release: %+v", state, got)
		}
		requireGone(t, repo, inHand.ID)
	}
}

// Between the look for entries and the lock of a task, a worker can take the task
// and give it back. The entry that was found is gone then, and the task waits at
// a later one, which another look has to come to.
func TestPurgeLeavesATaskThatHasMovedOn(t *testing.T) {
	repo, db := newDLQRepo(t)
	task := enqueueTask(t, repo, 0, time.Time{}, dlqTenant)
	p := &purge{TaskRepository: repo, cmd: dlqCmd, tenantID: dlqTenant, entries: db.entriesOf(dlqCmd, dlqTenant, domain.QueueStateReady), left: purgeAll}
	lower, upper := p.entries.bounds()
	found, err := p.entries.keysAfter(keyRange{lower, upper}, nil, purgeAll)
	if err != nil || len(found) != 1 {
		t.Fatalf("setup: %d entries, %v", len(found), err)
	}
	if got, ok := claimOne(t, repo); !ok || got.ID != task.ID {
		t.Fatalf("setup: claimed %+v", got)
	}
	if _, err := repo.Defer(context.Background(), task.ID, dlqWorker, dlqTenant, coretask.Deferral{}, coretask.Limits{MaxAttempts: 3}); err != nil {
		t.Fatal(err)
	}

	if err := p.remove(found, repo.reserveFree(found)); err != nil {
		t.Fatal(err)
	}
	repo.release(task.ID)
	if p.purged != 0 || p.left != purgeAll {
		t.Fatalf("purged %d and %d of %d left, want nothing done", p.purged, p.left, purgeAll)
	}
	if st := mustStats(t, repo); st.Ready != 1 {
		t.Fatalf("the queue holds %+v, want the task that came back", st)
	}
	if got, ok := claimOne(t, repo); !ok || got.ID != task.ID {
		t.Fatalf("claimed %+v (%t), want the task that came back", got, ok)
	}
}

// A purge holds the stripe of a task from the look at it to the commit, as every
// change of a task does (ADR 0028). Another change that comes in between waits
// and finds the task gone.
func TestPurgeHoldsTheStripesOfItsTasks(t *testing.T) {
	repo, db := newDLQRepo(t)
	task := enqueueTask(t, repo, 0, time.Time{}, dlqTenant)
	found := true
	purgeErr, otherErr := interleave(db, func() error {
		_, err := repo.PurgeQueue(context.Background(), dlqCmd, dlqTenant, domain.QueueStateReady, purgeAll)
		return err
	}, func() (err error) {
		stripe := db.lockTask(task.ID)
		defer stripe.Unlock()
		found, err = db.Has(KeyTask(task.ID))
		return err
	})
	if purgeErr != nil || otherErr != nil {
		t.Fatal(purgeErr, otherErr)
	}
	if found {
		t.Fatal("another change had the stripe of the task between the look of the purge and its commit")
	}
}

// The delayed move and a purge work through the same entries. The purge has the
// delayed tasks of the queue, which keeps the move out, until it has committed.
func TestPurgeKeepsTheDelayedMoveOut(t *testing.T) {
	repo, db := newDLQRepo(t)
	enqueueTask(t, repo, 0, inAnHour(), dlqTenant)
	taken := func() bool {
		free, ok := repo.takeDelayed(dlqCmd, dlqTenant)
		if ok {
			free()
		}
		return !ok
	}
	var atCommit []bool
	db.onWrite = func() { atCommit = append(atCommit, taken()) }
	got := mustPurge(t, repo, domain.QueueStateDelayed, purgeAll)
	db.onWrite = nil
	if got.Purged != 1 || !slices.Equal(atCommit, []bool{true}) {
		t.Fatalf("%+v with the delayed tasks taken: %v when it committed, want one task and one commit with them taken", got, atCommit)
	}
	if taken() {
		t.Fatal("the delayed tasks are still taken after the purge")
	}
}

// An entry whose task is gone or is somewhere else goes and does not count, so
// that a loop over the calls ends. The task it names is left alone.
func TestPurgeDropsLeftovers(t *testing.T) {
	ctx := context.Background()
	for _, state := range []domain.QueueState{domain.QueueStateReady, domain.QueueStateDelayed, domain.QueueStateDLQ} {
		t.Run(string(state), func(t *testing.T) {
			repo, db := newDLQRepo(t)
			entry := func(id string) []byte {
				switch state {
				case domain.QueueStateReady:
					return KeyPending(dlqCmd, dlqTenant, 0, db.NextSeq(), id)
				case domain.QueueStateDelayed:
					return KeyDelayed(dlqCmd, dlqTenant, unixSeconds(time.Now()), id)
				default:
					return KeyDLQ(dlqCmd, dlqTenant, id)
				}
			}
			held := enqueueTask(t, repo, 0, time.Time{}, dlqTenant)
			if _, ok := claimOne(t, repo); !ok {
				t.Fatal("setup: claim")
			}
			others := map[string]*domain.Task{
				"in progress":           held,
				"of another tenant":     enqueueTask(t, repo, 0, time.Time{}, dlqOtherTenant),
				"dead, of another tent": deadLetter(t, repo, dlqCmd, dlqOtherTenant+"-2", 0),
			}
			switch state {
			case domain.QueueStateReady:
				others["delayed"] = enqueueTask(t, repo, 0, inAnHour(), dlqTenant)
			case domain.QueueStateDelayed:
				others["ready"] = enqueueTask(t, repo, 0, time.Time{}, dlqTenant)
			default:
				others["ready"] = enqueueTask(t, repo, 0, time.Time{}, dlqTenant)
			}
			before := map[string][]string{}
			for name, task := range others {
				before[name] = indexKeys(t, db, task.ID)
			}
			if err := db.Set(KeyTask("garbage"), []byte("not a task")); err != nil {
				t.Fatal(err)
			}
			leftovers := 0
			for _, id := range []string{"no-body", "garbage"} {
				if err := db.Set(entry(id), nil); err != nil {
					t.Fatal(err)
				}
				leftovers++
			}
			for _, task := range others {
				if err := db.Set(entry(task.ID), nil); err != nil {
					t.Fatal(err)
				}
				leftovers++
			}

			// A leftover is work too: a call removes no more entries than its limit.
			if got := mustPurge(t, repo, state, leftovers-1); got.Purged != 0 || !got.Remaining {
				t.Fatalf("first call: %+v, want no task and one more entry", got)
			}
			if got := mustPurge(t, repo, state, leftovers-1); got.Purged != 0 || got.Remaining {
				t.Fatalf("second call: %+v, want no task and nothing remaining", got)
			}
			for name, task := range others {
				if got := indexKeys(t, db, task.ID); !slices.Equal(got, before[name]) {
					t.Errorf("the task that is %s has the entries %q, want %q", name, got, before[name])
				}
				if got, err := repo.Get(ctx, task.ID); err != nil || got.Status != mustDecode(t, db, task.ID).Status {
					t.Errorf("the task that is %s: %+v, %v", name, got, err)
				}
			}
			if n := delayedIn(repo, dlqCmd, dlqTenant); n != mustStats(t, repo).Delayed {
				t.Errorf("%d delayed entries are counted and %d stored", n, mustStats(t, repo).Delayed)
			}
		})
	}
}

func mustDecode(t *testing.T, db *DB, id string) *domain.Task {
	t.Helper()
	body, err := db.Get(KeyTask(id))
	if err != nil {
		t.Fatal(err)
	}
	task, ok := decodeTask(body)
	if !ok {
		t.Fatalf("task %s does not decode", id)
	}
	return task
}

// TestPurgeTakesOnlyItsOwnEntries: the entries of an old command with a slash
// lie below the prefix of other queues. To purge those leaves them where they
// are, whatever the commands and the tenants are called.
func TestPurgeTakesOnlyItsOwnEntries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, repo, queues := awkwardStore(t)
	purged := func(i int) bool { return i%2 == 0 }
	for i, q := range queues {
		if !purged(i) {
			continue
		}
		for _, state := range []domain.QueueState{domain.QueueStateReady, domain.QueueStateDelayed, domain.QueueStateDLQ} {
			if got, err := repo.PurgeQueue(ctx, q.cmd, q.tenant, state, 10); err != nil || *got != (domain.QueuePurge{Purged: 1}) {
				t.Fatalf("purge of %s of %q of %q: %+v, %v; want its one task and none remaining", state, q.cmd, q.tenant, got, err)
			}
		}
	}
	for i, q := range queues {
		for state, id := range map[domain.QueueState]string{
			domain.QueueStateReady: q.ready, domain.QueueStateDelayed: q.later, domain.QueueStateInProgress: q.leased, domain.QueueStateDLQ: q.failed,
		} {
			want := []string{id}
			if purged(i) && state != domain.QueueStateInProgress {
				want = nil
			}
			page, err := repo.ListTasks(ctx, q.cmd, q.tenant, state, nil, 10, "")
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, task := range page.Tasks {
				got = append(got, task.ID)
			}
			if !slices.Equal(got, want) {
				t.Errorf("%q of %q, purged %t: %s holds %v, want %v", q.cmd, q.tenant, purged(i), state, got, want)
			}
		}
		if _, err := repo.Get(ctx, q.leased); err != nil {
			t.Errorf("%q of %q: the task in progress: %v", q.cmd, q.tenant, err)
		}
	}
}

// Releases before v0.6.0 could leave a task with two entries. It is one task.
func TestPurgeCountsATaskWithTwoEntriesOnce(t *testing.T) {
	repo, db := newDLQRepo(t)
	delayed := enqueueTask(t, repo, 0, inAnHour(), dlqTenant)
	if err := db.Set(KeyDelayed(dlqCmd, dlqTenant, unixSeconds(time.Now()), delayed.ID), nil); err != nil {
		t.Fatal(err)
	}
	if got := mustPurge(t, repo, domain.QueueStateDelayed, purgeAll); got.Purged != 1 || got.Remaining {
		t.Fatalf("purged %+v", got)
	}
	requireGone(t, repo, delayed.ID)
	if n := delayedIn(repo, dlqCmd, dlqTenant); n != 0 {
		t.Fatalf("%d delayed entries are counted and none is stored", n)
	}
}

// ---------------- claims after a purge ----------------

// The ID of a purged task is free. A task that is created under it is another
// task: it is delivered once, to a worker of its own command, and leaves nothing
// in the ready index.
func TestIDsOfPurgedTasksCanBeUsedAgain(t *testing.T) {
	const otherCmd = domain.CmdGenerateCreative
	ctx := context.Background()
	type place struct {
		cmd  domain.Command
		prio int
	}
	before := place{dlqCmd, 3}
	again := map[string]place{
		"in-the-same-place":   before,
		"at-another-priority": {dlqCmd, 7},
		"in-another-queue":    {otherCmd, 3},
	}
	for name, tc := range map[string]struct {
		batch bool // the workers claim in batches
		early bool // the tasks are created while the purge still has the old ones in hand
	}{
		"claim":                         {},
		"batch claim":                   {batch: true},
		"created before the purge ends": {early: true},
	} {
		t.Run(name, func(t *testing.T) {
			db := openTestDB(t)
			replicator := &applyingReplicator{ambiguousAbsoluteReplicator: &ambiguousAbsoluteReplicator{db: db.Raw()}}
			db.AttachReplicator(replicator)
			repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
			create := func(id string, at place) {
				if _, _, err := repo.EnqueueNamed(ctx, id, at.cmd, `{}`, at.prio, "", 3, time.Time{}, dlqTenant); err != nil {
					t.Errorf("create %s: %v", id, err)
				}
			}
			createAgain := func() {
				replicator.applied = nil
				for id, at := range again {
					create(id, at)
				}
			}
			for id := range again {
				create(id, before)
			}
			if tc.early {
				replicator.applied = createAgain
			}
			// With room for more it would go on and purge the new ones too.
			if got := mustPurge(t, repo, domain.QueueStateReady, len(again)); got.Purged != len(again) || got.Remaining != tc.early {
				t.Fatalf("purge: %+v", got)
			}
			if !tc.early {
				createAgain()
			}

			delivered := map[string][]place{}
			for range 2 * len(again) { // a claim may meet only what the purge left
				for _, cmd := range []domain.Command{dlqCmd, otherCmd} {
					for _, task := range claimSome(t, repo, cmd, tc.batch) {
						delivered[task.ID] = append(delivered[task.ID], place{cmd, task.Priority})
					}
				}
			}
			for id, want := range again {
				if !slices.Equal(delivered[id], []place{want}) {
					t.Errorf("%s was delivered at %v, want once at %v", id, delivered[id], want)
				}
				if kinds := indexKeys(t, db, id); len(kinds) != 1 {
					t.Errorf("%s has the entries %q, want the one in progress", id, kinds)
				}
			}
		})
	}
}

// A claim goes past what a purge leaves in memory and does not count it: the
// first one gets a task that was created since, however many were purged.
func TestFirstClaimAfterAPurgeGetsTheNewTask(t *testing.T) {
	for name, batch := range map[string]bool{"claim": false, "batch claim": true} {
		t.Run(name, func(t *testing.T) {
			repo, _ := newDLQRepo(t)
			const n = 2 * claimInspects
			for range n {
				enqueueTask(t, repo, 0, time.Time{}, dlqTenant)
			}
			if got := mustPurge(t, repo, domain.QueueStateReady, purgeAll); got.Purged != n || got.Remaining {
				t.Fatalf("purge: %+v", got)
			}
			created := enqueueTask(t, repo, 0, time.Time{}, dlqTenant)
			if got := claimSome(t, repo, dlqCmd, batch); len(got) != 1 || got[0].ID != created.ID {
				t.Fatalf("the first claim after the purge got %+v, want %s", got, created.ID)
			}
		})
	}
}

// claimInspects is the number of hints a claim of claimSome may look at. It is
// more than the tasks a batch claim asks for.
const claimInspects = 50

func claimSome(t *testing.T, repo *TaskRepository, cmd domain.Command, batch bool) []*domain.Task {
	t.Helper()
	commands := []domain.Command{cmd}
	if batch {
		tasks, err := repo.ClaimMany(context.Background(), dlqWorker, commands, 60, 10, claimInspects, 3, dlqTenant)
		if err != nil {
			t.Fatal(err)
		}
		return tasks
	}
	task, ok, err := repo.Claim(context.Background(), dlqWorker, commands, 60, claimInspects, 3, dlqTenant)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		return nil
	}
	return []*domain.Task{task}
}

// ---------------- failures ----------------

func TestFailedPurgeLeavesEveryTaskClaimable(t *testing.T) {
	db := openTestDB(t)
	repl := &switchReplicator{db: db.Raw()}
	db.AttachReplicator(repl)
	repo := NewTaskRepository(db, time.UTC, "fixed", 1, 5)
	want := map[string]bool{}
	for range 3 {
		want[enqueueTask(t, repo, 0, time.Time{}, dlqTenant).ID] = true
	}
	delayed := enqueueTask(t, repo, 0, inAnHour(), dlqTenant)
	repl.fail.Store(true)
	for _, state := range []domain.QueueState{domain.QueueStateReady, domain.QueueStateDelayed} {
		if out, err := repo.PurgeQueue(context.Background(), dlqCmd, dlqTenant, state, purgeAll); err == nil {
			t.Fatalf("purge of %s with replication failing: %+v", state, out)
		}
	}
	repl.fail.Store(false)
	mustGet(t, repo, delayed.ID)
	if n := delayedIn(repo, dlqCmd, dlqTenant); n != 1 {
		t.Fatalf("%d delayed tasks are counted, want 1", n)
	}
	for range 3 {
		got, ok := claimOne(t, repo)
		if !ok || !want[got.ID] {
			t.Fatalf("claim after the failed purge: %+v ok=%v", got, ok)
		}
		delete(want, got.ID)
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := repo.PurgeQueue(canceled, dlqCmd, dlqTenant, domain.QueueStateDelayed, purgeAll); !errors.Is(err, context.Canceled) {
		t.Fatalf("purge for a caller that left: %v", err)
	}
	db.AttachReplicator(followerReplicator{})
	if _, err := repo.PurgeQueue(context.Background(), dlqCmd, dlqTenant, domain.QueueStateDelayed, purgeAll); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("purge on a follower: %v", err)
	}
}

// ---------------- races ----------------

// Tasks are created, delayed, claimed, given back, cancelled and purged at once.
// Each ends either delivered, cancelled or purged, and at the end the entries and
// the counter of the delayed tasks agree with that.
func TestPurgeRacingEverythingElse(t *testing.T) {
	ctx := context.Background()
	repo, db := newDLQRepo(t)
	repo.reconcile.interval = 0
	const n = 600
	var created, taken, purged, cancelled atomic.Int64
	var delivered sync.Map
	stop := make(chan struct{})
	running := func() bool {
		select {
		case <-stop:
			return false
		default:
			return true
		}
	}
	var producing, consuming sync.WaitGroup
	for range 3 {
		producing.Go(func() {
			for range n / 3 {
				visibleAt := time.Time{}
				if rand.IntN(3) == 0 {
					visibleAt = time.Now().Add(rand.N(1200 * time.Millisecond))
				}
				task, err := repo.Enqueue(ctx, dlqCmd, `{}`, rand.IntN(10), "", 100, "", "", "", visibleAt, dlqTenant)
				if err != nil {
					t.Errorf("enqueue: %v", err)
					return
				}
				created.Add(1)
				if rand.IntN(3) != 0 {
					continue
				}
				switch out, err := repo.CancelTask(ctx, cancelOf(task, "")); {
				case errors.Is(err, domain.ErrTaskNotFound): // it is purged
				case err != nil:
					t.Errorf("cancel: %v", err)
					return
				case out.Ended:
					cancelled.Add(1)
				}
			}
		})
	}
	for range 3 {
		consuming.Go(func() {
			for running() {
				task, ok, err := repo.Claim(ctx, dlqWorker, []domain.Command{dlqCmd}, 600, 50, 100, dlqTenant)
				switch {
				case err != nil:
					t.Errorf("claim: %v", err)
					return
				case !ok:
				case rand.IntN(2) == 0:
					nack := coretask.Nack{DelaySeconds: rand.IntN(2)}
					returned, err := repo.Nack(ctx, task.ID, dlqWorker, dlqTenant, nack, coretask.Limits{MaxAttempts: 100})
					if err != nil {
						t.Errorf("nack: %v", err)
						return
					}
					if returned.Cancelled {
						cancelled.Add(1)
					}
				default:
					delivered.Store(task.ID, true)
					taken.Add(1)
				}
			}
		})
	}
	for _, state := range []domain.QueueState{domain.QueueStateReady, domain.QueueStateDelayed} {
		consuming.Go(func() {
			for running() {
				out, err := repo.PurgeQueue(ctx, dlqCmd, dlqTenant, state, 1+rand.IntN(3))
				if err != nil {
					t.Errorf("purge: %v", err)
					return
				}
				purged.Add(int64(out.Purged))
				time.Sleep(rand.N(2 * time.Millisecond)) // leave something to the claims
			}
		})
	}
	producing.Wait()
	// An empty queue is not the end: a consumer may be about to give a task back.
	for deadline := time.Now().Add(20 * time.Second); taken.Load()+purged.Load()+cancelled.Load() < created.Load(); {
		if time.Now().After(deadline) {
			t.Errorf("the queue does not drain: %+v", mustStats(t, repo))
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(stop)
	consuming.Wait()

	kept := int64(0)
	delivered.Range(func(id, _ any) bool {
		kept++
		if task := mustGet(t, repo, id.(string)); task.Status != domain.StatusInProgress || len(indexKeys(t, db, task.ID)) != 1 {
			t.Errorf("the delivered task %+v has the entries %q", task, indexKeys(t, db, task.ID))
		}
		return true
	})
	if kept+purged.Load()+cancelled.Load() != created.Load() {
		t.Errorf("%d tasks were delivered, %d purged and %d cancelled, of %d", kept, purged.Load(), cancelled.Load(), created.Load())
	}
	if st := mustStats(t, repo); st.InProgress != kept || st.Ready != 0 || st.Delayed != 0 {
		t.Errorf("counters %+v, want %d in progress", st, kept)
	}
	if f, n := repo.DispatchFootprint(), delayedIn(repo, dlqCmd, dlqTenant); f.InFlight != 0 || n != 0 {
		t.Errorf("left in memory: %+v, %d delayed", f, n)
	}
}

// ---------------- tasks with an absolute deadline ----------------

// A purged task with a deadline leaves its identity to the sweep, as a deleted
// one does. A task past its deadline does not exist for anybody but the sweep,
// which keeps the accounts, so it does not count and its body stays.
func TestPurgeOfTasksWithADeadline(t *testing.T) {
	_, repo, _, clock := absoluteFixture(t)
	create := func(id string, in time.Duration) {
		t.Helper()
		ctx := domain.WithTaskExpiry(context.Background(), time.Unix(0, clock.Load()).Add(in))
		if _, err := repo.Enqueue(ctx, absoluteTestTopic, `{}`, 0, "", 5, "", "", id, time.Time{}, "tenant-a"); err != nil {
			t.Fatal(err)
		}
	}
	create("expires-soon", time.Minute)
	create("lives", 10*time.Minute)
	clock.Add(int64(2 * time.Minute))
	got, err := repo.PurgeQueue(context.Background(), absoluteTestTopic, "tenant-a", domain.QueueStateReady, purgeAll)
	if err != nil || got.Purged != 1 || got.Remaining {
		t.Fatalf("purge %+v, %v; want the one live task", got, err)
	}
	if has(t, repo.db, KeyTask("lives")) || !has(t, repo.db, KeyTask("expires-soon")) {
		t.Fatal("want the live task gone and the expired one left to the sweep")
	}
	if _, err := repo.db.sweepAbsolute(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"lives", "expires-soon"} {
		identity, err := repo.db.readAbsoluteIdentity(id)
		if err != nil || identity == nil || identity.RetiredAt == nil || has(t, repo.db, KeyTask(id)) {
			t.Errorf("after the sweep: identity %+v of %s, err=%v, body stored=%v", identity, id, err, has(t, repo.db, KeyTask(id)))
		}
	}
}

// ---------------- sharded ----------------

func TestShardedPurgeWalksEveryShard(t *testing.T) {
	sharded, shards := newShardedDLQRepo(t, 3)
	const n = 30
	for range n {
		enqueueTask(t, sharded, 0, time.Time{}, dlqTenant)
	}
	got := 0
	for calls := 0; ; calls++ {
		if calls > n {
			t.Fatal("the purge never emptied the shards")
		}
		res := mustPurge(t, sharded, domain.QueueStateReady, 4)
		if res.Purged > 4 {
			t.Fatalf("one call purged %d tasks", res.Purged)
		}
		got += res.Purged
		if !res.Remaining {
			break
		}
	}
	if got != n {
		t.Fatalf("purged %d of %d", got, n)
	}
	for i, shard := range shards {
		if st := mustStats(t, shard); st.Ready != 0 {
			t.Fatalf("shard %d: %+v", i, st)
		}
	}
	if _, err := sharded.PurgeQueue(context.Background(), dlqCmd, dlqTenant, "finished", 4); !errors.Is(err, domain.ErrInvalidPurgeState) {
		t.Fatalf("purge of an unknown state: %v", err)
	}
	if _, err := sharded.PurgeQueue(context.Background(), dlqCmd, dlqTenant, domain.QueueStateInProgress, 4); !errors.Is(err, domain.ErrInvalidPurgeState) {
		t.Fatalf("purge of the tasks in progress: %v", err)
	}
}

func TestShardedPurgeDefersShardsLedElsewhere(t *testing.T) {
	ctx := context.Background()
	sharded, shards := newShardedDLQRepo(t, 2)
	perShard := map[int]int{}
	for perShard[0] == 0 || perShard[1] == 0 {
		perShard[sharded.shardOf(enqueueTask(t, sharded, 0, inAnHour(), dlqTenant).ID)]++
	}
	shards[1].db.AttachReplicator(followerReplicator{})
	if got := mustPurge(t, sharded, domain.QueueStateDelayed, purgeAll); got.Purged != perShard[0] || !got.Remaining {
		t.Fatalf("first call %+v; want %d purged and more remaining", got, perShard[0])
	}
	_, err := sharded.PurgeQueue(ctx, dlqCmd, dlqTenant, domain.QueueStateDelayed, purgeAll)
	if notLeader, ok := errors.AsType[*NotLeaderError](err); !ok || notLeader.LeaderURL != "http://leader-of-shard" {
		t.Fatalf("second call: %v; want the not-leader error of the other shard", err)
	}
	if st := mustStats(t, shards[1]); st.Delayed != int64(perShard[1]) {
		t.Fatalf("the shard led elsewhere was written: %+v", st)
	}
	// Nothing is left on the shard led elsewhere: no reason to go there.
	if got := mustPurge(t, sharded, domain.QueueStateDLQ, purgeAll); got.Purged != 0 || got.Remaining {
		t.Fatalf("purge of an empty state: %+v", got)
	}
}
