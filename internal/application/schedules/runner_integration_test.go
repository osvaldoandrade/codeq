package schedules

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	"github.com/osvaldoandrade/codeq/internal/services"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// flakyAdvance fails the first Advance, as a crash or a lost leadership
// between creating a slot's task and recording the slot would.
type flakyAdvance struct {
	*pebblestore.ScheduleStore
	once sync.Once
}

func (f *flakyAdvance) Advance(ctx context.Context, id string, step schedule.Step) (schedule.Schedule, bool, error) {
	var err error
	f.once.Do(func() { err = errors.New("lost leadership") })
	if err != nil {
		return schedule.Schedule{}, false, err
	}
	return f.ScheduleStore.Advance(ctx, id, step)
}

// TestRunnerOneTaskPerSlotWithRealStorage wires the real Pebble task
// repository, scheduler service and schedule catalog, fails the first slot
// record, and checks that re-firing the slot reuses the task: the queue
// holds exactly one task for the slot.
func TestRunnerOneTaskPerSlotWithRealStorage(t *testing.T) {
	ctx := context.Background()
	db, err := pebblestore.Open(pebblestore.Options{Path: t.TempDir()})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	repo, err := pebblestore.OpenTaskRepository(db, time.UTC, "fixed", 1, 5)
	if err != nil {
		t.Fatalf("open task repository: %v", err)
	}
	scheduler := services.NewSchedulerService(repo, nil, nil, time.UTC, time.Now, 60, 50, 5, "fixed", 1, 5)
	store := &flakyAdvance{ScheduleStore: pebblestore.NewScheduleStore(db)}

	clk := &clock{t: runnerStart}
	desired, err := schedule.New("tenant-a", "sync", schedule.Spec{Cron: "* * * * *", Command: "SYNC", Payload: []byte(`{"full":true}`)}, ParseCron, clk.now())
	if err != nil {
		t.Fatalf("schedule.New: %v", err)
	}
	if _, _, err := store.Upsert(ctx, desired); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	r := NewRunner(store, scheduler, ParseCron, RunnerOptions{Now: clk.now})

	clk.t = runnerStart.Add(time.Minute + time.Second)
	r.tick(ctx) // creates the task, fails to record the slot
	r.tick(ctx) // re-fires the slot: same key, same task, slot recorded
	r.tick(ctx) // nothing due until 10:02

	stats, err := repo.QueueStats(ctx, domain.Command("SYNC"), "tenant-a")
	if err != nil || stats.Ready != 1 {
		t.Fatalf("ready = %+v, %v; want exactly one task for the slot", stats, err)
	}
	got, err := store.Get(ctx, "tenant-a", "sync")
	if err != nil || got.LastTaskID == "" || !got.NextRunAt.Equal(runnerStart.Add(2*time.Minute)) {
		t.Fatalf("schedule after replay = %+v, %v", got, err)
	}
	task, err := repo.Get(ctx, got.LastTaskID)
	if err != nil || task.Payload != `{"full":true}` || task.TenantID != "tenant-a" {
		t.Fatalf("enqueued task = %+v, %v", task, err)
	}

	clk.t = runnerStart.Add(2*time.Minute + time.Second)
	r.tick(ctx)
	if stats, _ := repo.QueueStats(ctx, domain.Command("SYNC"), "tenant-a"); stats.Ready != 2 {
		t.Fatalf("next slot: ready = %d, want 2", stats.Ready)
	}
}

// openStorage opens the catalog and the task queue of one data directory.
func openStorage(t *testing.T, dir string, now func() time.Time, prepare ...func(*pebblestore.DB)) (*pebblestore.DB, *pebblestore.ScheduleStore, *pebblestore.TaskRepository, services.SchedulerService) {
	t.Helper()
	db, err := pebblestore.Open(pebblestore.Options{Path: dir})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	for _, step := range prepare {
		step(db)
	}
	repo, err := pebblestore.OpenTaskRepository(db, time.UTC, "fixed", 1, 5)
	if err != nil {
		t.Fatalf("open task repository: %v", err)
	}
	return db, pebblestore.NewScheduleStore(db), repo, services.NewSchedulerService(repo, nil, nil, time.UTC, now, 60, 50, 5, "fixed", 1, 5)
}

func putSchedule(t *testing.T, store *pebblestore.ScheduleStore, name string, spec schedule.Spec, now time.Time) schedule.Schedule {
	t.Helper()
	desired, err := schedule.New("tenant-a", name, spec, ParseCron, now)
	if err != nil {
		t.Fatalf("schedule %s: %v", name, err)
	}
	stored, _, err := store.Upsert(context.Background(), desired)
	if err != nil {
		t.Fatalf("store %s: %v", name, err)
	}
	return stored
}

// TestRunnerGoesOnAfterAFullQueue: with the real queue at its quota a slot is
// missed. A worker that makes room does not bring it back, and the next slot
// fires.
func TestRunnerGoesOnAfterAFullQueue(t *testing.T) {
	ctx := context.Background()
	db, store, _, scheduler := openStorage(t, t.TempDir(), time.Now, func(db *pebblestore.DB) {
		db.CountWaitingIn(pebblestore.NewWaitingTasks(limits.Limits{MaxQueuedPerQueue: 1}))
	})
	t.Cleanup(func() { _ = db.Close() })
	putSchedule(t, store, "sync", schedule.Spec{Cron: "* * * * *", Command: "SYNC"}, runnerStart)
	clk := &clock{t: runnerStart}
	r := NewRunner(store, scheduler, ParseCron, RunnerOptions{Now: clk.now})
	tick := func(minute int) {
		clk.t = runnerStart.Add(time.Duration(minute) * time.Minute)
		r.tick(ctx)
	}
	claimed := func() bool {
		_, ok, err := scheduler.ClaimTask(ctx, "worker", []domain.Command{"SYNC"}, 60, 0, "tenant-a")
		if err != nil {
			t.Fatalf("claim: %v", err)
		}
		return ok
	}

	tick(1)
	tick(2)
	tick(3)
	if !claimed() {
		t.Fatal("the first slot created no task")
	}
	tick(3)
	if claimed() {
		t.Fatal("a slot that was missed has a task")
	}
	tick(4)
	if !claimed() {
		t.Fatal("the slot after the missed ones created no task")
	}
	got, err := store.Get(ctx, "tenant-a", "sync")
	const full = "missed (1 tasks wait in this queue, which may hold 1 (limits.maxQueuedPerQueue))"
	if want := "10:04 fired, 10:03 " + full + ", 10:02 " + full + ", 10:01 fired"; err != nil || history(got) != want {
		t.Fatalf("history %q, %v; want %q", history(got), err, want)
	}
}

// TestJitterSpreadsTheTasksOfASlot: many schedules share a slot and a jitter of
// a minute, and their tasks become ready all over the minute after it.
func TestJitterSpreadsTheTasksOfASlot(t *testing.T) {
	const command, schedules = domain.Command("SYNC"), 300
	// The scheduler counts the delays from here. It is ahead of the clock of the
	// queue, so no task becomes ready while the test looks.
	base := time.Now().Add(time.Hour).Truncate(time.Second)
	db, store, repo, scheduler := openStorage(t, t.TempDir(), func() time.Time { return base })
	t.Cleanup(func() { _ = db.Close() })
	for i := range schedules {
		putSchedule(t, store, fmt.Sprintf("job-%d", i), schedule.Spec{Cron: "* * * * *", Command: string(command), JitterSeconds: 60}, runnerStart)
	}
	clk := &clock{t: runnerStart.Add(time.Minute)}
	NewRunner(store, scheduler, ParseCron, RunnerOptions{Now: clk.now}).tick(context.Background())

	stats, err := repo.QueueStats(context.Background(), command, "tenant-a")
	if err != nil || stats.Ready+stats.Delayed != schedules {
		t.Fatalf("%+v, %v; want %d tasks in all", stats, err, schedules)
	}
	readyBy := func(after time.Duration) int {
		it, err := db.Iter(pebblestore.PrefixDelayedUpTo(command, "tenant-a", uint64(base.Add(after).Unix())))
		if err != nil {
			t.Fatal(err)
		}
		defer it.Close()
		n := int(stats.Ready)
		for valid := it.First(); valid; valid = it.Next() {
			n++
		}
		return n
	}
	if got := readyBy(time.Minute); got != schedules {
		t.Errorf("%d of %d tasks are ready a minute after the slot", got, schedules)
	}
	for quarter, before := 1, 0; quarter <= 4; quarter++ {
		ready := readyBy(time.Duration(quarter) * 15 * time.Second)
		if became := ready - before; became < schedules/10 {
			t.Errorf("only %d of %d tasks become ready in quarter %d of the minute", became, schedules, quarter)
		}
		before = ready
	}
}

// createdBy names the schedule of each task in the order they are created.
type createdBy struct {
	*idempotentCreator
	names []string
}

func (c *createdBy) CreateTask(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, attempts int, key, dedupe, id string, runAt time.Time, delay int, tenant string) (*domain.Task, error) {
	c.names = append(c.names, strings.Trim(payload, `"`))
	return c.idempotentCreator.CreateTask(ctx, cmd, payload, priority, webhook, attempts, key, dedupe, id, runAt, delay, tenant)
}

// TestACatchUpDoesNotHoldTheOthersBack: a schedule with many missed slots takes
// turns with the ones whose slot has just come, although its slots are older.
func TestACatchUpDoesNotHoldTheOthersBack(t *testing.T) {
	db, store, _, _ := openStorage(t, t.TempDir(), time.Now)
	t.Cleanup(func() { _ = db.Close() })
	all := &schedule.CatchUp{Policy: schedule.CatchUpAll, Max: 50}
	putSchedule(t, store, "backlog", schedule.Spec{Cron: "* * * * *", Command: "SYNC", Payload: []byte(`"backlog"`), CatchUp: all}, runnerStart)
	now := runnerStart.Add(40 * time.Minute)
	for _, name := range []string{"a", "b"} {
		putSchedule(t, store, name, schedule.Spec{Cron: "* * * * *", Command: "SYNC", Payload: []byte(`"` + name + `"`)}, now.Add(-time.Second))
	}
	creator := &createdBy{idempotentCreator: &idempotentCreator{}}
	NewRunner(store, creator, ParseCron, RunnerOptions{Now: (&clock{t: now}).now}).tick(context.Background())
	if len(creator.names) != 42 {
		t.Fatalf("%d tasks, want 40 of the backlog and one of each other schedule", len(creator.names))
	}
	if got := strings.Join(creator.names[:4], " "); got != "backlog a b backlog" {
		t.Fatalf("created for %s first; want one of each schedule before the second of the backlog", got)
	}
}

// TestCatchUpAllAcrossRestarts: the server goes down over and over, once between
// the task of a slot and its record, and still every slot has one task.
func TestCatchUpAllAcrossRestarts(t *testing.T) {
	const command = domain.Command("SYNC")
	ctx, dir := context.Background(), t.TempDir()
	clk := &clock{t: runnerStart}
	db, store, repo, scheduler := openStorage(t, dir, time.Now)
	putSchedule(t, store, "sync", schedule.Spec{Cron: "* * * * *", Command: string(command), CatchUp: &schedule.CatchUp{Policy: schedule.CatchUpAll, Max: 20}}, clk.t)
	const slots = 45
	for clk.t.Before(runnerStart.Add(slots * time.Minute)) {
		clk.t = clk.t.Add(15 * time.Minute)
		// The first tick creates the task of a slot and does not record it.
		NewRunner(&flakyAdvance{ScheduleStore: store}, scheduler, ParseCron, RunnerOptions{Now: clk.now}).tick(ctx)
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		db, store, repo, scheduler = openStorage(t, dir, time.Now)
		NewRunner(store, scheduler, ParseCron, RunnerOptions{Now: clk.now}).tick(ctx)
	}
	t.Cleanup(func() { _ = db.Close() })
	stats, err := repo.QueueStats(ctx, command, "tenant-a")
	if err != nil || stats.Ready != slots {
		t.Fatalf("%+v, %v; want one task for each of %d slots", stats, err, slots)
	}
	got, err := store.Get(ctx, "tenant-a", "sync")
	if err != nil || !got.NextRunAt.Equal(clk.t.Add(time.Minute)) || !got.LastRunAt.Equal(clk.t) || len(got.RecentRuns) != schedule.MaxRecentRuns {
		t.Fatalf("schedule after the restarts: %+v, %v", got, err)
	}
	seen := map[string]bool{}
	for i, run := range got.RecentRuns {
		if want := clk.t.Add(-time.Duration(i) * time.Minute); run.Outcome != schedule.OutcomeFired || !run.Slot.Equal(want) || seen[run.TaskID] {
			t.Errorf("entry %d of the history: %+v, want the slot %s with a task of its own", i, run, want)
		}
		seen[run.TaskID] = true
	}
}

// forgottenKeys is a store that slots fire into while everything they leave behind
// goes as soon as it can: the task because somebody deletes it, and the key because the
// server removes the keys that nobody needs (#928).
type forgottenKeys struct {
	services.SchedulerService
	t       *testing.T
	db      *pebblestore.DB
	store   *pebblestore.ScheduleStore
	repo    *pebblestore.TaskRepository
	created []string
}

func newForgottenKeys(t *testing.T) *forgottenKeys {
	t.Helper()
	f := &forgottenKeys{t: t}
	f.db, f.store, f.repo, f.SchedulerService = openStorage(t, t.TempDir(), time.Now)
	t.Cleanup(func() { _ = f.db.Close() })
	return f
}

func (f *forgottenKeys) CreateTask(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, attempts int, key, dedupe, id string, runAt time.Time, delay int, tenant string) (*domain.Task, error) {
	task, err := f.SchedulerService.CreateTask(ctx, cmd, payload, priority, webhook, attempts, key, dedupe, id, runAt, delay, tenant)
	if err == nil {
		f.created = append(f.created, task.ID)
	}
	return task, err
}

// tick looks for due slots at a time, and then everything goes that can.
func (f *forgottenKeys) tick(store Store, now time.Time) {
	f.t.Helper()
	NewRunner(store, f, ParseCron, RunnerOptions{Now: (&clock{t: now}).now}).tick(context.Background())
	for _, id := range f.created {
		if err := f.repo.DeleteTask(context.Background(), id); err != nil && !errors.Is(err, domain.ErrTaskNotFound) {
			f.t.Fatal(err)
		}
	}
	// The keys are looked at in their order, so when this one is gone all of them
	// have been.
	last := pebblestore.KeyIdempo("~")
	if err := f.db.Set(last, []byte("a task that is gone")); err != nil {
		f.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	reaper := pebblestore.NewReaper(f.db, time.UTC, slog.New(slog.DiscardHandler), pebblestore.ReaperOptions{TTLInterval: time.Millisecond})
	defer reaper.Start(ctx)()
	defer cancel()
	wait.Until(f.t, wait.DefaultTimeout, "the server to look at every key", func() bool {
		stored, err := f.db.Has(last)
		return err == nil && !stored
	})
}

func (f *forgottenKeys) keys() (n int) {
	f.t.Helper()
	it, err := f.db.Iter(pebblestore.KeyIdempo(""), pebblestore.KeyIdempo("~"))
	if err != nil {
		f.t.Fatal(err)
	}
	defer it.Close()
	for valid := it.First(); valid; valid = it.Next() {
		n++
	}
	return n
}

// forgetfulStore fails the first Advance of every slot.
type forgetfulStore struct {
	*pebblestore.ScheduleStore
	failed map[time.Time]bool
}

func (f *forgetfulStore) Advance(ctx context.Context, id string, step schedule.Step) (schedule.Schedule, bool, error) {
	if !f.failed[step.Slot] {
		f.failed[step.Slot] = true
		return schedule.Schedule{}, false, errors.New("lost leadership")
	}
	return f.ScheduleStore.Advance(ctx, id, step)
}

// TestASlotHasOneTaskAlthoughNothingIsLeftOfIt: nobody led for most of a day, and that
// is days ago. Every slot that is caught up fires twice, because it is not recorded the
// first time, and its task is gone in between. It has one task ever.
func TestASlotHasOneTaskAlthoughNothingIsLeftOfIt(t *testing.T) {
	const missed = 20
	for name, tc := range map[string]struct {
		catchUp *schedule.CatchUp
		tasks   int
	}{
		"default": {nil, 1},
		"all":     {&schedule.CatchUp{Policy: schedule.CatchUpAll, Max: 100}, missed},
	} {
		t.Run(name, func(t *testing.T) {
			f := newForgottenKeys(t)
			// The server compares the slots with its own clock.
			start := time.Now().UTC().Truncate(time.Hour).Add(-schedule.SlotKeyKept - 100*time.Hour)
			putSchedule(t, f.store, "sync", schedule.Spec{Cron: "0 * * * *", Command: "SYNC", CatchUp: tc.catchUp}, start)
			store := &forgetfulStore{ScheduleStore: f.store, failed: map[time.Time]bool{}}
			for range tc.tasks + 1 {
				f.tick(store, start.Add(missed*time.Hour))
			}
			got, err := f.store.Get(context.Background(), "tenant-a", "sync")
			if err != nil || !got.NextRunAt.Equal(start.Add((missed+1)*time.Hour)) {
				t.Fatalf("the schedule goes on at %s, %v", got.NextRunAt, err)
			}
			if len(f.created) != tc.tasks || got.LastTaskID != f.created[tc.tasks-1] {
				t.Errorf("%d tasks were created, want %d; the last one is %s of %v", len(f.created), tc.tasks, got.LastTaskID, f.created)
			}
			for _, run := range got.RecentRuns {
				if run.Outcome == schedule.OutcomeFired && run.TaskID == "" {
					t.Errorf("the history has the slot %s without its task", run.Slot)
				}
			}
			if n := f.keys(); n != 0 {
				t.Errorf("%d keys are left of slots that are over", n)
			}
		})
	}
}

// oldView is a catalog as a runner read it some time ago.
type oldView struct {
	*pebblestore.ScheduleStore
	due []schedule.Schedule
}

func (o oldView) Due(context.Context, time.Time) ([]schedule.Schedule, error) { return o.due, nil }

// TestAnOldViewOfAScheduleFiresNothing: a node was away for a while in the middle of a
// slot. Another one has fired it since, and nothing is left of that. The slot does not
// fire again, and the history stays as it is.
func TestAnOldViewOfAScheduleFiresNothing(t *testing.T) {
	f := newForgottenKeys(t)
	slot := time.Now().UTC().Truncate(time.Hour).Add(-schedule.SlotKeyKept)
	putSchedule(t, f.store, "sync", schedule.Spec{Cron: "0 * * * *", Command: "SYNC"}, slot.Add(-time.Second))
	due, err := f.store.Due(context.Background(), slot)
	if err != nil || len(due) != 1 {
		t.Fatalf("%d schedules are due, %v", len(due), err)
	}
	f.tick(f.store, slot)
	before, err := f.store.Get(context.Background(), "tenant-a", "sync")
	if err != nil || len(f.created) != 1 || f.keys() != 0 {
		t.Fatalf("%d tasks and %d keys, %v; want one task, and nothing left of it", len(f.created), f.keys(), err)
	}

	f.tick(oldView{f.store, due}, slot)
	after, err := f.store.Get(context.Background(), "tenant-a", "sync")
	if err != nil || len(f.created) != 1 || history(after) != history(before) || after.LastTaskID != f.created[0] {
		t.Errorf("%d tasks, the history was %q and is %q, %v", len(f.created), history(before), history(after), err)
	}
}
