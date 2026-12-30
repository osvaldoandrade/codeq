package pebble

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	pebbledb "github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"

	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/storage/queuekey"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// walkFixture is a store in which every task is kept for a hundred seconds and every
// dead letter for two hundred, and a walk that takes one step of ten tasks in a tick.
type walkFixture struct {
	*policyFixture
	t     *testing.T
	walk  *retentionWalk
	start time.Time // when the first task finished
	now   time.Time
}

const walkStep = 10

func newWalkFixture(t *testing.T) *walkFixture {
	t.Helper()
	f := &walkFixture{policyFixture: newPolicyFixture(t), t: t, start: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	f.db.SetPolicyDefaults(queuetopic.Policy{MaxAttempts: 5, RetentionSeconds: 100, DLQRetentionSeconds: 200})
	f.now = f.start.Add(1000 * time.Second)
	f.walk = f.reaper.retention
	f.walk.chunk, f.walk.pace.budget = walkStep, 0
	return f
}

// tick is one tick of the reaper. It returns how many tasks that has removed.
func (f *walkFixture) tick() int {
	f.t.Helper()
	res, err := f.walk.run(context.Background(), f.now)
	if err != nil {
		f.t.Fatal(err)
	}
	return res.done
}

// left counts the finished tasks of a queue.
func (f *walkFixture) left(cmd domain.Command) (n int) {
	f.t.Helper()
	lower, upper := PrefixDone(cmd, countTenant)
	for key := range finishedEntries(f.t, f.db) {
		if key >= string(lower) && key < string(upper) {
			n++
		}
	}
	return n
}

// behind is what the gauge says, in seconds.
func (f *walkFixture) behind() int { return int(f.db.RetentionBehind(f.now).Seconds()) }

// TestATaskThatChangesBeforeItGoes: the walk has found two tasks whose time is over and has
// read them, and is about to lock them. Whatever becomes of one of them then, the walk sees
// it, and removes the other one. A callback that was given up goes with its task or stays
// with it.
//
// It is the first second in which they may go. So also a task that takes the ID and
// finishes at once has another entry in the index than the one before.
func TestATaskThatChangesBeforeItGoes(t *testing.T) {
	ctx := context.Background()
	const cmd, id = domain.Command("plain"), "the-task"
	create := func(f *policyFixture) error {
		_, err := f.repo.Enqueue(ctx, cmd, `{}`, 0, f.webhook, 5, "", "", id, time.Time{}, countTenant)
		return err
	}
	fail := func(f *policyFixture) error {
		if _, _, err := f.repo.Claim(ctx, countWorker, []domain.Command{cmd}, 60, 50, 5, countTenant); err != nil {
			return err
		}
		_, err := f.results.Finish(ctx, submissionBy(countWorker, countTenant, id, domain.StatusFailed))
		return errors.Join(err, giveUpIt.run(f.changeFixture, changed{id, cmd}))
	}
	remove := func(f *policyFixture) error { return f.repo.DeleteTask(ctx, id) }
	requeue := func(f *policyFixture) error {
		_, err := f.repo.RequeueDLQTask(ctx, id)
		return err
	}
	type change = func(f *policyFixture) error
	for name, tc := range map[string]struct {
		changes  []change
		want     domain.TaskStatus
		callback bool
	}{
		"it goes back to the queue":               {[]change{requeue}, domain.StatusPending, true},
		"another one has its ID":                  {[]change{remove, create}, domain.StatusPending, false},
		"another one has its ID and has finished": {[]change{remove, create, fail}, domain.StatusFailed, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPolicyFixture(t)
			f.stopTime()
			f.webhook = endingHook
			f.db.SetPolicyDefaults(queuetopic.Policy{MaxAttempts: 5, RetentionSeconds: 1, DLQRetentionSeconds: 1})
			if err := errors.Join(create(f), fail(f)); err != nil {
				t.Fatal(err)
			}
			other := f.finishNew(t, cmd, domain.StatusFailed, 0)
			if err := giveUpIt.run(f.changeFixture, changed{other.ID, cmd}); err != nil {
				t.Fatal(err)
			}
			f.skew += time.Second
			if res, err := f.reaper.retentionSweep(ctx); err != nil || res.done != 0 {
				t.Fatalf("removed %d tasks a second too early, %v", res.done, err)
			}
			f.skew += time.Second

			walkErr, changeErr := interleaveBeforeStripe(f.db, id, func() error {
				res, err := f.reaper.retentionSweep(ctx)
				if err == nil && res.done != 1 {
					t.Errorf("the walk says it has removed %d tasks, want the one that has not changed", res.done)
				}
				return err
			}, func() error {
				for _, change := range tc.changes {
					if err := change(f); err != nil {
						return err
					}
				}
				return nil
			})
			if walkErr != nil || changeErr != nil {
				t.Fatalf("walk: %v, change: %v", walkErr, changeErr)
			}
			if !stored(t, f.db, KeyTask(id)) {
				t.Fatal("the walk has removed a task that was not the one it had read")
			}
			if got := f.stored(t, id); got.Status != tc.want {
				t.Errorf("the task is %s, want %s", got.Status, tc.want)
			}
			if !f.gone(t, other) {
				t.Error("the other task is still there")
			}
			page, err := NewOutbox(f.db).List(ctx, countTenant, callback.StateFailed, 10, "")
			if err != nil {
				t.Fatal(err)
			}
			if kept := len(page.Deliveries) == 1 && page.Deliveries[0].TaskID == id; kept != tc.callback || !kept && len(page.Deliveries) != 0 {
				t.Errorf("left are the callbacks %+v, want one of the task that stays: %v", page.Deliveries, tc.callback)
			}
			checkFinishedIndex(t, f.db)
		})
	}
}

// TestTheRetentionTakesTurns: a queue with more to remove than a step takes does not hold
// up the ones behind it, nor its completed tasks its dead letters.
func TestTheRetentionTakesTurns(t *testing.T) {
	f := newWalkFixture(t)
	plantFinished(t, f.db, "first", countTenant, f.start, 300)
	plantFinished(t, f.db, "second", countTenant, f.start, 6)
	for range 3 {
		f.tick()
	}
	if n := f.left("second"); n != 0 {
		t.Errorf("%d tasks of the queue behind the long one are left after three steps", n)
	}
	failed := 0
	for key, status := range finishedEntries(t, f.db) {
		if strings.Contains(key, "/first/") && status == string(domain.StatusFailed) {
			failed++
		}
	}
	if completed := f.left("first") - failed; completed == 0 || failed == 100 {
		t.Errorf("%d completed tasks and %d dead letters are left, want fewer than all of both", completed, failed)
	}
}

// TestQueuesShareAStep: tasks of many queues go in one commit, or a shard whose tasks are
// spread over very many queues would take a step for each.
func TestQueuesShareAStep(t *testing.T) {
	f := newWalkFixture(t)
	f.walk.chunk = 100
	for i := range 20 {
		plantFinished(t, f.db, domain.Command(fmt.Sprintf("queue-%d", i)), countTenant, f.start, 3)
	}
	writes := countWrites(f.db)
	if removed := f.tick(); removed != 60 || writes.Load() != 1 {
		t.Errorf("a step removed %d tasks in %d commits, want 60 in one", removed, writes.Load())
	}
}

// TestTheRetentionGainsOnTheWorkers: the walk rests twice as long as it works, unless it
// removes fewer than two tasks for each one that finishes. So the overdue ones get fewer
// for as long as it removes more without a rest than finish.
func TestTheRetentionGainsOnTheWorkers(t *testing.T) {
	// Such steps remove 5,120 tasks a second without a rest, and a third of that with one.
	const took = 50 * time.Millisecond
	const never, sometimes, always = "never", "sometimes", "always"
	for _, tc := range []struct {
		finish int // tasks a second
		rests  string
	}{{0, always}, {840, always}, {870, sometimes}, {2560, sometimes}, {2600, never}, {5000, never}} {
		t.Run(fmt.Sprintf("%d a second", tc.finish), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				begin := time.Now()
				var finished atomic.Int64
				workers := pace{budget: time.Minute, arrived: &finished}
				steps, rests := 0, 0
				res, err := workers.walk(t.Context(), func(due int) (step, error) {
					began := time.Now()
					time.Sleep(took)
					finished.Store(int64(tc.finish) * int64(time.Since(begin)) / int64(time.Second))
					rest := restAfter(time.Since(began), retentionChunk, due)
					if steps++; rest > 0 {
						rests++
					}
					return step{removed: retentionChunk, rest: rest}, nil
				})
				if err != nil {
					t.Fatal(err)
				}
				got := sometimes
				if rests <= 1 { // nothing is due in the first step
					got = never
				} else if rests == steps {
					got = always
				}
				if got != tc.rests {
					t.Errorf("the walk rests %s, after %d of %d steps, want %s", got, rests, steps, tc.rests)
				}
				if came := finished.Load(); int64(res.done) <= came {
					t.Errorf("%d tasks went while %d finished", res.done, came)
				}
			})
		})
	}
}

// TestAStepRestsUnlessMoreIsDue: a step of the walk knows what it has removed, and every
// task that finishes counts.
func TestAStepRestsUnlessMoreIsDue(t *testing.T) {
	f := newWalkFixture(t)
	for _, status := range []domain.TaskStatus{domain.StatusCompleted, domain.StatusFailed, domain.StatusCancelled} {
		before := f.db.tasksFinished.Load()
		f.finishNew(t, "live", status, 0)
		if n := f.db.tasksFinished.Load() - before; n != 1 {
			t.Fatalf("a task that ends %s counts as %d, want 1", status, n)
		}
	}
	plantFinished(t, f.db, "old", countTenant, f.start, 200)
	f.tick()
	for due, rests := range map[int]bool{0: true, walkStep: true, walkStep + 1: false} {
		done, err := f.walk.step(t.Context(), f.now, due)
		if err != nil || done.removed != walkStep || (done.rest > 0) != rests {
			t.Errorf("a step with %d tasks due: %+v, %v", due, done, err)
		}
	}
}

// TestNothingOverdueCostsOneStep: a shard with nothing to remove is through at once.
func TestNothingOverdueCostsOneStep(t *testing.T) {
	f := newWalkFixture(t)
	f.walk.pace.budget = time.Minute
	plantFinished(t, f.db, "first", countTenant, f.now, 10)
	plantFinished(t, f.db, "second", countTenant, f.now, 10)
	writes := countWrites(f.db)
	if removed := f.tick(); removed != 0 || writes.Load() != 0 || len(f.walk.line) != 0 {
		t.Errorf("the walk removed %d tasks in %d commits and has %d parts to go", removed, writes.Load(), len(f.walk.line))
	}
}

// TestNothingGoesInAnotherLeadership: the walk has looked at the tasks, and then another
// node has led the shard for a while. It may have changed them, and this store need not
// know it yet.
func TestNothingGoesInAnotherLeadership(t *testing.T) {
	f := newWalkFixture(t)
	repl := &logReplicator{leadershipFeed: newLeadershipFeed(t), db: f.db.Raw(), log: &replicatedLog{}}
	repl.lead(1)
	f.db.AttachReplicator(repl)
	task := plantFinished(t, f.db, "plain", countTenant, f.start, 1)[0]
	removed := 0
	walkErr, _ := interleaveBeforeStripe(f.db, task.ID, func() error {
		removed = f.tick()
		return nil
	}, func() error {
		repl.lead(3)
		return nil
	})
	if walkErr != nil || removed != 0 || !stored(t, f.db, KeyTask(task.ID)) {
		t.Fatalf("the walk removed %d tasks, %v; want none in the leadership of now", removed, walkErr)
	}
	if n := f.behind(); n != 0 {
		t.Errorf("the retention is %d seconds behind before it has looked in this leadership", n)
	}
	if removed := f.tick(); removed != 1 {
		t.Errorf("the next tick removed %d tasks, want 1", removed)
	}
}

// TestAWalkEndsWithItsLeadership: what it remembers is from the leadership in which it
// began. Meanwhile another leader, whose clock is behind, may have finished tasks that
// lie before the place it has come to.
func TestAWalkEndsWithItsLeadership(t *testing.T) {
	f := newWalkFixture(t)
	f.walk.pace.budget = time.Minute
	repl := &logReplicator{leadershipFeed: newLeadershipFeed(t), db: f.db.Raw(), log: &replicatedLog{}}
	repl.lead(1)
	f.db.AttachReplicator(repl)
	plantFinished(t, f.db, "plain", countTenant, f.start, 90)
	repl.afterWrite = func() {
		repl.afterWrite = nil
		repl.lead(3)
		plantFinished(t, f.db, "plain", countTenant, f.start.Add(-time.Minute), 3)
	}
	if removed := f.tick(); removed != walkStep {
		t.Errorf("the walk removed %d tasks, want the %d of one step", removed, walkStep)
	}
	f.tick()
	if n := f.left("plain"); n != 0 {
		t.Errorf("%d tasks are left after a tick of the new leadership", n)
	}
}

// ---------- the reads ----------

// readsOfTables is a file system that lets a test watch the reads from the tables, or
// fail them.
type readsOfTables struct {
	vfs.FS
	read atomic.Pointer[func(table string) error] // runs before each of them
}

// tableOf returns the table that the last read of look was from.
func (fs *readsOfTables) tableOf(t *testing.T, look func() (bool, error)) (table string) {
	t.Helper()
	read := func(from string) error {
		table = from
		return nil
	}
	fs.read.Store(&read)
	defer fs.read.Store(nil)
	if found, err := look(); !found || err != nil || table == "" {
		t.Fatalf("a look into table %q: %v, %v", table, found, err)
	}
	return table
}

type tableFile struct {
	vfs.File
	fs   *readsOfTables
	name string
}

func (fs *readsOfTables) Open(name string, opts ...vfs.OpenOption) (vfs.File, error) {
	file, err := fs.FS.Open(name, opts...)
	if err != nil || !strings.HasSuffix(name, ".sst") {
		return file, err
	}
	return tableFile{File: file, fs: fs, name: name}, nil
}

func (f tableFile) ReadAt(p []byte, off int64) (int, error) {
	if read := f.fs.read.Load(); read != nil {
		if err := (*read)(f.name); err != nil {
			return 0, err
		}
	}
	return f.File.ReadAt(p, off)
}

// TestTheRetentionReadsBeforeItLocks: nobody waits for the disk that the tasks of the
// retention are on. It reads each of them once, before it has the stripe of any. What it
// reads under the stripes are callbacks that were given up, and it looks for those only
// when a task has a webhook. One that cannot be read stays, and so does its task.
func TestTheRetentionReadsBeforeItLocks(t *testing.T) {
	const tasks = 20
	fs := &readsOfTables{FS: vfs.NewMem()}
	db, _ := testRawDurableDB(t, fs, "store")
	db.SetPolicyDefaults(serverPolicy)
	// A task and a callback fill a block each, so that each is a read of its own. The two
	// kinds are in two tables.
	ended, given := db.Raw().NewBatch(), db.Raw().NewBatch()
	defer ended.Close()
	defer given.Close()
	start, filler := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), strings.Repeat("x", 5000)
	for i := range 2 * (tasks + 2) {
		task := &domain.Task{ID: fmt.Sprintf("task-%03d", i), Command: "silent", TenantID: countTenant, Payload: filler, Status: domain.StatusInProgress, Attempts: 1}
		if i%2 == 1 {
			task.Command = "hooked"
			failed := callback.Delivery{ID: callback.EventID(task), TaskID: task.ID, TenantID: countTenant, Webhook: filler}
			body, err := json.Marshal(failed)
			if err := errors.Join(err, given.Set(keyOutboxFailed(&failed), body, nil)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := db.stageFinish(ended, task, ending{status: domain.StatusCompleted, attempt: coretask.EndAttempt(task, domain.AttemptCompleted, "")}, start); err != nil {
			t.Fatal(err)
		}
		if i%2 == 1 {
			// The callback of this task was given up, so the store owes none for it.
			task.Webhook = endingHook
			body, err := json.Marshal(task)
			if err := errors.Join(err, ended.Set(KeyTask(task.ID), body, nil)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, b := range []*pebbledb.Batch{ended, given} {
		if err := errors.Join(b.Commit(pebbledb.Sync), db.Raw().Flush()); err != nil {
			t.Fatal(err)
		}
	}
	// With the first read the store has the index of a table.
	bodies := fs.tableOf(t, func() (bool, error) { return db.Has(KeyTask("task-000")) })
	callbacks := fs.tableOf(t, func() (bool, error) {
		it, err := db.Iter([]byte(pOutboxFailed), prefixUpper([]byte(pOutboxFailed)))
		if err != nil {
			return false, err
		}
		return it.First(), it.Close()
	})
	// others returns the entries of a queue but the first, whose task has been read.
	others := func(cmd domain.Command) [][]byte {
		part := finishedPart{queue: db.entriesOf(cmd, countTenant, queuekey.Finished)}
		over := part.overdueAt(queuetopic.Policy{RetentionSeconds: 1}, start.Add(time.Hour))
		entries, err := over.scan(100)
		if err != nil || len(entries) < 2 {
			t.Fatalf("found %d entries, %v", len(entries), err)
		}
		return entries[1:]
	}

	broken := errors.New("the disk does not answer")
	fail := func(table string) error {
		if table == callbacks {
			return broken
		}
		return nil
	}
	fs.read.Store(&fail)
	last := others("hooked")[tasks:]
	n, err := db.dropOverdue(0, last)
	fs.read.Store(nil)
	if !errors.Is(err, broken) || n != 0 || !stored(t, db, KeyTask(indexedID(last[0]))) {
		t.Errorf("a callback cannot be read, and the retention says %v and has removed %d tasks", err, n)
	}

	for cmd, looked := range map[domain.Command][]string{"silent": nil, "hooked": {callbacks}} {
		entries := others(cmd)[:tasks]
		before, under := map[string]int{}, map[string]int{}
		var mu sync.Mutex
		read := func(table string) error {
			mu.Lock()
			defer mu.Unlock()
			for _, entry := range entries {
				stripe := &db.stripes.mu[db.stripes.of(indexedID(entry))]
				if !stripe.TryLock() {
					under[table]++
					return nil
				}
				stripe.Unlock()
			}
			before[table]++
			return nil
		}
		fs.read.Store(&read)
		n, err := db.dropOverdue(0, entries)
		fs.read.Store(nil)
		if err != nil || n != tasks {
			t.Fatalf("removed %d tasks, %v", n, err)
		}
		if want := map[string]int{bodies: tasks}; !maps.Equal(before, want) || !slices.Equal(slices.Collect(maps.Keys(under)), looked) {
			t.Errorf("%s: read before the stripes is %v, want %v; read under them is %v, want only %q", cmd, before, want, under, looked)
		}
	}
	if n := outboxKeys(t, db); n != 2 {
		t.Errorf("%d callbacks are left, want those of the two tasks that stay", n)
	}
}

// TestAReadThatFailsRemovesNoTask: whichever read of the retention fails, the task and its
// callbacks stay. The next time all of them go.
func TestAReadThatFailsRemovesNoTask(t *testing.T) {
	for n, failed := int64(1), true; failed; n++ {
		f := newEndingFixture(t)
		task := inHand(endingCmd)(t, f)
		failTwice := []change{failIt, giveUpIt, requeueIt, {"claim", func(f *changeFixture, task changed) error {
			f.claim(t, task.cmd)
			return nil
		}}, failIt, giveUpIt}
		for _, next := range failTwice {
			if err := next.run(f.changeFixture, changed{task.ID, task.Command}); err != nil {
				t.Fatalf("%s: %v", next.name, err)
			}
		}
		if n := outboxKeys(t, f.db); n != 4 {
			t.Fatalf("the outbox has %d keys, want two callbacks with their events", n)
		}
		entry, before := doneKey(f.stored(t, task.ID)), storeContents(t, f.db)
		heal := failLook(n, f.db)
		_, err := f.db.dropOverdue(f.db.leadershipEpoch(), [][]byte{entry})
		if failed = heal(); failed != errors.Is(err, domain.ErrLeaderUnavailable) {
			t.Errorf("read %d: failed is %v, and the retention says %v", n, failed, err)
		}
		if after := storeContents(t, f.db); failed && !maps.Equal(after, before) {
			t.Errorf("after read %d has failed there is %q, want %q", n, slices.Sorted(maps.Keys(after)), slices.Sorted(maps.Keys(before)))
		}
		if _, err := f.db.dropOverdue(f.db.leadershipEpoch(), [][]byte{entry}); err != nil {
			t.Fatal(err)
		}
		if stored(t, f.db, KeyTask(task.ID)) || outboxKeys(t, f.db) != 0 {
			t.Errorf("after read %d has failed the task or a callback stays for good", n)
		}
	}
}

// ---------- how far it is behind ----------

// TestHowFarTheRetentionIsBehind: for as long as tasks are left whose time is over, the
// shard tells for how long the oldest one should have been gone.
func TestHowFarTheRetentionIsBehind(t *testing.T) {
	f := newWalkFixture(t)
	want := func(when string, seconds int) {
		t.Helper()
		if got := f.behind(); got != seconds {
			t.Fatalf("%s: %d seconds behind, want %d", when, got, seconds)
		}
	}
	want("before the first look", 0)
	f.tick()
	want("without a task", 0)

	// A task a second: 200 completed ones, and 100 dead letters that go later.
	plantFinished(t, f.db, "plain", countTenant, f.start, 300)
	f.tick()
	want("after the first step", 900)
	f.now = f.now.Add(time.Minute)
	want("a minute later, without another step", 960)
	last := 960
	for f.left("plain") > 0 {
		f.tick()
		if now := f.behind(); now > last {
			t.Fatalf("the walk goes on and is %d seconds behind, after %d", now, last)
		} else {
			last = now
		}
	}
	want("at the end", 0)

	// The queue keeps its tasks for longer from now on.
	f.now = f.now.Add(time.Hour)
	plantFinished(t, f.db, "plain", countTenant, f.now.Add(-150*time.Second), 30)
	f.tick()
	want("with a new task", 50)
	f.topic(t, "plain", queuetopic.Policy{RetentionSeconds: 1000, DLQRetentionSeconds: 1000})
	for range 3 {
		f.tick()
	}
	want("once nothing is over", 0)
}

// TestAnotherOneRemovesWhatIsLeft: a tenant cleans up while the walk is on its way.
func TestAnotherOneRemovesWhatIsLeft(t *testing.T) {
	f := newWalkFixture(t)
	plantFinished(t, f.db, "plain", countTenant, f.start, 90)
	f.tick()
	if f.behind() == 0 {
		t.Fatal("the walk has more to remove, and nothing says so")
	}
	if _, err := f.repo.CleanupFinished(context.Background(), countTenant, 1000, f.now); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		f.tick()
	}
	if n := f.behind(); n != 0 || f.left("plain") != 0 {
		t.Errorf("%d seconds behind, with %d tasks left", n, f.left("plain"))
	}
}

// TestAnotherOneRemovesWhatTheWalkCouldNot: the last tasks of a queue would not go, and then
// their tenant removes them. No round comes to that queue any more.
func TestAnotherOneRemovesWhatTheWalkCouldNot(t *testing.T) {
	f := newWalkFixture(t)
	plantFinished(t, f.db, "plain", countTenant, f.start, walkStep/2)
	f.db.AttachReplicator(&failingReplicator{err: fmt.Errorf("replicate: %w", domain.ErrLeaderUnavailable), leadsAfter: true})
	if _, err := f.walk.run(context.Background(), f.now); !errors.Is(err, domain.ErrLeaderUnavailable) {
		t.Fatalf("no write is possible, and the walk says %v", err)
	}
	f.db.AttachReplicator(nil)
	if n := f.behind(); n != 900 {
		t.Fatalf("%d seconds behind, want 900", n)
	}
	if _, err := f.repo.CleanupFinished(context.Background(), countTenant, 1000, f.now); err != nil {
		t.Fatal(err)
	}
	f.tick()
	if n := f.behind(); n != 0 {
		t.Errorf("%d seconds behind, with no task left", n)
	}
}

// TestAQueueThatCannotBeReadStaysBehind: what is known of it stays, round after round. The
// tasks that a step has found in the queue before it go all the same.
func TestAQueueThatCannotBeReadStaysBehind(t *testing.T) {
	f := newWalkFixture(t)
	f.topic(t, "plain", queuetopic.Policy{RetentionSeconds: 100, DLQRetentionSeconds: 200})
	plantFinished(t, f.db, "plain", countTenant, f.start, 90)
	f.tick()
	policies := f.db.policyReader
	f.db.SetTopicPolicyReader(brokenTopic{TopicPolicyReader: policies, name: "plain"})
	plantFinished(t, f.db, "before", countTenant, f.start, walkStep/2)
	for range 3 {
		if _, err := f.walk.run(context.Background(), f.now); err == nil {
			t.Fatal("the walk read a policy that nobody can read")
		}
	}
	ended, end := context.WithCancel(context.Background())
	end()
	if _, err := f.walk.run(ended, f.now); err == nil {
		t.Fatal("a round has begun without a list of the queues")
	}
	if n := f.behind(); n != 900 {
		t.Errorf("%d seconds behind, want 900", n)
	}
	if n := f.left("before"); n != 0 {
		t.Errorf("%d tasks of the queue before it are left", n)
	}
	f.db.SetTopicPolicyReader(policies)
	for f.left("plain") > 0 {
		f.tick()
	}
	if n := f.behind(); n != 0 {
		t.Errorf("%d seconds behind at the end", n)
	}
}

// TestARemovalThatFailsIsNotForgotten: the tasks that a leader could not remove still count
// as overdue, and the walk does not pass them by.
func TestARemovalThatFailsIsNotForgotten(t *testing.T) {
	f := newWalkFixture(t)
	plantFinished(t, f.db, "plain", countTenant, f.start, 90)
	f.db.AttachReplicator(&failingReplicator{err: fmt.Errorf("replicate: %w", domain.ErrLeaderUnavailable), leadsAfter: true})
	if _, err := f.walk.run(context.Background(), f.now); !errors.Is(err, domain.ErrLeaderUnavailable) {
		t.Fatalf("no write is possible, and the walk says %v", err)
	}
	f.db.AttachReplicator(nil)
	if n := f.behind(); n != 900 {
		t.Errorf("%d seconds behind, want 900", n)
	}
	for range 20 {
		f.tick()
	}
	if n := f.left("plain"); n != 0 {
		t.Errorf("%d tasks are left", n)
	}
}

// TestOnlyTheLeaderIsBehind: a node that does not lead a shard removes nothing there, and
// one that leads again has to look before it knows.
func TestOnlyTheLeaderIsBehind(t *testing.T) {
	f := newWalkFixture(t)
	repl := &logReplicator{leadershipFeed: newLeadershipFeed(t), db: f.db.Raw(), log: &replicatedLog{}}
	repl.lead(1)
	f.db.AttachReplicator(repl)
	plantFinished(t, f.db, "plain", countTenant, f.start, 90)
	f.tick()
	if n := f.behind(); n != 900 {
		t.Fatalf("the leader is %d seconds behind, want 900", n)
	}
	repl.leading.Store(false)
	if n := f.behind(); n != 0 {
		t.Errorf("a follower is %d seconds behind", n)
	}
	repl.lead(3)
	if n := f.behind(); n != 0 {
		t.Errorf("%d seconds behind before the first look of a leader", n)
	}
	f.tick()
	if n := f.behind(); n != 890 && n != 885 {
		t.Errorf("the leader of now is %d seconds behind, want what the first step left", n)
	}
}

// TestALongPartIsNotOneStep: the dead letters of weeks lie between the completed tasks of
// a day. A step that passes very many of them ends, so that the tick can.
func TestALongPartIsNotOneStep(t *testing.T) {
	f := newWalkFixture(t)
	b := f.db.Raw().NewBatch()
	defer b.Close()
	for i := range retentionScan + 100 {
		if err := b.Set(KeyDone("plain", countTenant, unixSeconds(f.now)-150, fmt.Sprintf("dead-%06d", i)), []byte(domain.StatusFailed), nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Commit(pebbledb.NoSync); err != nil {
		t.Fatal(err)
	}
	if err := f.walk.begin(t.Context(), f.now); err != nil {
		t.Fatal(err)
	}
	// It has removed nothing, so it does not rest when something is due.
	if done, err := f.walk.step(t.Context(), f.now, 1); err != nil || done.removed != 0 || done.last || done.rest != 0 {
		t.Errorf("the first step: %+v, %v", done, err)
	}
	part := finishedPart{queue: f.db.entriesOf("plain", countTenant, queuekey.Finished)}
	over := part.overdueAt(queuetopic.Policy{RetentionSeconds: 100}, f.now)
	if reached := f.walk.reached[part]; bytes.Compare(reached, over.start) <= 0 || bytes.Compare(reached, over.end) >= 0 {
		t.Errorf("the first step has come to %q, want a place between %q and %q", reached, over.start, over.end)
	}
	f.tick()
	if len(f.walk.line) != 0 || f.behind() != 0 {
		t.Errorf("%d parts to go and %d seconds behind after two steps", len(f.walk.line), f.behind())
	}
}
