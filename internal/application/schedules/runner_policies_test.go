package schedules

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// slotKeys are the keys of the slots that many minutes after runnerStart.
func slotKeys(minutes ...int) []string {
	keys := make([]string, len(minutes))
	for i, m := range minutes {
		keys[i] = schedule.SlotKey("tenant-a.sync", runnerStart.Add(time.Duration(m)*time.Minute))
	}
	return keys
}

// history writes the entries of a schedule, the latest first, as the minute of
// their slot, their outcome and the error.
func history(s schedule.Schedule) string {
	entries := make([]string, len(s.RecentRuns))
	for i, run := range s.RecentRuns {
		entries[i] = run.Slot.Format("15:04") + " " + string(run.Outcome)
		if run.Error != "" {
			entries[i] += " (" + run.Error + ")"
		}
	}
	return strings.Join(entries, ", ")
}

// errFull is the answer of a queue that is at its quota.
var errFull = domain.ErrQueueFull.Withf("no room")

// TestRunnerCatchUp: nobody led for five and a half minutes, so the slots of
// 10:01 to 10:04 were missed and 10:05 is in time.
func TestRunnerCatchUp(t *testing.T) {
	for name, tc := range map[string]struct {
		catchUp *schedule.CatchUp
		fired   []string
		history string
	}{
		"default": {nil, slotKeys(1), "10:05 missed, 10:04 missed, 10:03 missed, 10:02 missed, 10:01 fired"},
		"one":     {&schedule.CatchUp{Policy: schedule.CatchUpOne}, slotKeys(1), "10:05 missed, 10:04 missed, 10:03 missed, 10:02 missed, 10:01 fired"},
		"none":    {&schedule.CatchUp{Policy: schedule.CatchUpNone}, slotKeys(5), "10:05 fired, 10:04 missed, 10:03 missed, 10:02 missed, 10:01 missed"},
		"all":     {&schedule.CatchUp{Policy: schedule.CatchUpAll}, slotKeys(1, 2, 3, 4, 5), "10:05 fired, 10:04 fired, 10:03 fired, 10:02 fired, 10:01 fired"},
		"all up to two": {
			&schedule.CatchUp{Policy: schedule.CatchUpAll, Max: 2}, slotKeys(1, 2, 5),
			"10:05 fired, 10:04 missed, 10:03 missed, 10:02 fired, 10:01 fired",
		},
	} {
		r, store, creator, clk := newSpecFixture(t, schedule.Spec{Cron: "* * * * *", CatchUp: tc.catchUp})
		clk.t = runnerStart.Add(5*time.Minute + 30*time.Second)
		r.tick(context.Background())
		r.tick(context.Background())
		if !slices.Equal(creator.calls, tc.fired) {
			t.Errorf("%s: fired %q, want %q", name, creator.calls, tc.fired)
		}
		if got := history(store.sc); got != tc.history {
			t.Errorf("%s: history %q, want %q", name, got, tc.history)
		}
		if !store.sc.NextRunAt.Equal(runnerStart.Add(6 * time.Minute)) {
			t.Errorf("%s: goes on at %s, want 10:06", name, store.sc.NextRunAt)
		}
	}
}

// slowCreates moves the clock on while a task is created.
type slowCreates struct {
	*idempotentCreator
	clk  *clock
	took time.Duration
}

func (c slowCreates) CreateTask(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, attempts int, key, dedupe, id string, runAt time.Time, delay int, tenant string) (*domain.Task, error) {
	c.clk.t = c.clk.t.Add(c.took)
	return c.idempotentCreator.CreateTask(ctx, cmd, payload, priority, webhook, attempts, key, dedupe, id, runAt, delay, tenant)
}

// TestRunnerWhenASlotComesDuringACreate: the task of 10:01 takes until 10:02:10
// to be created. The default policy passes over the slot of 10:02, as it always
// has, and says so in the history; the others fire it on the next tick.
func TestRunnerWhenASlotComesDuringACreate(t *testing.T) {
	for name, tc := range map[string]struct {
		catchUp *schedule.CatchUp
		fired   []string
		history string
	}{
		"default": {nil, slotKeys(1), "10:02 missed, 10:01 fired"},
		"none":    {&schedule.CatchUp{Policy: schedule.CatchUpNone}, slotKeys(1, 2), "10:02 fired, 10:01 fired"},
		"all":     {&schedule.CatchUp{Policy: schedule.CatchUpAll}, slotKeys(1, 2), "10:02 fired, 10:01 fired"},
	} {
		r, store, creator, clk := newSpecFixture(t, schedule.Spec{Cron: "* * * * *", CatchUp: tc.catchUp})
		r.tasks = slowCreates{creator, clk, 65 * time.Second}
		clk.t = runnerStart.Add(65 * time.Second)
		r.tick(context.Background())
		r.tasks = creator
		r.tick(context.Background())
		if !slices.Equal(creator.calls, tc.fired) || history(store.sc) != tc.history {
			t.Errorf("%s: fired %q with the history %q, want %q and %q", name, creator.calls, history(store.sc), tc.fired, tc.history)
		}
		if !store.sc.NextRunAt.Equal(runnerStart.Add(3 * time.Minute)) {
			t.Errorf("%s: goes on at %s, want 10:03", name, store.sc.NextRunAt)
		}
	}
}

// TestRunnerCatchUpSurvivesFailures: whatever fails on the way, a create or the
// record of a slot, every slot ends up with one task and the bound holds.
func TestRunnerCatchUpSurvivesFailures(t *testing.T) {
	r, store, creator, clk := newSpecFixture(t, schedule.Spec{Cron: "* * * * *", CatchUp: &schedule.CatchUp{Policy: schedule.CatchUpAll, Max: 5}})
	clk.t = runnerStart.Add(30*time.Minute + 30*time.Second)
	creator.failOn = 3
	for i := range 4 {
		if i == 1 || i == 2 {
			store.advanceErr = errors.New("not leader")
		}
		r.tick(context.Background())
	}
	// The slots 10:01 to 10:05 are the first five missed ones, and 10:30 is in
	// time. The third took four creates: one failed, and two were not recorded.
	want := slotKeys(1, 2, 3, 4, 5, 30)
	if len(creator.byKey) != len(want) {
		t.Fatalf("%d tasks, want %d: %q", len(creator.byKey), len(want), creator.calls)
	}
	for _, key := range want {
		if creator.byKey[key] == "" {
			t.Errorf("no task for the slot %q", key)
		}
	}
	if len(creator.calls) != len(want)+3 {
		t.Errorf("%d creates for %d slots and 3 failures: %q", len(creator.calls), len(want), creator.calls)
	}
	if store.sc.CatchUpRuns != 0 || !store.sc.NextRunAt.Equal(runnerStart.Add(31*time.Minute)) {
		t.Errorf("after the catch-up: %+v", store.sc)
	}
}

// TestRunnerOverlapSkip: a slot waits for nobody. It is skipped while the task
// of the slot that fired last still waits or runs, and the next one is asked
// again.
func TestRunnerOverlapSkip(t *testing.T) {
	r, store, creator, clk := newSpecFixture(t, schedule.Spec{Cron: "* * * * *", Overlap: schedule.OverlapSkip})
	ctx := context.Background()
	minute := 0
	tick := func(want string) {
		t.Helper()
		minute++
		clk.t = runnerStart.Add(time.Duration(minute) * time.Minute)
		r.tick(ctx)
		run := store.sc.RecentRuns[0]
		if got := string(run.Outcome); got != want || !run.Slot.Equal(clk.t) {
			t.Fatalf("minute %d: %+v, want the slot %s", minute, run, want)
		}
		if fired := run.TaskID != ""; fired != (want == "fired") || run.FiredAt.IsZero() == fired {
			t.Fatalf("minute %d: %+v", minute, run)
		}
	}
	tick("fired")
	first := store.sc.LastTaskID
	tick("skipped_overlap") // it waits
	creator.status[first] = domain.StatusInProgress
	tick("skipped_overlap") // it runs
	if store.sc.LastTaskID != first || !store.sc.LastRunAt.Equal(runnerStart.Add(time.Minute)) {
		t.Fatalf("a skipped slot changed the last fire: %+v", store.sc)
	}
	creator.status[first] = domain.StatusCompleted
	tick("fired")
	creator.status[store.sc.LastTaskID] = domain.StatusFailed
	tick("fired")
	creator.status[store.sc.LastTaskID] = domain.StatusCancelled
	tick("fired")
	delete(creator.status, store.sc.LastTaskID) // its retention is over
	tick("fired")
	if len(creator.byKey) != 5 {
		t.Fatalf("%d tasks, want 5", len(creator.byKey))
	}

	// A task that cannot be read decides nothing: the slot stays due.
	creator.getErr = errors.New("disk")
	clk.t = clk.t.Add(time.Minute)
	before, advances := len(creator.calls), store.advances
	r.tick(ctx)
	if len(creator.calls) != before || store.advances != advances {
		t.Fatal("a slot was settled without knowing whether the task before it is finished")
	}
	creator.getErr = nil
	creator.status[store.sc.LastTaskID] = domain.StatusCompleted
	r.tick(ctx)
	if len(creator.calls) != before+1 {
		t.Fatal("the slot did not fire once the task could be read")
	}
}

// A schedule that catches up and skips overlaps goes through the missed slots
// and fires the first: the ones after it find its task waiting.
func TestRunnerCatchUpWithOverlapSkip(t *testing.T) {
	r, store, creator, clk := newSpecFixture(t, schedule.Spec{
		Cron: "* * * * *", Overlap: schedule.OverlapSkip, CatchUp: &schedule.CatchUp{Policy: schedule.CatchUpAll, Max: 3},
	})
	clk.t = runnerStart.Add(5*time.Minute + time.Second)
	r.tick(context.Background())
	if !slices.Equal(creator.calls, slotKeys(1)) {
		t.Fatalf("fired %q, want only the first slot", creator.calls)
	}
	if got, want := history(store.sc), "10:05 skipped_overlap, 10:04 missed, 10:03 skipped_overlap, 10:02 skipped_overlap, 10:01 fired"; got != want {
		t.Fatalf("history %q, want %q", got, want)
	}
}

// TestRunnerMissesASlotWhoseQueueIsFull: the slot is recorded without a task,
// the log says so once, and the next slot fires at its time.
func TestRunnerMissesASlotWhoseQueueIsFull(t *testing.T) {
	r, store, creator, clk := newRunnerFixture(t, "* * * * *")
	var log strings.Builder
	r.logger = slog.New(slog.NewTextHandler(&log, nil))
	tick := func(minute int, answer error) {
		creator.refuse = answer
		clk.t = runnerStart.Add(time.Duration(minute) * time.Minute)
		r.tick(context.Background())
		creator.refuse = nil // a worker makes room
		r.tick(context.Background())
	}

	tick(1, nil)
	last := store.sc
	tick(2, errFull)
	if !slices.Equal(creator.calls, slotKeys(1, 2)) {
		t.Fatalf("creates = %q, want one for each slot", creator.calls)
	}
	if store.sc.LastTaskID != last.LastTaskID || !store.sc.LastRunAt.Equal(*last.LastRunAt) {
		t.Fatalf("the last run is %s with task %q, want the one before the missed slot", store.sc.LastRunAt, store.sc.LastTaskID)
	}
	out := log.String()
	if strings.Count(out, "codeq_schedule_slot_missed") != 1 || !strings.Contains(out, "schedule=tenant-a.sync") || !strings.Contains(out, "slot=2026-10-08T10:02:00") {
		t.Fatalf("the log does not name the missed slot once: %s", out)
	}
	tick(3, nil)
	if got, want := history(store.sc), "10:03 fired, 10:02 missed (no room), 10:01 fired"; got != want {
		t.Fatalf("history %q, want %q", got, want)
	}
}

// TestRunnerGivesUpASlotWhoseTaskIsRefused: the task would be refused on the next
// tick too, so the history says why, once for each slot. Any other failure may
// pass, and the slot is tried again. A node of v0.7.0 knows neither the outcome
// nor the reason.
func TestRunnerGivesUpASlotWhoseTaskIsRefused(t *testing.T) {
	noExpiry := domain.ErrInvalidRequest.Withf("no 'expiresAt'")
	for name, tc := range map[string]struct {
		answer error
		older  bool
		tried  []string
		want   string
	}{
		"refused":                          {noExpiry, false, slotKeys(1, 2), "10:02 refused (no 'expiresAt'), 10:01 refused (no 'expiresAt')"},
		"refused while a node is of v0.7":  {noExpiry, true, slotKeys(1, 2), "10:02 missed, 10:01 missed"},
		"full while a node is of v0.7":     {errFull, true, slotKeys(1, 2), "10:02 missed, 10:01 missed"},
		"a feature that is not there yet":  {domain.ErrFeatureUnavailable, false, slotKeys(1, 1, 1, 1), ""},
		"a store that does not work today": {errors.New("disk on fire"), false, slotKeys(1, 1, 1, 1), ""},
	} {
		r, store, creator, clk := newRunnerFixture(t, "* * * * *")
		r.reasons = func() bool { return !tc.older }
		creator.refuse = tc.answer
		for minute := 1; minute <= 2; minute++ {
			clk.t = runnerStart.Add(time.Duration(minute) * time.Minute)
			r.tick(context.Background())
			r.tick(context.Background())
		}
		if got := history(store.sc); !slices.Equal(creator.calls, tc.tried) || got != tc.want {
			t.Errorf("%s: tried %q with the history %q, want %q and %q", name, creator.calls, got, tc.tried, tc.want)
		}
	}
}

// TestRunnerCatchUpWithAFullQueue: a slot that a policy fires late meets the
// full queue once, like any other, and the bound of the catch-up holds.
func TestRunnerCatchUpWithAFullQueue(t *testing.T) {
	for name, tc := range map[string]struct {
		catchUp *schedule.CatchUp
		tried   []string
	}{
		"default":       {nil, slotKeys(1)},
		"none":          {&schedule.CatchUp{Policy: schedule.CatchUpNone}, slotKeys(5)},
		"all":           {&schedule.CatchUp{Policy: schedule.CatchUpAll}, slotKeys(1, 2, 3, 4, 5)},
		"all up to two": {&schedule.CatchUp{Policy: schedule.CatchUpAll, Max: 2}, slotKeys(1, 2, 5)},
	} {
		r, store, creator, clk := newSpecFixture(t, schedule.Spec{Cron: "* * * * *", CatchUp: tc.catchUp})
		creator.refuse = errFull
		clk.t = runnerStart.Add(5*time.Minute + 30*time.Second)
		r.tick(context.Background())
		r.tick(context.Background())
		var entries []string // the ones that were tried say why there is no task
		for minute := 5; minute > 0; minute-- {
			entry := fmt.Sprintf("10:%02d missed", minute)
			if slices.Contains(tc.tried, slotKeys(minute)[0]) {
				entry += " (no room)"
			}
			entries = append(entries, entry)
		}
		missed := strings.Join(entries, ", ")
		if !slices.Equal(creator.calls, tc.tried) || history(store.sc) != missed {
			t.Errorf("%s: tried %q with the history %q, want %q and %q", name, creator.calls, history(store.sc), tc.tried, missed)
		}
		if store.sc.LastRunAt != nil || store.sc.CatchUpRuns != 0 || !store.sc.NextRunAt.Equal(runnerStart.Add(6*time.Minute)) {
			t.Errorf("%s: %+v, want no run and the slot of 10:06 next", name, store.sc)
		}
	}
}

// TestRunnerTriesASlotAgainThatWasNotRecorded: a slot whose task exists is not
// missed, however full the queue is by now, and one that was refused is missed
// only if it is refused again.
func TestRunnerTriesASlotAgainThatWasNotRecorded(t *testing.T) {
	for name, tc := range map[string]struct {
		first, again error
		want         string
	}{
		"the task was created, then the queue is full": {nil, errFull, "10:01 fired"},
		"the queue was full and has room again":        {errFull, nil, "10:01 fired"},
		"the queue is full both times":                 {errFull, errFull, "10:01 missed (no room)"},
	} {
		r, store, creator, clk := newRunnerFixture(t, "* * * * *")
		store.advanceErr = errors.New("not leader")
		clk.t = runnerStart.Add(time.Minute)
		creator.refuse = tc.first
		r.tick(context.Background())
		creator.refuse = tc.again
		r.tick(context.Background())
		if !slices.Equal(creator.calls, slotKeys(1, 1)) || history(store.sc) != tc.want {
			t.Errorf("%s: creates = %q with the history %q, want the slot twice and %q", name, creator.calls, history(store.sc), tc.want)
		}
	}
}

// TestRunnerJitter: the delay is drawn between zero and the jitter, both
// included, and says nothing about the slots.
func TestRunnerJitter(t *testing.T) {
	r, store, creator, clk := newSpecFixture(t, schedule.Spec{Cron: "* * * * *", JitterSeconds: 60})
	var asked []int
	draws := []int{0, 60, 17}
	r.draw = func(n int) int {
		asked = append(asked, n)
		return draws[len(asked)-1]
	}
	for minute := 1; minute <= 3; minute++ {
		clk.t = runnerStart.Add(time.Duration(minute) * time.Minute)
		r.tick(context.Background())
	}
	if !slices.Equal(creator.delays, draws) || !slices.Equal(asked, []int{61, 61, 61}) {
		t.Fatalf("delays %v after drawing below %v; want %v, drawn below 61", creator.delays, asked, draws)
	}
	if !slices.Equal(creator.calls, slotKeys(1, 2, 3)) || !store.sc.NextRunAt.Equal(runnerStart.Add(4*time.Minute)) {
		t.Fatalf("the jitter moved the slots: %q, next %s", creator.calls, store.sc.NextRunAt)
	}

	// Without a jitter nothing is drawn and nothing waits.
	r, _, creator, clk = newRunnerFixture(t, "* * * * *")
	r.draw = func(int) int { t.Fatal("drew a delay for a schedule without a jitter"); return 0 }
	clk.t = runnerStart.Add(time.Minute)
	r.tick(context.Background())
	if !slices.Equal(creator.delays, []int{0}) {
		t.Fatalf("delays %v, want none", creator.delays)
	}
}

// The source of the server draws every delay of the range.
func TestRunnerDrawsFromTheWholeRange(t *testing.T) {
	r, _, _, _ := newRunnerFixture(t, "* * * * *")
	seen := map[int]bool{}
	for range 1000 {
		seen[r.draw(4)] = true
	}
	for want := range 4 {
		if !seen[want] {
			t.Errorf("1000 draws below 4 never gave %d", want)
		}
	}
	if len(seen) != 4 {
		t.Errorf("draws below 4 gave %v", seen)
	}
}

// TestRunnerWithoutTheUpgrade: while a node of v0.6 may lead, a fire writes
// what that release writes, and no history. The question is asked for every
// slot, because the answer changes while the server runs.
func TestRunnerWithoutTheUpgrade(t *testing.T) {
	upgraded := false
	r, store, creator, clk := newRunnerFixture(t, "* * * * *")
	r.upgraded = func() bool { return upgraded }
	clk.t = runnerStart.Add(3*time.Minute + time.Second)
	r.tick(context.Background())
	if len(creator.calls) != 1 || store.sc.LastTaskID == "" || !store.sc.NextRunAt.Equal(runnerStart.Add(4*time.Minute)) {
		t.Fatalf("a cluster that is still upgrading did not fire as before: %q %+v", creator.calls, store.sc)
	}
	if store.sc.RecentRuns != nil || store.sc.CatchUpRuns != 0 {
		t.Fatalf("stored fields a node of v0.6 does not know: %+v", store.sc)
	}
	upgraded = true
	clk.t = runnerStart.Add(4 * time.Minute)
	r.tick(context.Background())
	if got := history(store.sc); got != "10:04 fired" {
		t.Fatalf("history after the upgrade: %q", got)
	}
}

// A stored rule that no longer parses says nothing about its slots, so it
// creates no task either.
func TestRunnerLeavesARuleItCannotRead(t *testing.T) {
	r, store, creator, clk := newRunnerFixture(t, "* * * * *")
	store.sc.Spec.Cron = "* * *"
	clk.t = runnerStart.Add(time.Minute)
	r.tick(context.Background())
	if len(creator.calls) != 0 || store.advances != 0 {
		t.Fatalf("%d creates and %d records for a rule that does not parse", len(creator.calls), store.advances)
	}
}

func TestRunnerStopsWhenItLosesTheLeadership(t *testing.T) {
	r, store, creator, clk := newSpecFixture(t, schedule.Spec{Cron: "* * * * *", CatchUp: &schedule.CatchUp{Policy: schedule.CatchUpAll, Max: 100}})
	r.leader = func() bool { return len(creator.calls) < 4 }
	clk.t = runnerStart.Add(50 * time.Minute)
	r.tick(context.Background())
	if len(creator.calls) != 4 || store.sc.CatchUpRuns != 4 {
		t.Fatalf("%d creates, counted %d; want the catch-up to stop after 4", len(creator.calls), store.sc.CatchUpRuns)
	}
}
