package services

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

var limitsNow = time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

func limitedScheduler(t *testing.T) SchedulerService {
	t.Helper()
	declared := limits.Limits{MaxDelaySeconds: 3600, MaxLeaseSeconds: 600}
	return NewSchedulerService(openPebbleStores(t).tasks, nil, nil, time.UTC, func() time.Time { return limitsNow }, 60, 50, 3, "fixed", 1, 900, WithLimits(declared))
}

// TestCreateHoldsDelaysToTheLimit: a task at the limit is stored with the time
// it asked for, and one past it is refused and leaves nothing behind.
func TestCreateHoldsDelaysToTheLimit(t *testing.T) {
	ctx := context.Background()
	svc := limitedScheduler(t)
	create := func(runAt time.Time, delaySeconds int) (*domain.Task, error) {
		return svc.CreateTask(ctx, "render", `{}`, 0, "", 3, "", "", "", runAt, delaySeconds, scopeTenantA)
	}
	for name, tc := range map[string]struct {
		runAt time.Time
		delay int
	}{
		"delaySeconds at the limit":       {time.Time{}, 3600},
		"runAt at the limit":              {limitsNow.Add(time.Hour), 0},
		"runAt in the past":               {limitsNow.Add(-time.Hour), 0},
		"runAt wins and both are allowed": {limitsNow.Add(time.Minute), 3600},
	} {
		if _, err := create(tc.runAt, tc.delay); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	stored, err := svc.QueueStats(ctx, "render", scopeTenantA)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		runAt time.Time
		delay int
	}{
		"delaySeconds over":                 {time.Time{}, 3601},
		"delaySeconds that overflows":       {time.Time{}, 10_000_000_000},
		"runAt over":                        {limitsNow.Add(time.Hour + time.Second), 0},
		"runAt wins and delaySeconds over":  {limitsNow.Add(time.Minute), 3601},
		"runAt over, delaySeconds in order": {limitsNow.AddDate(1, 0, 0), 5},
	} {
		if task, err := create(tc.runAt, tc.delay); task != nil || !errors.Is(err, domain.ErrInvalidRequest) || !strings.Contains(err.Error(), "limits.maxDelaySeconds") {
			t.Errorf("%s: %+v, %v; want invalid_request naming limits.maxDelaySeconds", name, task, err)
		}
	}
	if after, err := svc.QueueStats(ctx, "render", scopeTenantA); err != nil || !reflect.DeepEqual(after, stored) {
		t.Fatalf("refused creates changed the queue from %+v to %+v (%v)", stored, after, err)
	}
}

// TestLeasesAreHeldToTheLimit: a claim or a heartbeat past the limit is
// refused before it touches a task, and the default lease needs no check.
func TestLeasesAreHeldToTheLimit(t *testing.T) {
	ctx := context.Background()
	svc := limitedScheduler(t)
	for range 3 {
		if _, err := svc.CreateTask(ctx, "render", `{}`, 0, "", 3, "", "", "", time.Time{}, 0, scopeTenantA); err != nil {
			t.Fatal(err)
		}
	}
	commands := []domain.Command{"render"}
	refused := func(op string, err error) {
		t.Helper()
		if !errors.Is(err, domain.ErrInvalidRequest) || !strings.Contains(err.Error(), "limits.maxLeaseSeconds") {
			t.Errorf("%s: %v; want invalid_request naming limits.maxLeaseSeconds", op, err)
		}
	}
	_, _, err := svc.ClaimTask(ctx, scopeWorker, commands, 601, 0, scopeTenantA)
	refused("claim", err)
	_, err = svc.ClaimManyTasks(ctx, scopeWorker, commands, 601, 0, 2, scopeTenantA)
	refused("batch claim", err)
	// A lease that overflows was born expired.
	_, _, err = svc.ClaimTask(ctx, scopeWorker, commands, 10_000_000_000, 0, scopeTenantA)
	refused("claim that overflows", err)
	if stats, err := svc.QueueStats(ctx, "render", scopeTenantA); err != nil || stats.Ready != 3 || stats.InProgress != 0 {
		t.Fatalf("a refused claim leased a task: %+v (%v)", stats, err)
	}

	task, ok, err := svc.ClaimTask(ctx, scopeWorker, commands, 600, 0, scopeTenantA)
	if err != nil || !ok {
		t.Fatalf("claim at the limit: ok=%v err=%v", ok, err)
	}
	_, err = svc.Heartbeat(ctx, task.ID, scopeWorker, scopeTenantA, 601)
	refused("heartbeat", err)
	if after, err := svc.GetTask(ctx, task.ID); err != nil || after.LeaseUntil != task.LeaseUntil {
		t.Fatalf("a refused heartbeat moved the lease from %s to %s (%v)", task.LeaseUntil, after.LeaseUntil, err)
	}
	for _, seconds := range []int{600, 0} {
		if _, err := svc.Heartbeat(ctx, task.ID, scopeWorker, scopeTenantA, seconds); err != nil {
			t.Errorf("heartbeat of %d seconds: %v", seconds, err)
		}
	}
	if many, err := svc.ClaimManyTasks(ctx, scopeWorker, commands, 0, 0, 2, scopeTenantA); err != nil || len(many) != 2 {
		t.Errorf("batch claim with the default lease: %d tasks, %v", len(many), err)
	}
}

// TestOldCommandsKeepWorking: the scheduler does not hold a command to the rule
// for new ones, so a schedule stored before the rule still creates its tasks,
// and they can be listed and claimed.
func TestOldCommandsKeepWorking(t *testing.T) {
	ctx := context.Background()
	svc := limitedScheduler(t)
	create := func(cmd domain.Command) (*domain.Task, error) {
		return svc.CreateTask(ctx, cmd, `{}`, 0, "", 3, "", "", "", time.Time{}, 0, scopeTenantA)
	}
	for _, cmd := range []domain.Command{"reports/daily", "reports daily", "-reports", "relatório", domain.Command(strings.Repeat("a", 201))} {
		task, err := create(cmd)
		if err != nil {
			t.Fatalf("create under %q: %v", cmd, err)
		}
		if page, err := svc.ListTasks(ctx, cmd, scopeTenantA, domain.QueueStateReady, nil, 10, ""); err != nil || len(page.Tasks) != 1 {
			t.Errorf("list of %q: %+v, %v; want its task", cmd, page, err)
		}
		if claimed, ok, err := svc.ClaimTask(ctx, scopeWorker, []domain.Command{cmd}, 60, 0, scopeTenantA); err != nil || !ok || claimed.ID != task.ID {
			t.Errorf("claim of %q: %+v, %v; want its task", cmd, claimed, err)
		}
	}
	if _, err := create(" "); !errors.Is(err, errCommandRequired) {
		t.Errorf("create without a command: %v, want errCommandRequired", err)
	}
}
