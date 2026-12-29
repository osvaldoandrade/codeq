package schedules

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/commandgrant"
	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/core/paging"
	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// created is one CreateTask call with everything a schedule decides about it.
type created struct {
	command     domain.Command
	payload     string
	priority    int
	webhook     string
	attempts    int
	key, dedupe string
	id          string
	runAt       time.Time
	delay       int
	tenant      string
	// accepted says that the queue does not check the priority again.
	accepted bool
}

// creates records the tasks of manual runs.
type creates struct {
	calls []created
	err   error
}

func (c *creates) CreateTask(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, attempts int, key, dedupe, id string, runAt time.Time, delay int, tenant string) (*domain.Task, error) {
	if c.err != nil {
		return nil, c.err
	}
	c.calls = append(c.calls, created{command: cmd, payload: payload, priority: priority, webhook: webhook, attempts: attempts, key: key, dedupe: dedupe, id: id, runAt: runAt, delay: delay, tenant: tenant, accepted: coretask.AcceptedPriority(ctx)})
	return &domain.Task{ID: "manual-1", Command: cmd, TenantID: tenant, Status: domain.StatusPending}, nil
}

// catalog is a memStore whose manual runs and reads can fail.
type catalog struct {
	memStore
	currentErr, recordErr error
	recordCtx             error
}

func (c *catalog) Current(ctx context.Context, tenantID, name string) (schedule.Schedule, error) {
	if c.currentErr != nil {
		return schedule.Schedule{}, c.currentErr
	}
	return c.memStore.Current(ctx, tenantID, name)
}

func (c *catalog) RecordRun(ctx context.Context, id string, run schedule.Run) error {
	c.recordCtx = ctx.Err()
	if c.recordErr != nil {
		return c.recordErr
	}
	return c.memStore.RecordRun(ctx, id, run)
}

// anyCommand is the grant of a token that may create every ordinary command.
var anyCommand = commandgrant.FromEventTypes(nil)

func newRunService(t *testing.T, spec schedule.Spec, opts ...Option) (*Service, *catalog, *creates) {
	t.Helper()
	sc, err := schedule.New("tenant-a", "sync", spec, ParseCron, runnerStart)
	if err != nil {
		t.Fatal(err)
	}
	sc.Version = 3
	store, tasks := &catalog{memStore: memStore{sc: sc}}, &creates{}
	now := func() time.Time { return runnerStart.Add(17 * time.Second) }
	return NewService(store, ParseCron, now, append([]Option{WithTasks(tasks)}, opts...)...), store, tasks
}

// TestRunCreatesOneTaskOutsideTheSlots: the task follows the template and
// nothing else of the schedule: no key, so every call makes a task, no jitter,
// and neither a pause nor the task of the last slot is in its way.
func TestRunCreatesOneTaskOutsideTheSlots(t *testing.T) {
	spec := schedule.Spec{
		Cron: "@hourly", Command: "SYNC", Payload: []byte(`{"full":true}`), Priority: 7, MaxAttempts: 2, Webhook: "https://example.com/done",
		JitterSeconds: 3600, Overlap: schedule.OverlapSkip,
	}
	for _, paused := range []bool{false, true} {
		spec.Paused = paused
		svc, store, tasks := newRunService(t, spec)
		slot := runnerStart.Add(-time.Hour)
		store.sc.LastRunAt, store.sc.LastTaskID = &slot, "unfinished"
		before := store.sc

		task, err := svc.Run(context.Background(), "tenant-a", "sync", anyCommand)
		if err != nil || task.ID != "manual-1" {
			t.Fatalf("paused=%v: %+v, %v", paused, task, err)
		}
		want := created{command: "SYNC", payload: `{"full":true}`, priority: 7, webhook: "https://example.com/done", attempts: 2, tenant: "tenant-a", accepted: true}
		if len(tasks.calls) != 1 || tasks.calls[0] != want {
			t.Fatalf("paused=%v: created %+v, want one task %+v", paused, tasks.calls, want)
		}
		if run := (schedule.Run{FiredAt: runnerStart.Add(17 * time.Second), TaskID: "manual-1", Outcome: schedule.OutcomeManual}); len(store.sc.RecentRuns) != 1 || store.sc.RecentRuns[0] != run {
			t.Fatalf("paused=%v: history %+v, want %+v", paused, store.sc.RecentRuns, run)
		}
		after := store.sc
		if !after.NextRunAt.Equal(before.NextRunAt) || after.LastTaskID != before.LastTaskID || !after.LastRunAt.Equal(*before.LastRunAt) || after.Version != before.Version {
			t.Fatalf("paused=%v: the run changed the slots: %+v, before %+v", paused, after, before)
		}
	}
}

// TestRunNeedsAGrantForTheCommand: a run is a create. The schedule may have
// been stored by a platform token whose command this caller may not create.
func TestRunNeedsAGrantForTheCommand(t *testing.T) {
	spec := schedule.Spec{Cron: "@hourly", Command: "cf-communications"}
	svc, store, tasks := newRunService(t, spec)
	for name, grant := range map[string]commandgrant.Grant{"none": anyCommand, "wildcard": commandgrant.FromEventTypes([]string{"*"})} {
		var denied *schedule.CommandDeniedError
		_, err := svc.Run(context.Background(), "tenant-a", "sync", grant)
		if !errors.As(err, &denied) || denied.Command != "cf-communications" || !errors.Is(err, domain.ErrEventTypeNotAllowed) {
			t.Fatalf("grant %s: %v, want a refusal of the command", name, err)
		}
	}
	if len(tasks.calls) != 0 || store.sc.RecentRuns != nil {
		t.Fatalf("a refused run created %d tasks and left the history %+v", len(tasks.calls), store.sc.RecentRuns)
	}
	if _, err := svc.Run(context.Background(), "tenant-a", "sync", commandgrant.FromEventTypes([]string{"cf-communications"})); err != nil {
		t.Fatalf("a grant that names the command: %v", err)
	}
}

func TestRunFailures(t *testing.T) {
	ctx := context.Background()
	down := errors.New("not the leader")

	// Nothing is created for a schedule that cannot be read.
	svc, store, tasks := newRunService(t, schedule.Spec{Cron: "@hourly", Command: "SYNC"})
	store.currentErr = &schedule.NotFoundError{ScheduleID: "tenant-a.sync"}
	if _, err := svc.Run(ctx, "tenant-a", "sync", anyCommand); !errors.Is(err, domain.ErrNotFound) || len(tasks.calls) != 0 {
		t.Fatalf("a missing schedule: %v and %d tasks", err, len(tasks.calls))
	}
	var invalid *schedule.ValidationError
	if _, err := svc.Run(ctx, "tenant-a", "Not A Name", anyCommand); !errors.As(err, &invalid) {
		t.Fatalf("an invalid name: %v", err)
	}

	// A create that fails is the failure of the request, and leaves no entry. So
	// is one that a full queue refuses: only a slot is missed.
	for _, failure := range []error{down, domain.ErrQueueFull.Withf("no room")} {
		svc, store, tasks = newRunService(t, schedule.Spec{Cron: "@hourly", Command: "SYNC"})
		tasks.err = failure
		if _, err := svc.Run(ctx, "tenant-a", "sync", anyCommand); !errors.Is(err, failure) || store.sc.RecentRuns != nil {
			t.Fatalf("a failed create: %v, history %+v", err, store.sc.RecentRuns)
		}
	}

	// A history that cannot be written is not: the task exists, and an answer
	// that sends the client to another leader would create a second one.
	svc, store, tasks = newRunService(t, schedule.Spec{Cron: "@hourly", Command: "SYNC"})
	store.recordErr = down
	if task, err := svc.Run(ctx, "tenant-a", "sync", anyCommand); err != nil || task.ID != "manual-1" || len(tasks.calls) != 1 {
		t.Fatalf("a run that was not recorded: %+v, %v", task, err)
	}
}

// TestTheAuditTrailNamesTheTaskOfARun, also when the history does not. A run
// that created nothing names the command alone.
func TestTheAuditTrailNamesTheTaskOfARun(t *testing.T) {
	down := errors.New("not the leader")
	for _, tc := range []struct {
		name                 string
		createErr, recordErr error
		command, taskID      any
	}{
		{"a run", nil, nil, "SYNC", "manual-1"},
		{"a run that is missing from the history", nil, down, "SYNC", "manual-1"},
		{"a failed create", down, nil, "SYNC", nil},
	} {
		svc, store, tasks := newRunService(t, schedule.Spec{Cron: "@hourly", Command: "SYNC"})
		tasks.err, store.recordErr = tc.createErr, tc.recordErr
		entry := audit.Open(audit.Subject{TenantID: "tenant-a", Action: audit.ScheduleRun}, true, time.Now)
		if _, err := svc.Run(audit.NewContext(t.Context(), entry), "tenant-a", "sync", anyCommand); !errors.Is(err, tc.createErr) {
			t.Fatalf("%s: %v", tc.name, err)
		}
		record, _ := entry.Close(audit.Answer{})
		if record.Detail[audit.DetailCommand] != tc.command || record.Detail[audit.DetailTaskID] != tc.taskID {
			t.Errorf("%s: detail %v, want command %v and task %v", tc.name, record.Detail, tc.command, tc.taskID)
		}
	}
}

// hangsUp is a client that leaves once its task exists.
type hangsUp struct {
	creates
	leave context.CancelFunc
}

func (h *hangsUp) CreateTask(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, attempts int, key, dedupe, id string, runAt time.Time, delay int, tenant string) (*domain.Task, error) {
	defer h.leave()
	return h.creates.CreateTask(ctx, cmd, payload, priority, webhook, attempts, key, dedupe, id, runAt, delay, tenant)
}

func TestRunIsRecordedAfterTheClientLeft(t *testing.T) {
	svc, store, _ := newRunService(t, schedule.Spec{Cron: "@hourly", Command: "SYNC"})
	ctx, leave := context.WithCancel(context.Background())
	WithTasks(&hangsUp{leave: leave})(svc)
	if _, err := svc.Run(ctx, "tenant-a", "sync", anyCommand); err != nil {
		t.Fatal(err)
	}
	if store.recordCtx != nil || len(store.sc.RecentRuns) != 1 {
		t.Fatalf("the run was recorded with a context that says %v; history %+v", store.recordCtx, store.sc.RecentRuns)
	}
}

// TestNothingNewIsStoredBeforeTheUpgrade: while a node of v0.6 may lead, a
// schedule may only use what that release knows, and a manual run is not
// offered. Everything v0.6 accepts is accepted all along.
func TestNothingNewIsStoredBeforeTheUpgrade(t *testing.T) {
	ctx := context.Background()
	upgrading := errors.New("one node still runs v0.6")
	store, tasks := &upserts{}, &creates{}
	svc := NewService(store, ParseCron, time.Now, WithTasks(tasks), WithUpgraded(func() error { return upgrading }))
	put := func(name string, change func(*schedule.Spec)) error {
		spec := schedule.Spec{Cron: "0 0 * * 0", Command: "SYNC"}
		change(&spec)
		_, _, err := svc.Upsert(ctx, "acme", name, spec)
		return err
	}
	newer := map[string]func() error{
		"jitterSeconds": func() error { return put("a", func(s *schedule.Spec) { s.JitterSeconds = 1 }) },
		"catchUp":       func() error { return put("a", func(s *schedule.Spec) { s.CatchUp = &schedule.CatchUp{Policy: "one"} }) },
		"overlap":       func() error { return put("a", func(s *schedule.Spec) { s.Overlap = "allow" }) },
		"63 characters": func() error { return put(strings.Repeat("a", 64), func(*schedule.Spec) {}) },
		"week 7":        func() error { return put("a", func(s *schedule.Spec) { s.Cron = "0 0 * * 1,7" }) },
		"a manual run":  func() error { _, err := svc.Run(ctx, "acme", "a", anyCommand); return err },
		"manual run":    svc.RunAvailable, // the same answer without a run
	}
	for part, call := range newer {
		if err := call(); !errors.Is(err, domain.ErrFeatureUnavailable) || !strings.Contains(err.Error(), part+" is not available yet: one node still runs v0.6") {
			t.Errorf("%s before the upgrade: %v, want feature_unavailable with the part and the reason", part, err)
		}
	}
	if store.stored != 0 || len(tasks.calls) != 0 {
		t.Fatalf("stored %d schedules and created %d tasks before the upgrade", store.stored, len(tasks.calls))
	}
	// What v0.6 knows, and a mistake, get the answer they always got.
	if err := put(strings.Repeat("a", 63), func(s *schedule.Spec) { s.Priority, s.Paused = 3, true }); err != nil || store.stored != 1 {
		t.Errorf("a schedule of v0.6: %v", err)
	}
	var invalid *schedule.ValidationError
	if err := put("a", func(s *schedule.Spec) { s.JitterSeconds = -1 }); !errors.As(err, &invalid) {
		t.Errorf("an invalid jitter before the upgrade: %v, want a validation error", err)
	}

	upgrading = nil
	for part, call := range newer {
		if err := call(); err != nil {
			t.Errorf("%s after the upgrade: %v", part, err)
		}
	}
}

// Whether a rule fires too often is a property of the rule: the answer is the
// same at every time of the day and of the year.
func TestUpsertHoldsTheMinimumInterval(t *testing.T) {
	const newYork = "America/New_York"
	requests := []time.Time{
		mustTime(t, "2026-07-01T11:59:30Z"), // the next slots of 0,1 * * * * are 12:00 and 12:01
		mustTime(t, "2026-07-01T12:00:00Z"), // and now they are 12:01 and 13:00
		mustTime(t, "2026-07-01T12:30:00Z"),
		mustTime(t, "2026-12-31T23:59:59Z"),
		mustTime(t, "2028-02-29T00:00:00Z"),
		mustTime(t, "2026-03-08T05:30:00Z"), // half an hour into the Sunday on which New York skips an hour
	}
	for _, tc := range []struct {
		name, cron, timezone string
		min                  int
		refused              string
	}{
		{"more often", "@every 30s", "", 60, "the closest two slots are 30 seconds apart, under the limit of 60 (limits.minScheduleIntervalSeconds)"},
		{"exactly as often", "* * * * *", "", 60, ""},
		{"less often", "@hourly", "", 60, ""},
		{"a bound of five minutes", "*/2 * * * *", "", 300, "120 seconds apart, under the limit of 300"},
		{"twice in a row each hour", "0,1 * * * *", "", 300, "60 seconds apart"},
		{"twice in a row each hour, elsewhere", "0,1 * * * *", newYork, 300, "60 seconds apart"},
		{"from one day to the next", "0,10,20,30,40,59 0,23 * * *", "", 300, "60 seconds apart"},
		{"from one day to the next, after more than a hundred slots", "0-56/2,59 0-20/2,23 * * *", "", 90, "60 seconds apart"},
		{"from one week to the next", "0,55 0,23 * * 0,2,4,6", "", 600, "300 seconds apart"},
		{"from one month to the next", "0,55 0,23 1-31/2 * *", "", 600, "300 seconds apart"},
		{"from one year to the next", "0,55 0,23 1,31 1,12 *", "", 600, "300 seconds apart"},
		// These are two hours apart, and one on the Sunday that skips an hour.
		{"over the skipped hour", "0 1,3 * * 0", newYork, 7200, ""},
		// Nothing fires more often than every second, so this bounds nothing.
		{"a bound of a second", "@every 1s", "", 1, ""},
		{"no bound", "@every 1s", "", 0, ""},
		{"once in four years", "0 0 29 2 *", "", 3600, ""},
		{"never fires", "0 0 31 2 *", "", 3600, ""},
	} {
		for _, now := range requests {
			store := &upserts{}
			svc := NewService(store, ParseCron, func() time.Time { return now }, WithLimits(limits.Limits{MinScheduleIntervalSeconds: tc.min}))
			_, _, err := svc.Upsert(context.Background(), "acme", "sync", schedule.Spec{Cron: tc.cron, Timezone: tc.timezone, Command: "SYNC"})
			if tc.refused == "" {
				if err != nil || store.stored != 1 {
					t.Errorf("%s, at %s: %v", tc.name, now, err)
				}
				continue
			}
			if !errors.Is(err, domain.ErrInvalidRequest) || !strings.Contains(err.Error(), tc.refused) || store.stored != 0 {
				t.Errorf("%s, at %s: %v, want invalid_request saying %q", tc.name, now, err, tc.refused)
			}
		}
	}
}

// listed is a store with schedules that have a history.
type listed struct {
	memStore
	asked string // the last page that was asked for
	err   error
}

func (l *listed) List(context.Context, string) ([]schedule.Schedule, error) {
	run := schedule.Run{TaskID: "t", Outcome: schedule.OutcomeFired}
	return []schedule.Schedule{{Name: "a", RecentRuns: []schedule.Run{run}}, {Name: "b"}}, l.err
}

func (l *listed) ListPage(ctx context.Context, tenant string, limit int, cursor string) (schedule.Page, error) {
	l.asked = fmt.Sprintf("%d of %s behind %q", limit, tenant, cursor)
	all, err := l.List(ctx, tenant)
	return schedule.Page{Schedules: all, NextCursor: "next"}, err
}

func TestListLeavesTheHistoriesOut(t *testing.T) {
	svc := NewService(&listed{}, ParseCron, nil)
	all, err := svc.List(context.Background(), "acme")
	if err != nil || len(all) != 2 || all[0].Name != "a" || all[0].RecentRuns != nil {
		t.Fatalf("list %+v, %v", all, err)
	}
	page, err := svc.ListPage(context.Background(), "acme", 2, "")
	if err != nil || !reflect.DeepEqual(page, schedule.Page{Schedules: all, NextCursor: "next"}) {
		t.Fatalf("page %+v, %v; want the schedules %+v", page, err, all)
	}
	disk := errors.New("disk")
	failing := NewService(&listed{err: disk}, ParseCron, nil)
	if _, err := failing.List(context.Background(), "acme"); !errors.Is(err, disk) {
		t.Fatalf("a failed list: %v", err)
	}
	if _, err := failing.ListPage(context.Background(), "acme", 2, ""); !errors.Is(err, disk) {
		t.Fatalf("a failed page: %v", err)
	}
}

func TestListPageAsksTheStoreForAPageOfTheTenant(t *testing.T) {
	store := &listed{}
	svc := NewService(store, ParseCron, nil)
	for limit, size := range map[int]int{0: paging.DefaultSize, 7: 7, paging.MaxSize: paging.MaxSize} {
		_, err := svc.ListPage(t.Context(), "acme", limit, "last")
		if want := fmt.Sprintf(`%d of acme behind "last"`, size); err != nil || store.asked != want {
			t.Errorf("a limit of %d: asked for %s, %v; want %s", limit, store.asked, err, want)
		}
	}
	store.asked = ""
	for _, limit := range []int{-1, paging.MaxSize + 1} {
		if _, err := svc.ListPage(t.Context(), "acme", limit, ""); !errors.Is(err, domain.ErrInvalidListLimit) {
			t.Errorf("a limit of %d: %v, want %v", limit, err, domain.ErrInvalidListLimit)
		}
	}
	var invalid *schedule.ValidationError
	if _, err := svc.ListPage(t.Context(), "acme.nightly", 0, ""); !errors.As(err, &invalid) || invalid.Field != "tenantId" {
		t.Errorf("an invalid tenant: %v", err)
	}
	if store.asked != "" {
		t.Errorf("the store was asked for %s", store.asked)
	}
}

// Every use case of an installation without schedules says so.
func TestUnavailableServiceFailsClosed(t *testing.T) {
	ctx := context.Background()
	svc := NewUnavailableService("no catalog here")
	store := svc.store
	for name, call := range map[string]func() error{
		"Upsert": func() error {
			_, _, err := svc.Upsert(ctx, "acme", "a", schedule.Spec{Cron: "@hourly", Command: "SYNC"})
			return err
		},
		"Get":       func() error { _, err := svc.Get(ctx, "acme", "a"); return err },
		"List":      func() error { _, err := svc.List(ctx, "acme"); return err },
		"ListPage":  func() error { _, err := svc.ListPage(ctx, "acme", 0, ""); return err },
		"Delete":    func() error { return svc.Delete(ctx, "acme", "a") },
		"Run":       func() error { _, err := svc.Run(ctx, "acme", "a", anyCommand); return err },
		"Due":       func() error { _, err := store.Due(ctx, runnerStart); return err },
		"Advance":   func() error { _, _, err := store.Advance(ctx, "acme.a", schedule.Step{}); return err },
		"RecordRun": func() error { return store.RecordRun(ctx, "acme.a", schedule.Run{}) },
	} {
		var unavailable *schedule.UnavailableError
		if err := call(); !errors.As(err, &unavailable) || unavailable.Reason != "no catalog here" {
			t.Errorf("%s: %v, want an UnavailableError with the reason", name, err)
		}
	}
}
