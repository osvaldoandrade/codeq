package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// expiredTasks answers every request for a task as storage does for a task
// past its deadline.
type expiredTasks struct{ repository.TaskRepository }

func (expiredTasks) RequireCurrentLeader(context.Context, string) error { return nil }

func (expiredTasks) Get(context.Context, string) (*domain.Task, error) {
	return nil, domain.ErrTaskExpired
}

func (expiredTasks) Heartbeat(context.Context, string, string, string, int) error {
	return domain.ErrTaskExpired
}

func (expiredTasks) Progress(context.Context, string, string, string, json.RawMessage) error {
	return domain.ErrTaskExpired
}

func (expiredTasks) Defer(context.Context, string, string, string, int, coretask.Limits) (coretask.Returned, error) {
	return coretask.Returned{}, domain.ErrTaskExpired
}

func (expiredTasks) Nack(context.Context, string, string, string, coretask.Nack, coretask.Limits) (coretask.Returned, error) {
	return coretask.Returned{}, domain.ErrTaskExpired
}

func (expiredTasks) RequeueDLQTask(context.Context, string) (*domain.Task, error) {
	return nil, domain.ErrTaskExpired
}

func (expiredTasks) DeleteTask(context.Context, string) error { return domain.ErrTaskExpired }

func (expiredTasks) EnqueueWithReady(context.Context, domain.Command, string, int, string, int, string, string, string, time.Time, string) (*domain.Task, bool, error) {
	return nil, false, domain.ErrTaskExpired
}

// TestOnlyACreateSaysThatATaskExpired: a stored task past its deadline is no
// task to every request but the create that names it.
func TestOnlyACreateSaysThatATaskExpired(t *testing.T) {
	ctx := context.Background()
	svc := NewSchedulerService(expiredTasks{}, nil, nil, time.UTC, time.Now, 60, 50, 3, "fixed", 1, 900)

	got := schedulerLeaseCalls(svc, "t-1", scopeWorker, scopeTenantA)
	_, got["get"] = svc.GetTask(ctx, "t-1")
	_, got["requeue"] = svc.RequeueDLQTask(ctx, "t-1")
	got["delete"] = svc.DeleteTask(ctx, "t-1")
	for op, err := range got {
		if domain.CodeOf(err) != domain.ErrTaskNotFound.Code {
			t.Errorf("%s of an expired task: %v, want %v", op, err, domain.ErrTaskNotFound)
		}
	}
	if _, err := svc.CreateTask(ctx, "render", `{}`, 0, "", 3, "", "", "t-1", time.Time{}, 0, scopeTenantA); !errors.Is(err, domain.ErrTaskExpired) {
		t.Errorf("create: %v, want ErrTaskExpired", err)
	}
}

// failingResults fails the calls it has an error for and passes the rest on.
type failingResults struct {
	repository.ResultRepository
	get, complete error
	gate, save    map[string]error // by task
}

func (r *failingResults) RequireCurrentLeader(_ context.Context, id string) error { return r.gate[id] }

func (r *failingResults) GetTask(ctx context.Context, id string) (*domain.Task, error) {
	if r.get != nil {
		return nil, r.get
	}
	return r.ResultRepository.GetTask(ctx, id)
}

func (r *failingResults) GetTaskAndResult(ctx context.Context, id string) (*domain.Task, *domain.ResultRecord, error) {
	if r.get != nil {
		return nil, nil, r.get
	}
	return r.ResultRepository.GetTaskAndResult(ctx, id)
}

func (r *failingResults) SaveResult(ctx context.Context, rec domain.ResultRecord, cmd domain.Command, tenantID string) error {
	if err := r.save[rec.TaskID]; err != nil {
		return err
	}
	return r.ResultRepository.SaveResult(ctx, rec, cmd, tenantID)
}

func (r *failingResults) BatchUpdateTasksOnComplete(ctx context.Context, updates []domain.TaskCompleteUpdate) error {
	if r.complete != nil {
		return r.complete
	}
	return r.ResultRepository.BatchUpdateTasksOnComplete(ctx, updates)
}

// TestResultsReportAStorageFailureAsOne: a disk that fails is no missing task.
// A worker that is told so would drop a result it could still deliver.
func TestResultsReportAStorageFailureAsOne(t *testing.T) {
	ctx := context.Background()
	disk := errors.New("pebble: input/output error")
	svc := NewResultsService(&failingResults{get: disk}, nil, nil, slog.Default(), time.Now, time.UTC)

	_, submitErr := svc.Submit(ctx, "t-1", domain.SubmitResultRequest{Status: domain.StatusCompleted, Result: map[string]any{}})
	_, _, getErr := svc.Get(ctx, "t-1")
	for op, err := range map[string]error{"submit": submitErr, "get": getErr} {
		if !errors.Is(err, disk) || domain.CodeOf(err) != domain.ErrInternal.Code {
			t.Errorf("%s: %v (code %q), want the failure of the disk as internal", op, err, domain.CodeOf(err))
		}
	}

	for op, get := range map[string]error{"expired": domain.ErrTaskExpired, "unknown": domain.ErrTaskNotFound} {
		svc := NewResultsService(&failingResults{get: get}, nil, nil, slog.Default(), time.Now, time.UTC)
		if _, _, err := svc.Get(ctx, "t-1"); domain.CodeOf(err) != domain.ErrTaskNotFound.Code {
			t.Errorf("%s task: %v, want %v", op, err, domain.ErrTaskNotFound)
		}
	}
}

// claimedBatch returns n tasks held by scopeWorker, the items that complete
// them, and the stores they live in.
func claimedBatch(t *testing.T, n int) (pebbleStores, []domain.BatchSubmitItem) {
	t.Helper()
	ctx := context.Background()
	stores := openPebbleStores(t)
	items := make([]domain.BatchSubmitItem, n)
	for i := range items {
		if _, err := stores.tasks.Enqueue(ctx, "render", fmt.Sprintf(`{"n":%d}`, i), 0, "", 3, "", "", "", time.Time{}, scopeTenantA); err != nil {
			t.Fatal(err)
		}
		task, ok, err := stores.tasks.Claim(ctx, scopeWorker, []domain.Command{"render"}, 60, 50, 3, scopeTenantA)
		if err != nil || !ok {
			t.Fatalf("claim: ok=%v err=%v", ok, err)
		}
		items[i] = domain.BatchSubmitItem{TaskID: task.ID, SubmitResultRequest: domain.SubmitResultRequest{
			WorkerID: scopeWorker, TenantID: scopeTenantA, Status: domain.StatusCompleted, Result: map[string]any{"ok": true},
		}}
	}
	return stores, items
}

// TestBatchSubmitCompletesOnlyStoredResults: an item that was refused, at the
// leader gate or while its result was stored, says that nothing happened to
// its task, so the task is not completed with the others.
func TestBatchSubmitCompletesOnlyStoredResults(t *testing.T) {
	ctx := context.Background()
	for name, refuse := range map[string]func(repo *failingResults, refusal map[string]error){
		"at the leader gate": func(repo *failingResults, refusal map[string]error) { repo.gate = refusal },
		"while saving":       func(repo *failingResults, refusal map[string]error) { repo.save = refusal },
	} {
		t.Run(name, func(t *testing.T) {
			stores, items := claimedBatch(t, 3)
			repo := &failingResults{ResultRepository: stores.results}
			refuse(repo, map[string]error{items[1].TaskID: fmt.Errorf("refused: %w", domain.ErrLeaderUnavailable)})
			cb := &captureCallback{}
			svc := NewResultsService(repo, nil, cb, slog.Default(), time.Now, time.UTC)

			out, err := svc.BatchSubmit(ctx, items)
			if err != nil || len(out) != 3 {
				t.Fatalf("batch: %+v, %v", out, err)
			}
			for i, want := range []domain.TaskStatus{domain.StatusCompleted, domain.StatusInProgress, domain.StatusCompleted} {
				task, err := stores.tasks.Get(ctx, items[i].TaskID)
				if err != nil || task.Status != want {
					t.Fatalf("task %d is %+v (%v), want %s", i, task, err, want)
				}
				if stored := want == domain.StatusCompleted; out[i].TaskID != items[i].TaskID || (out[i].Err == nil) != stored || (out[i].Result != nil) != stored {
					t.Fatalf("answer %d is %+v for a task that is %s", i, out[i], want)
				}
			}
			if !errors.Is(out[1].Err, domain.ErrLeaderUnavailable) {
				t.Fatalf("refused item: %v, want its own error", out[1].Err)
			}
			for _, call := range cb.snapshot() {
				if call.task.ID == items[1].TaskID {
					t.Fatal("a callback was sent for the refused item")
				}
			}
			if got := len(cb.snapshot()); got != 2 {
				t.Fatalf("%d callbacks, want one per stored result", got)
			}
		})
	}
}

// TestBatchSubmitReturnsTheErrorThatStoppedEveryItem: the transport forwards
// a batch to the leader only when nothing of it was stored here.
func TestBatchSubmitReturnsTheErrorThatStoppedEveryItem(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		failure func(items []domain.BatchSubmitItem) failingResults
		want    *domain.Error
	}{
		"no result stored": {func(items []domain.BatchSubmitItem) failingResults {
			return failingResults{save: map[string]error{items[0].TaskID: domain.ErrLeaderUnavailable, items[1].TaskID: domain.ErrLeaderUnavailable}}
		}, domain.ErrLeaderUnavailable},
		"completion not confirmed": {func([]domain.BatchSubmitItem) failingResults {
			return failingResults{complete: domain.ErrOutcomeUnknown}
		}, domain.ErrOutcomeUnknown},
	} {
		stores, items := claimedBatch(t, 2)
		repo := tc.failure(items)
		repo.ResultRepository = stores.results
		invalid := domain.BatchSubmitItem{TaskID: "no-such-task", SubmitResultRequest: items[0].SubmitResultRequest}
		out, err := NewResultsService(&repo, nil, nil, slog.Default(), time.Now, time.UTC).BatchSubmit(ctx, append(items, invalid))
		if !errors.Is(err, tc.want) || len(out) != 3 {
			t.Fatalf("%s: %+v, %v; want %v", name, out, err, tc.want)
		}
		if !errors.Is(out[0].Err, tc.want) || !errors.Is(out[1].Err, tc.want) || out[0].Result != nil {
			t.Fatalf("%s: items %+v; want each to carry %v", name, out[:2], tc.want)
		}
		if !errors.Is(out[2].Err, domain.ErrTaskNotFound) {
			t.Fatalf("%s: invalid item: %v, want its own error", name, out[2].Err)
		}
	}
}

// TestBatchSubmitRefusedAtTheGate: when this node leads the group of no item,
// the batch has the error of the gate, which the transport forwards.
func TestBatchSubmitRefusedAtTheGate(t *testing.T) {
	stores, items := claimedBatch(t, 2)
	repo := &failingResults{ResultRepository: stores.results, gate: map[string]error{
		items[0].TaskID: domain.ErrLeaderUnavailable, items[1].TaskID: domain.ErrLeaderUnavailable,
	}}
	out, err := NewResultsService(repo, nil, nil, slog.Default(), time.Now, time.UTC).BatchSubmit(context.Background(), items)
	if !errors.Is(err, domain.ErrLeaderUnavailable) || len(out) != 2 {
		t.Fatalf("batch: %+v, %v; want the refusal of the gate", out, err)
	}
	for i, answer := range out {
		if answer.TaskID != items[i].TaskID || !errors.Is(answer.Err, domain.ErrLeaderUnavailable) || answer.Result != nil {
			t.Errorf("item %d: %+v, want the refusal of the gate", i, answer)
		}
	}
}
