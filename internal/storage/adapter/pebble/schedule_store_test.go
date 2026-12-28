package pebble

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/schedule"
)

const (
	scheduleTenant = "acme"
	hourlyRule     = "@hourly"
)

// minuteRule fires on every minute boundary, enough to exercise the store
// without the cron dialect (which the application layer owns).
type minuteRule struct{}

func (minuteRule) Next(t time.Time) time.Time { return t.Truncate(time.Minute).Add(time.Minute) }

type hourRule struct{}

func (hourRule) Next(t time.Time) time.Time { return t.Truncate(time.Hour).Add(time.Hour) }

func ruleParser(cron, _ string) (schedule.Expression, error) {
	if cron == hourlyRule {
		return hourRule{}, nil
	}
	return minuteRule{}, nil
}

func mustSchedule(t *testing.T, tenant, name string, spec schedule.Spec, now time.Time) schedule.Schedule {
	t.Helper()
	if spec.Cron == "" {
		spec.Cron = "* * * * *"
	}
	if spec.Command == "" {
		spec.Command = "SYNC"
	}
	sc, err := schedule.New(tenant, name, spec, ruleParser, now)
	if err != nil {
		t.Fatalf("schedule.New: %v", err)
	}
	return sc
}

func openScheduleDB(t *testing.T, dir string) *DB {
	t.Helper()
	db, err := Open(Options{Path: dir})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return db
}

func TestScheduleStoreUpsertSemanticsAndRestart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db := openScheduleDB(t, dir)
	store := NewScheduleStore(db)

	created, wasCreated, err := store.Upsert(ctx, mustSchedule(t, scheduleTenant, "sync", schedule.Spec{Priority: 1}, testNow))
	if err != nil || !wasCreated || created.Version != 1 || !created.NextRunAt.Equal(testNow.Add(time.Minute)) {
		t.Fatalf("create = %+v created=%v err=%v", created, wasCreated, err)
	}
	replay, wasCreated, err := store.Upsert(ctx, mustSchedule(t, scheduleTenant, "sync", schedule.Spec{Priority: 1}, testNow.Add(5*time.Minute)))
	if err != nil || wasCreated || replay.Version != 1 || !replay.NextRunAt.Equal(created.NextRunAt) {
		t.Fatalf("identical replay must change nothing: %+v created=%v err=%v", replay, wasCreated, err)
	}

	// Same timing, new priority: the next slot is kept.
	sameTiming, _, err := store.Upsert(ctx, mustSchedule(t, scheduleTenant, "sync", schedule.Spec{Priority: 7}, testNow.Add(30*time.Minute)))
	if err != nil || sameTiming.Version != 2 || !sameTiming.NextRunAt.Equal(created.NextRunAt) || !sameTiming.CreatedAt.Equal(created.CreatedAt) {
		t.Fatalf("same-timing update = %+v err=%v", sameTiming, err)
	}
	// New timing: the next slot is recomputed from the update time.
	retimed, _, err := store.Upsert(ctx, mustSchedule(t, scheduleTenant, "sync", schedule.Spec{Cron: hourlyRule, Priority: 7}, testNow.Add(30*time.Minute)))
	if err != nil || retimed.Version != 3 || !retimed.NextRunAt.Equal(testNow.Add(time.Hour)) {
		t.Fatalf("retimed update = %+v err=%v", retimed, err)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	db = openScheduleDB(t, dir)
	defer db.Close()
	store = NewScheduleStore(db)
	got, err := store.Get(ctx, scheduleTenant, "sync")
	if err != nil || got.Version != 3 || got.Spec.Cron != hourlyRule {
		t.Fatalf("after restart = %+v err=%v", got, err)
	}
}

func TestScheduleStoreTenantIsolationListAndDelete(t *testing.T) {
	ctx := context.Background()
	db := openScheduleDB(t, t.TempDir())
	defer db.Close()
	store := NewScheduleStore(db)
	for _, n := range []string{"b-job", "a-job"} {
		if _, _, err := store.Upsert(ctx, mustSchedule(t, scheduleTenant, n, schedule.Spec{}, testNow)); err != nil {
			t.Fatalf("upsert %s: %v", n, err)
		}
	}
	if _, _, err := store.Upsert(ctx, mustSchedule(t, "acme-2", "a-job", schedule.Spec{}, testNow)); err != nil {
		t.Fatalf("upsert other tenant: %v", err)
	}

	list, err := store.List(ctx, scheduleTenant)
	if err != nil || len(list) != 2 || list[0].Name != "a-job" || list[1].Name != "b-job" {
		t.Fatalf("list = %+v err=%v; want a-job, b-job of acme only", list, err)
	}
	empty, err := store.List(ctx, "nobody")
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("empty tenant list = %#v err=%v; want a non-nil empty slice", empty, err)
	}
	var nf *schedule.NotFoundError
	if _, err := store.Get(ctx, "acme-2", "b-job"); !errors.As(err, &nf) {
		t.Fatalf("cross-tenant get: err %v, want NotFoundError", err)
	}
	for range 2 {
		if err := store.Delete(ctx, scheduleTenant, "a-job"); err != nil {
			t.Fatalf("delete (idempotent): %v", err)
		}
	}
	if _, err := store.Get(ctx, scheduleTenant, "a-job"); !errors.As(err, &nf) {
		t.Fatalf("after delete: err %v, want NotFoundError", err)
	}
	if _, err := store.Get(ctx, "acme-2", "a-job"); err != nil {
		t.Fatalf("other tenant's schedule must survive: %v", err)
	}
}

func TestScheduleStoreDueAndAdvanceCompareAndSet(t *testing.T) {
	ctx := context.Background()
	db := openScheduleDB(t, t.TempDir())
	defer db.Close()
	store := NewScheduleStore(db)
	early, _, _ := store.Upsert(ctx, mustSchedule(t, scheduleTenant, "early", schedule.Spec{}, testNow))
	late, _, _ := store.Upsert(ctx, mustSchedule(t, "acme-2", "late", schedule.Spec{Cron: hourlyRule}, testNow))
	_, _, _ = store.Upsert(ctx, mustSchedule(t, scheduleTenant, "paused", schedule.Spec{Paused: true}, testNow))

	due, err := store.Due(ctx, testNow.Add(2*time.Hour))
	if err != nil || len(due) != 2 || due[0].ScheduleID != early.ScheduleID || due[1].ScheduleID != late.ScheduleID {
		t.Fatalf("due = %+v err=%v; want early then late, never the paused one", due, err)
	}
	if due, _ := store.Due(ctx, testNow); len(due) != 0 {
		t.Fatalf("nothing is due before its slot: %+v", due)
	}

	slot, next := early.NextRunAt, early.NextRunAt.Add(time.Minute)
	after, ok, err := store.Advance(ctx, early.ScheduleID, schedule.Step{Version: early.Version, Slot: slot, TaskID: "task-1", Next: next})
	if err != nil || !ok {
		t.Fatalf("advance: %v %v", ok, err)
	}
	got, _ := store.Get(ctx, scheduleTenant, "early")
	if !after.NextRunAt.Equal(got.NextRunAt) || after.LastTaskID != got.LastTaskID {
		t.Fatalf("advance returned %+v and stored %+v", after, got)
	}
	if got.LastTaskID != "task-1" || got.LastRunAt == nil || !got.LastRunAt.Equal(slot) || !got.NextRunAt.Equal(next) || got.Version != early.Version {
		t.Fatalf("after advance = %+v", got)
	}
	for _, tc := range []struct {
		name    string
		version int64
		slot    time.Time
	}{
		{"same slot again", early.Version, slot},
		{"stale version", early.Version - 1, next},
	} {
		if _, ok, err := store.Advance(ctx, early.ScheduleID, schedule.Step{Version: tc.version, Slot: tc.slot, TaskID: "task-x", Next: next.Add(time.Minute)}); err != nil || ok {
			t.Fatalf("%s: advance applied=%v err=%v; want a no-op", tc.name, ok, err)
		}
	}
	if _, ok, _ := store.Advance(ctx, "acme.missing", schedule.Step{Version: 1, Slot: slot, TaskID: "t", Next: next}); ok {
		t.Fatal("advancing a missing schedule must be a no-op")
	}
}

// Concurrent fires of one slot record it once: Advance is a
// compare-and-set under the store mutex.
func TestScheduleStoreConcurrentAdvanceAppliesOnce(t *testing.T) {
	ctx := context.Background()
	db := openScheduleDB(t, t.TempDir())
	defer db.Close()
	store := NewScheduleStore(db)
	sc, _, _ := store.Upsert(ctx, mustSchedule(t, scheduleTenant, "sync", schedule.Spec{}, testNow))

	var applied atomic.Int32
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, ok, err := store.Advance(ctx, sc.ScheduleID, schedule.Step{Version: sc.Version, Slot: sc.NextRunAt, TaskID: "t", Next: sc.NextRunAt.Add(time.Minute)}); err == nil && ok {
				applied.Add(1)
			}
		}()
	}
	wg.Wait()
	if applied.Load() != 1 {
		t.Fatalf("slot recorded %d times, want 1", applied.Load())
	}
}

// watchedDB counts the writes of a store.
type watchedDB struct {
	database
	writes int
}

func (w *watchedDB) Set(key, value []byte) error {
	w.writes++
	return w.database.Set(key, value)
}

func openWatched(t *testing.T) (*ScheduleStore, *watchedDB) {
	t.Helper()
	db := openScheduleDB(t, t.TempDir())
	t.Cleanup(func() { _ = db.Close() })
	watched := &watchedDB{database: db}
	return &ScheduleStore{db: watched}, watched
}

// TestAFireIsOneWrite: the slot, the next one, the count of a catch-up and the
// history go into one record, so no follower and no new leader sees a part.
func TestAFireIsOneWrite(t *testing.T) {
	ctx := context.Background()
	store, db := openWatched(t)
	sc, _, err := store.Upsert(ctx, mustSchedule(t, scheduleTenant, "sync", schedule.Spec{}, testNow))
	if err != nil {
		t.Fatal(err)
	}
	slot := sc.NextRunAt
	runs := []schedule.Run{{Slot: slot, TaskID: "task-1", Outcome: schedule.OutcomeFired}, {Slot: slot.Add(time.Minute), Outcome: schedule.OutcomeMissed}}
	before := db.writes
	after, applied, err := store.Advance(ctx, sc.ScheduleID, schedule.Step{Version: 1, Slot: slot, TaskID: "task-1", Next: slot.Add(2 * time.Minute), CatchUpRuns: 4, Runs: runs})
	if err != nil || !applied || db.writes != before+1 {
		t.Fatalf("applied=%v err=%v after %d writes, want one", applied, err, db.writes-before)
	}
	got, err := store.Get(ctx, scheduleTenant, "sync")
	if err != nil || got.LastTaskID != "task-1" || got.CatchUpRuns != 4 || !got.NextRunAt.Equal(slot.Add(2*time.Minute)) || !after.NextRunAt.Equal(got.NextRunAt) {
		t.Fatalf("stored %+v, %v", got, err)
	}
	if len(got.RecentRuns) != 2 || got.RecentRuns[0].Outcome != schedule.OutcomeMissed || got.RecentRuns[1] != runs[0] {
		t.Fatalf("history %+v, want the latest entry first", got.RecentRuns)
	}
	// A step that no longer applies writes nothing at all.
	before = db.writes
	if _, applied, err := store.Advance(ctx, sc.ScheduleID, schedule.Step{Version: 1, Slot: slot, TaskID: "task-2", Next: slot, Runs: runs}); applied || err != nil || db.writes != before {
		t.Fatalf("a settled slot: applied=%v err=%v, %d writes", applied, err, db.writes-before)
	}
}

func TestRecordRunChangesOnlyTheHistory(t *testing.T) {
	ctx := context.Background()
	store, db := openWatched(t)
	want, _, err := store.Upsert(ctx, mustSchedule(t, scheduleTenant, "sync", schedule.Spec{}, testNow))
	if err != nil {
		t.Fatal(err)
	}
	run := schedule.Run{FiredAt: testNow.UTC(), TaskID: "manual", Outcome: schedule.OutcomeManual}
	if err := store.RecordRun(ctx, want.ScheduleID, run); err != nil {
		t.Fatal(err)
	}
	got, err := store.Get(ctx, scheduleTenant, "sync")
	if err != nil || len(got.RecentRuns) != 1 || got.RecentRuns[0] != run {
		t.Fatalf("history %+v, %v", got.RecentRuns, err)
	}
	if got.Version != want.Version || !got.NextRunAt.Equal(want.NextRunAt) || got.LastRunAt != nil || got.LastTaskID != "" {
		t.Fatalf("a manual run changed the slots: %+v, before %+v", got, want)
	}
	// The schedule may have been deleted while its task was created. The run
	// does not bring it back.
	writes := db.writes
	if err := store.RecordRun(ctx, "acme.gone", run); err != nil || db.writes != writes {
		t.Fatalf("a run of a deleted schedule: %v and %d writes", err, db.writes-writes)
	}
}

// TestUpsertKeepsWhereAScheduleIs: a new spec keeps the history, and with the
// same timing also the slot and the count of a catch-up under way.
func TestUpsertKeepsWhereAScheduleIs(t *testing.T) {
	ctx := context.Background()
	store, _ := openWatched(t)
	all := &schedule.CatchUp{Policy: schedule.CatchUpAll, Max: 5}
	sc, _, err := store.Upsert(ctx, mustSchedule(t, scheduleTenant, "sync", schedule.Spec{CatchUp: all}, testNow))
	if err != nil {
		t.Fatal(err)
	}
	next := sc.NextRunAt.Add(time.Minute)
	step := schedule.Step{Version: 1, Slot: sc.NextRunAt, TaskID: "t", Next: next, CatchUpRuns: 3, Runs: []schedule.Run{{TaskID: "t", Outcome: schedule.OutcomeFired}}}
	if _, applied, err := store.Advance(ctx, sc.ScheduleID, step); !applied || err != nil {
		t.Fatalf("advance: %v %v", applied, err)
	}
	later := testNow.Add(3 * time.Hour)
	same, _, err := store.Upsert(ctx, mustSchedule(t, scheduleTenant, "sync", schedule.Spec{CatchUp: all, JitterSeconds: 9}, later))
	if err != nil || same.Version != 2 || !same.NextRunAt.Equal(next) || same.CatchUpRuns != 3 || len(same.RecentRuns) != 1 {
		t.Fatalf("the same timing: %+v, %v", same, err)
	}
	moved, _, err := store.Upsert(ctx, mustSchedule(t, scheduleTenant, "sync", schedule.Spec{Cron: hourlyRule, CatchUp: all}, later))
	if err != nil || moved.Version != 3 || !moved.NextRunAt.After(later) || moved.CatchUpRuns != 0 || len(moved.RecentRuns) != 1 || moved.LastTaskID != "t" {
		t.Fatalf("a new timing: %+v, %v", moved, err)
	}
}

// TestCurrentReadsOneSchedule: on the leader it answers like Get. A follower
// does not read at all (TestFollowerAnswersNotLeaderBeforeItReads).
func TestCurrentReadsOneSchedule(t *testing.T) {
	ctx := context.Background()
	store, _ := openWatched(t)
	want, _, err := store.Upsert(ctx, mustSchedule(t, scheduleTenant, "sync", schedule.Spec{}, testNow))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := store.Current(ctx, scheduleTenant, "sync"); err != nil || got.ScheduleID != want.ScheduleID {
		t.Fatalf("got %+v, %v", got, err)
	}
	var missing *schedule.NotFoundError
	if _, err := store.Current(ctx, scheduleTenant, "none"); !errors.As(err, &missing) {
		t.Fatalf("a missing schedule: %v", err)
	}
}

// fullHistory is a schedule that has fired often enough to fill its history.
func fullHistory(tb testing.TB, name string, spec schedule.Spec) schedule.Schedule {
	tb.Helper()
	spec.Cron, spec.Command = "* * * * *", "SYNC"
	sc, err := schedule.New(scheduleTenant, name, spec, ruleParser, testNow)
	if err != nil {
		tb.Fatal(err)
	}
	for range schedule.MaxRecentRuns {
		sc.Record(schedule.Run{Slot: testNow, FiredAt: testNow.Add(123456789 * time.Nanosecond), TaskID: "0a1b2c3d-0a1b-4c3d-8e9f-0a1b2c3d4e5f", Outcome: schedule.OutcomeFired})
	}
	return sc
}

// TestDueReadsTheSlotOfTheRecord: the scan looks up one field of the record. The
// payload of a client may have a field of the same name, and a record nobody
// can read is reported, not skipped.
func TestDueReadsTheSlotOfTheRecord(t *testing.T) {
	ctx := context.Background()
	store, db := openWatched(t)
	decoy := schedule.Spec{Payload: []byte(`{"nextRunAt":"2000-01-01T00:00:00Z"}`)}
	sc, _, err := store.Upsert(ctx, fullHistory(t, "decoy", decoy))
	if err != nil {
		t.Fatal(err)
	}
	if due, err := store.Due(ctx, sc.NextRunAt.Add(-time.Nanosecond)); err != nil || len(due) != 0 {
		t.Fatalf("before its slot: %+v, %v", due, err)
	}
	due, err := store.Due(ctx, sc.NextRunAt)
	if err != nil || len(due) != 1 || len(due[0].RecentRuns) != schedule.MaxRecentRuns || string(due[0].Spec.Payload) != string(decoy.Payload) {
		t.Fatalf("at its slot: %+v, %v", due, err)
	}
	for name, record := range map[string]string{
		"cut short":     `{"scheduleId":"acme.broken"`,
		"slot no time":  `{"scheduleId":"acme.broken","nextRunAt":"soon"}`,
		"slot a number": `{"scheduleId":"acme.broken","nextRunAt":5}`,
	} {
		if err := db.Set(scheduleKey("acme.broken"), []byte(record)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Due(ctx, testNow); err == nil || !strings.Contains(err.Error(), "acme.broken") {
			t.Errorf("%s: %v, want an error that names the record", name, err)
		}
	}
}

// TestAPausedScheduleHasNoNextSlot in its record, unless a release before v0.8.0
// wrote it. The scan of the due schedules passes over both without decoding them.
func TestAPausedScheduleHasNoNextSlot(t *testing.T) {
	ctx := context.Background()
	store, db := openWatched(t)
	sc, _, err := store.Upsert(ctx, fullHistory(t, "resting", schedule.Spec{Paused: true}))
	if err != nil {
		t.Fatal(err)
	}
	record, err := db.Get(scheduleKey(sc.ScheduleID))
	if err != nil || bytes.Contains(record, []byte("nextRunAt")) {
		t.Fatalf("stored as %s, %v; want no nextRunAt", record, err)
	}
	before := bytes.Replace(record, []byte(`"version":1,`), []byte(`"version":1,"nextRunAt":"0001-01-01T00:00:00Z",`), 1)
	for _, record := range [][]byte{record, before} {
		if err := db.Set(scheduleKey(sc.ScheduleID), record); err != nil {
			t.Fatal(err)
		}
		if mayBeDue(record, testNow) {
			t.Errorf("the scan decodes %s", record)
		}
		if got, err := store.Get(ctx, scheduleTenant, "resting"); err != nil || !got.NextRunAt.IsZero() || got.Version != 1 {
			t.Errorf("read %+v, %v", got, err)
		}
	}
}

// BenchmarkScheduleDueScan is what the runner does every second for a catalog
// of 1000 schedules when none is due.
func BenchmarkScheduleDueScan(b *testing.B) {
	db, err := Open(Options{Path: b.TempDir()})
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	store := NewScheduleStore(db)
	for i := range 1000 {
		if _, _, err := store.Upsert(context.Background(), fullHistory(b, fmt.Sprintf("job-%d", i), schedule.Spec{Payload: []byte(`{"full":true}`)})); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		if due, err := store.Due(context.Background(), testNow); err != nil || len(due) != 0 {
			b.Fatalf("%d due, %v", len(due), err)
		}
	}
}
