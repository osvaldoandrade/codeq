package services

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"strings"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/testutil/metric"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// ADR 0016 as the scheduler service applies it: the server's defaults, the
// limits of a delay and the callback of a task that ended.

const (
	deliveryCommand = domain.Command("delivery")
	deliveryWorker  = "worker-1"
	deliveryTenant  = "tenant-a"
	deliveryMaxWait = 900
)

// deliveryFixture is a scheduler on a real store that records its callbacks.
type deliveryFixture struct {
	SchedulerService
	callbacks *captureCallback
}

func newDeliveryFixture(t *testing.T, opts ...SchedulerOption) *deliveryFixture {
	t.Helper()
	cb := &captureCallback{}
	return &deliveryFixture{
		SchedulerService: NewSchedulerService(openPebbleStores(t).tasks, cb, time.UTC, time.Now, 60, 50, 5, "exponential", 5, deliveryMaxWait, opts...),
		callbacks:        cb,
	}
}

// held creates a task with a webhook and claims it.
func (f *deliveryFixture) held(ctx context.Context, t *testing.T, maxAttempts int) *domain.Task {
	t.Helper()
	if _, err := f.CreateTask(ctx, deliveryCommand, `{}`, 0, "https://hook.example/done", maxAttempts, "", "", "", time.Time{}, 0, deliveryTenant); err != nil {
		t.Fatalf("create: %v", err)
	}
	return f.claimNext(t)
}

func (f *deliveryFixture) claimNext(t *testing.T) *domain.Task {
	t.Helper()
	task, ok, err := f.ClaimTask(context.Background(), deliveryWorker, []domain.Command{deliveryCommand}, 60, 0, deliveryTenant)
	if err != nil || !ok {
		t.Fatalf("claim: ok=%v err=%v", ok, err)
	}
	return task
}

func TestDeferTaskAppliesTheDelayRuleOfNack(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct{ asked, applied int }{{0, 0}, {-5, 0}, {30, 30}, {deliveryMaxWait, deliveryMaxWait}, {deliveryMaxWait + 1, deliveryMaxWait}} {
		f := newDeliveryFixture(t)
		task := f.held(ctx, t, 1)
		returned, err := f.DeferTask(ctx, task.ID, deliveryWorker, deliveryTenant, tc.asked, "no room")
		if err != nil || !returned.Deferred || returned.DelaySeconds != tc.applied || returned.Deferrals() != 1 {
			t.Errorf("a delay of %ds: %+v, %v; want a deferral after %ds", tc.asked, returned, err, tc.applied)
		}
		if got := f.callbacks.snapshot(); len(got) != 0 {
			t.Errorf("a deferral sent %d callbacks", len(got))
		}
	}
}

func TestDeferTaskNeedsAWorker(t *testing.T) {
	f := newDeliveryFixture(t)
	for name, call := range map[string]func() (coretask.Returned, error){
		"defer": func() (coretask.Returned, error) {
			return f.DeferTask(context.Background(), "t", "", deliveryTenant, 0, "")
		},
		"abandon": func() (coretask.Returned, error) { return f.Abandon(context.Background(), "t", "", deliveryTenant) },
	} {
		if _, err := call(); !errors.Is(err, errWorkerRequired) {
			t.Errorf("%s without a worker: %v, want errWorkerRequired", name, err)
		}
	}
}

// TestDeferPastTheBoundSendsTheCallback: the bound comes from the server's
// setting, abandon uses the same deferrals as defer, and the producer of a
// task that ran out of both hears of it once, with MAX_DEFERRALS.
func TestDeferPastTheBoundSendsTheCallback(t *testing.T) {
	ctx := context.Background()
	f := newDeliveryFixture(t, WithMaxDeferralsDefault(2))
	task := f.held(ctx, t, 1)

	if returned, err := f.DeferTask(ctx, task.ID, deliveryWorker, deliveryTenant, 0, "no room"); err != nil || !returned.Deferred {
		t.Fatalf("defer: %+v, %v", returned, err)
	}
	f.claimNext(t)
	if returned, err := f.Abandon(ctx, task.ID, deliveryWorker, deliveryTenant); err != nil || !returned.Deferred || returned.Deferrals() != 2 {
		t.Fatalf("abandon: %+v, %v; want the second deferral", returned, err)
	}
	f.claimNext(t)
	returned, err := f.Abandon(ctx, task.ID, deliveryWorker, deliveryTenant)
	if err != nil || returned.Deferred || !returned.DeadLettered {
		t.Fatalf("abandon past the bound: %+v, %v; want a dead letter", returned, err)
	}
	got := f.callbacks.snapshot()
	if len(got) != 1 || got[0].task.ID != task.ID || got[0].rec.Status != domain.StatusFailed || got[0].rec.Error != "MAX_DEFERRALS" {
		t.Fatalf("callbacks %+v; want one FAILED with MAX_DEFERRALS", got)
	}
}

func TestCreateTaskKeepsItsMaxDeferrals(t *testing.T) {
	ctx := context.Background()
	f := newDeliveryFixture(t, WithMaxDeferralsDefault(1))
	own := f.held(domain.WithMaxDeferrals(ctx, 2), t, 1)
	if own.MaxDeferrals != 2 {
		t.Fatalf("claimed task has maxDeferrals %d, want its own 2", own.MaxDeferrals)
	}
	for i := range 2 {
		if returned, err := f.DeferTask(ctx, own.ID, deliveryWorker, deliveryTenant, 0, ""); err != nil || !returned.Deferred {
			t.Fatalf("defer %d of a task that allows two: %+v, %v", i+1, returned, err)
		}
		f.claimNext(t)
	}
	if returned, err := f.DeferTask(ctx, own.ID, deliveryWorker, deliveryTenant, 0, ""); err != nil || !returned.DeadLettered {
		t.Fatalf("third defer: %+v, %v; want a dead letter", returned, err)
	}

	// The default is not written on the task, so it follows the setting.
	if task := f.held(ctx, t, 1); task.MaxDeferrals != 0 {
		t.Fatalf("a task that sets no maxDeferrals shows %d", task.MaxDeferrals)
	}
	_, err := f.CreateTask(domain.WithMaxDeferrals(ctx, -1), deliveryCommand, `{}`, 0, "", 1, "", "", "", time.Time{}, 0, deliveryTenant)
	if !errors.Is(err, coretask.ErrInvalidMaxDeferrals) || !errors.Is(err, domain.ErrInvalidRequest) {
		t.Fatalf("a negative maxDeferrals: %v, want %v", err, coretask.ErrInvalidMaxDeferrals)
	}
}

func TestCreateTaskStoresItsMetadata(t *testing.T) {
	ctx := context.Background()
	f := newDeliveryFixture(t)
	metadata := map[string]string{"owner": "billing", "note": ""}
	if task := f.held(domain.WithTaskMetadata(ctx, metadata), t, 1); !maps.Equal(task.Metadata, metadata) {
		t.Fatalf("claimed task has metadata %v, want %v", task.Metadata, metadata)
	}
	for name, bad := range map[string]map[string]string{
		"reserved key": {"codeq.owner": "x"},
		"long value":   {"owner": strings.Repeat("x", 257)},
	} {
		task, err := f.CreateTask(domain.WithTaskMetadata(ctx, bad), deliveryCommand, `{}`, 0, "", 1, "", "", "", time.Time{}, 0, deliveryTenant)
		if task != nil || !errors.Is(err, domain.ErrInvalidRequest) || !strings.Contains(err.Error(), "metadata") {
			t.Errorf("%s: %+v, %v; want invalid_request about the metadata", name, task, err)
		}
	}
	if _, ok, err := f.ClaimTask(ctx, deliveryWorker, []domain.Command{deliveryCommand}, 60, 0, deliveryTenant); ok || err != nil {
		t.Fatalf("a refused create left a task behind (%v)", err)
	}
}

// TestEveryDeadLetterSendsItsCallbackOnce: a nack that dead-letters the task
// tells its producer, whether the attempts ran out or the worker ended them,
// and so does a result that failed it. One that requeues the task tells nobody.
func TestEveryDeadLetterSendsItsCallbackOnce(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name        string
		maxAttempts int
		nack        coretask.Nack
		want        string
	}{
		{"retry left", 2, coretask.Nack{Reason: "busy"}, ""},
		{"last delivery", 1, coretask.Nack{Reason: "busy"}, "busy"},
		{"last delivery, no reason", 1, coretask.Nack{}, "MAX_ATTEMPTS"},
		{"not retryable", 5, coretask.Nack{NotRetryable: true, Reason: "no such order"}, "no such order"},
		{"not retryable, no reason", 5, coretask.Nack{NotRetryable: true}, "NOT_RETRYABLE"},
	} {
		f := newDeliveryFixture(t)
		task := f.held(ctx, t, tc.maxAttempts)
		returned, err := f.NackTask(ctx, task.ID, deliveryWorker, deliveryTenant, tc.nack)
		if err != nil || returned.DeadLettered != (tc.want != "") {
			t.Errorf("%s: %+v, %v", tc.name, returned, err)
			continue
		}
		got := f.callbacks.snapshot()
		if tc.want == "" {
			if len(got) != 0 {
				t.Errorf("%s: %d callbacks for a task that waits for a retry", tc.name, len(got))
			}
			continue
		}
		if len(got) != 1 || got[0].task.ID != task.ID || got[0].rec.Status != domain.StatusFailed || got[0].rec.Error != tc.want {
			t.Errorf("%s: callbacks %+v; want one FAILED with %q", tc.name, got, tc.want)
		}
	}
}

// TestFailedResultCanBeRequeued: a task its worker failed through a result is
// requeued like any other dead letter and has no result afterwards.
func TestFailedResultCanBeRequeued(t *testing.T) {
	ctx := context.Background()
	stores := openPebbleStores(t)
	cb := &captureCallback{}
	scheduler := NewSchedulerService(stores.tasks, cb, time.UTC, time.Now, 60, 50, 5, "fixed", 1, 900)
	results := NewResultsService(stores.results, &mockResultsUploader{}, cb, slog.Default(), time.Now, time.UTC)
	f := &deliveryFixture{SchedulerService: scheduler, callbacks: cb}
	task := f.held(ctx, t, 5)

	failed := domain.SubmitResultRequest{Status: domain.StatusFailed, Error: "no such order", WorkerID: deliveryWorker, TenantID: deliveryTenant}
	if _, err := results.Submit(ctx, task.ID, failed); err != nil {
		t.Fatalf("submit: %v", err)
	}
	if got := cb.snapshot(); len(got) != 1 || got[0].rec.Error != "no such order" {
		t.Fatalf("callbacks %+v; want the one of the result", got)
	}
	requeued, err := f.RequeueDLQTask(ctx, task.ID)
	if err != nil || requeued.Status != domain.StatusPending || requeued.Attempts != 0 || requeued.Error != "" {
		t.Fatalf("requeue: %+v, %v", requeued, err)
	}
	if rec, _, err := results.Get(ctx, task.ID); rec != nil || domain.CodeOf(err) != domain.ErrNotFound.Code {
		t.Fatalf("result after the requeue: %+v, %v; want none", rec, err)
	}
	if again := f.claimNext(t); again.ID != task.ID || again.Attempts != 1 {
		t.Fatalf("claim after the requeue: %+v", again)
	}
}

// TestNackLeavesTheDelayToOneSide: either the worker or the server chooses it.
func TestNackLeavesTheDelayToOneSide(t *testing.T) {
	ctx := context.Background()
	stores := openPebbleStoresWith(t, "exponential")
	f := &deliveryFixture{SchedulerService: NewSchedulerService(stores.tasks, nil, time.UTC, time.Now, 60, 50, 5, "exponential", 1, deliveryMaxWait)}
	task := f.held(ctx, t, 5)
	for _, delay := range []int{1, -1, deliveryMaxWait * 2} {
		_, err := f.NackTask(ctx, task.ID, deliveryWorker, deliveryTenant, coretask.Nack{Backoff: true, DelaySeconds: delay})
		if !errors.Is(err, errDelayAndBackoff) || !errors.Is(err, domain.ErrInvalidRequest) {
			t.Errorf("backoff with a delay of %d: %v, want errDelayAndBackoff", delay, err)
		}
	}
	if held, err := f.GetTask(ctx, task.ID); err != nil || held.Status != domain.StatusInProgress || held.WorkerID != deliveryWorker {
		t.Fatalf("a refused nack changed the task: %+v, %v", held, err)
	}
	returned, err := f.NackTask(ctx, task.ID, deliveryWorker, deliveryTenant, coretask.Nack{Backoff: true})
	if err != nil || returned.DeadLettered || returned.DelaySeconds != 2 { // 1 second * 2^1 attempts
		t.Fatalf("nack with backoff: %+v, %v; want the 2 seconds of the policy", returned, err)
	}
}

// TestReleaseClaims: claims nobody received go back although the caller's
// context is over, and one whose delivery ended meanwhile does not keep the
// ones after it.
func TestReleaseClaims(t *testing.T) {
	ctx := context.Background()
	f := newDeliveryFixture(t)
	claimed := []*domain.Task{f.held(ctx, t, 1), f.held(ctx, t, 1), f.held(ctx, t, 1)}
	if _, err := f.NackTask(ctx, claimed[0].ID, deliveryWorker, deliveryTenant, coretask.Nack{NotRetryable: true}); err != nil {
		t.Fatalf("nack: %v", err)
	}
	if _, err := f.Heartbeat(ctx, claimed[1].ID, deliveryWorker, deliveryTenant, 600); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	gone, cancel := context.WithCancel(ctx)
	cancel()
	f.ReleaseClaims(gone, claimed)

	for i, want := range []domain.Task{
		{Status: domain.StatusFailed, Attempts: 1},     // dead-lettered before the release
		{Status: domain.StatusInProgress, Attempts: 1}, // its worker has it: it sent a heartbeat
		{Status: domain.StatusPending, Deferrals: 1},
	} {
		got, err := f.GetTask(ctx, claimed[i].ID)
		if err != nil || got.Status != want.Status || got.Attempts != want.Attempts || got.Deferrals != want.Deferrals {
			t.Errorf("task %d after the release: %+v, %v; want %s with %d attempts and %d deferrals", i, got, err, want.Status, want.Attempts, want.Deferrals)
		}
	}
	if again := f.claimNext(t); again.ID != claimed[2].ID || again.Attempts != 1 {
		t.Fatalf("claim after the release: %+v; want task %s on its first attempt", again, claimed[2].ID)
	}
}

// TestReleaseClaimsPastTheBoundSendsTheCallback: releases use up the deferrals
// of a task as the defers of its workers do, and the producer hears of the end.
func TestReleaseClaimsPastTheBoundSendsTheCallback(t *testing.T) {
	ctx := context.Background()
	f := newDeliveryFixture(t, WithMaxDeferralsDefault(1))
	task := f.held(ctx, t, 1)
	f.ReleaseClaims(ctx, []*domain.Task{task})
	if got := f.callbacks.snapshot(); len(got) != 0 {
		t.Fatalf("the first release sent %d callbacks", len(got))
	}
	f.ReleaseClaims(ctx, []*domain.Task{f.claimNext(t)})
	if got := f.callbacks.snapshot(); len(got) != 1 || got[0].task.ID != task.ID || got[0].rec.Error != coretask.ReasonMaxDeferrals {
		t.Fatalf("callbacks %+v; want one with MAX_DEFERRALS", got)
	}
}

// TestARunEndsWithTheResultOrTheNack: only a worker that took part in the end of
// a delivery tells how long the task takes.
func TestARunEndsWithTheResultOrTheNack(t *testing.T) {
	ctx := context.Background()
	stores := openPebbleStores(t)
	f := &deliveryFixture{SchedulerService: NewSchedulerService(stores.tasks, nil, time.UTC, time.Now, 60, 50, 5, "exponential", 5, deliveryMaxWait)}
	results := NewResultsService(stores.results, nil, nil, slog.Default(), time.Now, time.UTC)
	done := domain.SubmitResultRequest{WorkerID: deliveryWorker, TenantID: deliveryTenant, Status: domain.StatusCompleted}
	runs := func() float64 {
		return metric.Process(t).Total("codeq_task_run_seconds_count", map[string]string{"command": string(deliveryCommand)})
	}
	for _, tc := range []struct {
		name string
		end  func(task *domain.Task) error
		want float64
	}{
		{"result", func(task *domain.Task) error { _, err := results.Submit(ctx, task.ID, done); return err }, 1},
		{"results of a batch", func(task *domain.Task) error {
			answers, err := results.BatchSubmit(ctx, []domain.BatchSubmitItem{{TaskID: task.ID, SubmitResultRequest: done}, {TaskID: "unknown", SubmitResultRequest: done}})
			return errors.Join(err, answers[0].Err)
		}, 1},
		{"nack", func(task *domain.Task) error {
			_, err := f.NackTask(ctx, task.ID, deliveryWorker, deliveryTenant, coretask.Nack{})
			return err
		}, 1},
		{"last nack", func(task *domain.Task) error {
			_, err := f.NackTask(ctx, task.ID, deliveryWorker, deliveryTenant, coretask.Nack{NotRetryable: true})
			return err
		}, 1},
		{"refused nack", func(task *domain.Task) error {
			if _, err := f.NackTask(ctx, task.ID, "another worker", deliveryTenant, coretask.Nack{}); err == nil {
				return errors.New("a stranger may nack the task")
			}
			return nil
		}, 0},
		{"defer", func(task *domain.Task) error {
			_, err := f.DeferTask(ctx, task.ID, deliveryWorker, deliveryTenant, 0, "")
			return err
		}, 0},
		{"abandon", func(task *domain.Task) error {
			_, err := f.Abandon(ctx, task.ID, deliveryWorker, deliveryTenant)
			return err
		}, 0},
		{"claim that reached nobody", func(task *domain.Task) error { f.ReleaseClaims(ctx, []*domain.Task{task}); return nil }, 0},
	} {
		task, before := f.held(ctx, t, 5), runs()
		if err := tc.end(task); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := runs() - before; got != tc.want {
			t.Errorf("%s: %v runs were counted, want %v", tc.name, got, tc.want)
		}
	}
}
