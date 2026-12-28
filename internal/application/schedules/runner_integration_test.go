package schedules

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	"github.com/osvaldoandrade/codeq/internal/services"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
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
