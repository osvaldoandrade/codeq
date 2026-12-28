package schedules

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// memStore is a one-schedule Store with the catalog's Due/Advance contract.
type memStore struct {
	mu         sync.Mutex
	sc         schedule.Schedule
	advanceErr error
	advances   int
	dueScans   int
}

func (m *memStore) Upsert(context.Context, schedule.Schedule) (schedule.Schedule, bool, error) {
	return schedule.Schedule{}, false, errors.New("unused")
}

func (m *memStore) Get(context.Context, string, string) (schedule.Schedule, error) {
	return m.sc, nil
}

func (m *memStore) Current(context.Context, string, string) (schedule.Schedule, error) {
	return m.sc, nil
}

func (m *memStore) RecordRun(_ context.Context, _ string, run schedule.Run) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sc.Record(run)
	return nil
}
func (m *memStore) List(context.Context, string) ([]schedule.Schedule, error) { return nil, nil }

func (m *memStore) ListPage(context.Context, string, int, string) (schedule.Page, error) {
	return schedule.Page{Schedules: []schedule.Schedule{m.sc}}, nil
}
func (m *memStore) Delete(context.Context, string, string) error { return nil }

func (m *memStore) Due(_ context.Context, now time.Time) ([]schedule.Schedule, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dueScans++
	if !m.sc.DueAt(now) {
		return nil, nil
	}
	return []schedule.Schedule{m.sc}, nil
}

func (m *memStore) Advance(_ context.Context, id string, step schedule.Step) (schedule.Schedule, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.advanceErr != nil {
		err := m.advanceErr
		m.advanceErr = nil
		return schedule.Schedule{}, false, err
	}
	after, applied := m.sc.Apply(step)
	if id != m.sc.ScheduleID || !applied {
		return m.sc, false, nil
	}
	m.advances++
	m.sc = after
	return after, true, nil
}

// idempotentCreator records creates and, like the scheduler, returns the
// task already created for a repeated idempotency key.
type idempotentCreator struct {
	mu     sync.Mutex
	byKey  map[string]string
	calls  []string
	delays []int
	failOn int   // fail the n-th call (1-based); 0 never
	refuse error // the answer to what is new, as of a queue at its quota
	// refusable counts the calls whose priority the queue may refuse.
	refusable int

	// status is what GetTask reports by task ID: a task without one is no
	// longer stored. getErr fails GetTask.
	status map[string]domain.TaskStatus
	getErr error
}

func (c *idempotentCreator) CreateTask(ctx context.Context, cmd domain.Command, _ string, _ int, _ string, _ int, key, _, _ string, _ time.Time, delay int, tenant string) (*domain.Task, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, key)
	if !coretask.AcceptedPriority(ctx) {
		c.refusable++
	}
	if c.failOn == len(c.calls) {
		return nil, errors.New("store unavailable")
	}
	if c.byKey == nil {
		c.byKey, c.status = map[string]string{}, map[string]domain.TaskStatus{}
	}
	id, ok := c.byKey[key]
	if !ok && c.refuse != nil {
		return nil, c.refuse
	}
	if !ok {
		id = "task-" + strconv.Itoa(len(c.byKey)+1)
		c.byKey[key], c.status[id] = id, domain.StatusPending
		c.delays = append(c.delays, delay)
	}
	return &domain.Task{ID: id, Command: cmd, TenantID: tenant}, nil
}

func (c *idempotentCreator) GetTask(_ context.Context, id string) (*domain.Task, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.getErr != nil {
		return nil, c.getErr
	}
	status, stored := c.status[id]
	if !stored {
		return nil, domain.ErrTaskNotFound
	}
	return &domain.Task{ID: id, Status: status}, nil
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

var runnerStart = time.Date(2026, 10, 8, 10, 0, 0, 0, time.UTC)

func newRunnerFixture(t *testing.T, rule string) (*Runner, *memStore, *idempotentCreator, *clock) {
	t.Helper()
	return newSpecFixture(t, schedule.Spec{Cron: rule})
}

func newSpecFixture(t *testing.T, spec schedule.Spec) (*Runner, *memStore, *idempotentCreator, *clock) {
	t.Helper()
	clk := &clock{t: runnerStart}
	spec.Command = "SYNC"
	sc, err := schedule.New("tenant-a", "sync", spec, ParseCron, clk.now())
	if err != nil {
		t.Fatalf("schedule.New: %v", err)
	}
	sc.Version = 1
	store := &memStore{sc: sc}
	creator := &idempotentCreator{}
	t.Cleanup(func() {
		if creator.refusable != 0 {
			t.Errorf("%d creates can be refused for their priority, and their slots would be tried again on every tick", creator.refusable)
		}
	})
	r := NewRunner(store, creator, ParseCron, RunnerOptions{Now: clk.now})
	return r, store, creator, clk
}

func TestRunnerFiresEachSlotOnce(t *testing.T) {
	r, store, creator, clk := newRunnerFixture(t, "*/5 * * * *")
	ctx := context.Background()

	r.tick(ctx) // 10:00:00 — first slot is 10:05
	if len(creator.calls) != 0 {
		t.Fatalf("fired before the first slot: %v", creator.calls)
	}
	for _, at := range []string{"10:05:00", "10:05:30", "10:09:59", "10:10:00", "10:10:00"} {
		clk.t, _ = time.Parse(time.RFC3339, "2026-10-08T"+at+"Z")
		r.tick(ctx)
	}
	want := []string{
		schedule.SlotKey("tenant-a.sync", runnerStart.Add(5*time.Minute)),
		schedule.SlotKey("tenant-a.sync", runnerStart.Add(10*time.Minute)),
	}
	if len(creator.calls) != 2 || creator.calls[0] != want[0] || creator.calls[1] != want[1] {
		t.Fatalf("creates = %q, want one per slot %q", creator.calls, want)
	}
	if !store.sc.NextRunAt.Equal(runnerStart.Add(15 * time.Minute)) {
		t.Fatalf("next slot = %s, want 10:15", store.sc.NextRunAt)
	}
}

// After downtime, the earliest missed slot fires once and the schedule
// resumes from the first slot after now — no burst of catch-up tasks.
func TestRunnerCoalescesMissedSlots(t *testing.T) {
	r, store, creator, clk := newRunnerFixture(t, "* * * * *")
	clk.t = runnerStart.Add(37*time.Minute + 10*time.Second)
	r.tick(context.Background())
	r.tick(context.Background())
	if len(creator.calls) != 1 || creator.calls[0] != schedule.SlotKey("tenant-a.sync", runnerStart.Add(time.Minute)) {
		t.Fatalf("creates = %q, want only the earliest missed slot", creator.calls)
	}
	if !store.sc.NextRunAt.Equal(runnerStart.Add(38 * time.Minute)) {
		t.Fatalf("next slot = %s, want the first slot after now (10:38)", store.sc.NextRunAt)
	}
}

// A follower neither fires nor scans the catalog every tick.
func TestRunnerFiresOnlyOnTheLeader(t *testing.T) {
	r, store, creator, clk := newRunnerFixture(t, "* * * * *")
	leader := false
	r.leader = func() bool { return leader }
	clk.t = runnerStart.Add(time.Minute)
	r.tick(context.Background())
	if len(creator.calls) != 0 || store.dueScans != 0 {
		t.Fatalf("a follower fired (%d) or scanned the catalog (%d)", len(creator.calls), store.dueScans)
	}
	leader = true
	r.tick(context.Background())
	if len(creator.calls) != 1 {
		t.Fatalf("the leader did not fire: %v", creator.calls)
	}
}

// A failed create leaves the slot unrecorded; the next tick retries the same
// slot key.
func TestRunnerRetriesAFailedCreate(t *testing.T) {
	r, store, creator, clk := newRunnerFixture(t, "* * * * *")
	creator.failOn = 1
	clk.t = runnerStart.Add(time.Minute)
	r.tick(context.Background())
	if store.advances != 0 {
		t.Fatal("a failed create must not record the slot")
	}
	r.tick(context.Background())
	if len(creator.calls) != 2 || creator.calls[0] != creator.calls[1] || store.advances != 1 {
		t.Fatalf("retry = %q advances=%d; want the same slot key and one record", creator.calls, store.advances)
	}
}

// A slot whose task was created but whose record failed (a crash, a lost
// leadership) fires again with the same key and gets the same task: one
// task per slot, whoever fires it.
func TestRunnerReplayAfterFailedAdvanceKeepsOneTask(t *testing.T) {
	r, store, creator, clk := newRunnerFixture(t, "* * * * *")
	store.advanceErr = errors.New("not leader")
	clk.t = runnerStart.Add(time.Minute)
	r.tick(context.Background())
	r.tick(context.Background())
	if len(creator.calls) != 2 || creator.calls[0] != creator.calls[1] {
		t.Fatalf("calls = %q, want the same slot key twice", creator.calls)
	}
	if len(creator.byKey) != 1 || store.advances != 1 || store.sc.LastTaskID != creator.byKey[creator.calls[0]] {
		t.Fatalf("distinct tasks = %d, advances = %d; want 1 and 1", len(creator.byKey), store.advances)
	}
}

// A spec change between Due and Advance makes the fire a no-op: the next
// tick follows the new spec.
func TestRunnerSupersededByConcurrentUpdate(t *testing.T) {
	r, store, _, clk := newRunnerFixture(t, "* * * * *")
	clk.t = runnerStart.Add(time.Minute)
	due, _ := store.Due(context.Background(), clk.t)
	store.sc.Version = 2 // an update lands after the scan
	if _, settled := r.fire(context.Background(), due[0], clk.t); settled {
		t.Fatal("a fire for a superseded version reports the slot as settled")
	}
	if store.advances != 0 || store.sc.LastRunAt != nil {
		t.Fatal("a fire for a superseded version must not record the slot")
	}
}

// The loop looks when a second has passed, so it finds every slot of the fastest
// schedule in time, whenever it began and however late its timer is.
func TestRunnerFindsEverySlotOfASecond(t *testing.T) {
	r, store, creator, clk := newRunnerFixture(t, "@every 1s")
	clk.t = runnerStart.Add(time.Second - 500*time.Microsecond)
	const slots = 120
	for i := range slots {
		late := time.Duration(i%4) * time.Millisecond
		clk.t = clk.t.Add(untilNext(clk.t, defaultTickInterval) + late)
		r.tick(context.Background())
		if want := i + 1; len(creator.calls) != want || !store.sc.NextRunAt.Equal(runnerStart.Add(time.Duration(want+1)*time.Second)) {
			t.Fatalf("at %s the schedule has fired %d times and goes on at %s, want %d slots without a gap",
				clk.t.Format(time.StampMicro), len(creator.calls), store.sc.NextRunAt.Format(time.StampMicro), want)
		}
	}
}

func TestRunnerStartStopsWithContext(t *testing.T) {
	r, _, creator, clk := newRunnerFixture(t, "* * * * *")
	clk.t = runnerStart.Add(time.Minute)
	r.interval = 5 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	stopped := r.Start(ctx)
	wait.Until(t, 2*time.Second, "the runner to fire once", func() bool {
		creator.mu.Lock()
		defer creator.mu.Unlock()
		return len(creator.calls) > 0
	})
	cancel()
	stopped()
	creator.mu.Lock()
	defer creator.mu.Unlock()
	if len(creator.calls) != 1 {
		t.Fatalf("the started loop fired %d times for one due slot, want 1", len(creator.calls))
	}
}

// TestRunnerKeepsFiringAScheduleOfAnOldCommand: a schedule stored before new
// commands had to follow the rule fires every slot, and the log says so once
// an hour, not once a slot.
func TestRunnerKeepsFiringAScheduleOfAnOldCommand(t *testing.T) {
	const warning = "codeq_schedule_old_command"
	r, store, creator, clk := newRunnerFixture(t, "*/5 * * * *")
	var log strings.Builder
	r.logger = slog.New(slog.NewTextHandler(&log, nil))
	fire := func(slots int) {
		t.Helper()
		before := len(creator.calls)
		for range slots {
			clk.t = clk.t.Add(5 * time.Minute)
			r.tick(context.Background())
		}
		if got := len(creator.calls) - before; got != slots {
			t.Fatalf("%d of %d slots created a task", got, slots)
		}
	}

	fire(3)
	if strings.Contains(log.String(), warning) {
		t.Fatalf("a valid command was warned about: %s", log.String())
	}

	store.sc.Spec.Command = "reports/daily " + strings.Repeat("x", 1000)
	fire(12) // the first slot and the 55 minutes after it
	if got := strings.Count(log.String(), warning); got != 1 {
		t.Fatalf("%d warnings within an hour, want 1", got)
	}
	fire(12)
	if got := strings.Count(log.String(), warning); got != 2 {
		t.Fatalf("%d warnings within two hours, want 2", got)
	}
	if out := log.String(); !strings.Contains(out, "schedule=tenant-a.sync") || !strings.Contains(out, "reports/daily") || strings.Contains(out, strings.Repeat("x", maxLoggedCommand)) {
		t.Fatalf("the warning does not name the schedule and a bounded command: %s", out)
	}
}
