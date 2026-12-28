package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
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

func (expiredTasks) Heartbeat(context.Context, string, string, string, int) (coretask.Extended, error) {
	return coretask.Extended{}, domain.ErrTaskExpired
}

func (expiredTasks) Progress(context.Context, string, string, string, json.RawMessage) (bool, error) {
	return false, domain.ErrTaskExpired
}

func (expiredTasks) CancelTask(context.Context, coretask.Cancel) (coretask.Cancelled, error) {
	return coretask.Cancelled{}, domain.ErrTaskExpired
}

func (expiredTasks) Defer(context.Context, string, string, string, coretask.Deferral, coretask.Limits) (coretask.Returned, error) {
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
	svc := NewSchedulerService(expiredTasks{}, nil, nil, time.UTC, time.Now, 60, 50, 3, "fixed", 1, 900, WithCancellation(always))

	got := schedulerLeaseCalls(svc, "t-1", scopeWorker, scopeTenantA)
	_, got["get"] = svc.GetTask(ctx, "t-1")
	_, got["cancel"] = svc.CancelTask(ctx, coretask.Cancel{TaskID: "t-1", TenantID: scopeTenantA, Command: "render"})
	_, got["task to cancel"] = svc.TaskToCancel(ctx, "t-1")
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
	get    error
	finish map[string]error // by task ID
}

func (r *failingResults) RequireCurrentLeader(context.Context, string) error { return nil }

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

func (r *failingResults) FinishMany(ctx context.Context, submissions []coretask.Submission) []coretask.Finished {
	out := make([]coretask.Finished, len(submissions))
	for i, submission := range submissions {
		if err := r.finish[submission.Result.TaskID]; err != nil {
			out[i].Err = err
			continue
		}
		out[i].Task, out[i].Err = r.Finish(ctx, submission)
	}
	return out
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

// TestBatchSubmitAnswersEachItemForItself: an item that could not be stored,
// because another node leads its shard, says so and leaves its task alone. The
// others are completed.
func TestBatchSubmitAnswersEachItemForItself(t *testing.T) {
	ctx := context.Background()
	stores, items := claimedBatch(t, 3)
	refused := fmt.Errorf("save: %w", domain.ErrLeaderUnavailable)
	repo := &failingResults{ResultRepository: stores.results, finish: map[string]error{items[1].TaskID: refused}}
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
}

// TestBatchSubmitReturnsTheErrorThatStoppedEveryItem: the transport forwards
// a batch to the leader only when nothing of it was stored here.
func TestBatchSubmitReturnsTheErrorThatStoppedEveryItem(t *testing.T) {
	ctx := context.Background()
	for name, want := range map[string]*domain.Error{"nothing stored": domain.ErrLeaderUnavailable, "completion not confirmed": domain.ErrOutcomeUnknown} {
		stores, items := claimedBatch(t, 2)
		repo := &failingResults{ResultRepository: stores.results, finish: map[string]error{items[0].TaskID: want, items[1].TaskID: want}}
		invalid := domain.BatchSubmitItem{TaskID: "no-such-task", SubmitResultRequest: items[0].SubmitResultRequest}
		out, err := NewResultsService(repo, nil, nil, slog.Default(), time.Now, time.UTC).BatchSubmit(ctx, append(items, invalid))
		if !errors.Is(err, want) || len(out) != 3 {
			t.Fatalf("%s: %+v, %v; want %v", name, out, err, want)
		}
		if !errors.Is(out[0].Err, want) || !errors.Is(out[1].Err, want) || out[0].Result != nil {
			t.Fatalf("%s: items %+v; want each to carry %v", name, out[:2], want)
		}
		if !errors.Is(out[2].Err, domain.ErrTaskNotFound) {
			t.Fatalf("%s: invalid item: %v, want its own error", name, out[2].Err)
		}
	}
}

// TestARefusedItemNeverAnswersForTheBatch: with any code but the three of a node
// that failed, a batch that stored nothing has no error of its own. Of these three
// leader_unavailable comes last, because it sends the whole batch to the leader.
func TestARefusedItemNeverAnswersForTheBatch(t *testing.T) {
	stores, items := claimedBatch(t, 2)
	batch := func(first, second error) error {
		repo := &failingResults{ResultRepository: stores.results, finish: map[string]error{items[0].TaskID: first, items[1].TaskID: second}}
		out, err := NewResultsService(repo, nil, nil, slog.Default(), time.Now, time.UTC).BatchSubmit(context.Background(), items)
		if len(out) != 2 || out[0].Err == nil || out[1].Err == nil {
			t.Fatalf("items %+v; want both refused", out)
		}
		return err
	}
	ofTheNode := []string{domain.ErrInternal.Code, domain.ErrLeaderUnavailable.Code, domain.ErrOutcomeUnknown.Code}
	for _, code := range domain.ErrorCodes() {
		answer := ""
		if slices.Contains(ofTheNode, code) {
			answer = code
		}
		item := &domain.Error{Code: code, Message: "refused"}
		if first, second := batch(item, domain.ErrCancelNotRequested), batch(domain.ErrCancelNotRequested, item); domain.CodeOf(first) != answer || domain.CodeOf(second) != answer {
			t.Errorf("a batch with an item that got %s: %v, and %v in the other order; want %q", code, first, second, answer)
		}
	}
	for _, stored := range []*domain.Error{domain.ErrInternal, domain.ErrOutcomeUnknown} {
		if first, second := batch(stored, domain.ErrLeaderUnavailable), batch(domain.ErrLeaderUnavailable, stored); !errors.Is(first, stored) || !errors.Is(second, stored) {
			t.Errorf("a batch with %s in one shard and no leader in another: %v, and %v in the other order; want %[1]s", stored.Code, first, second)
		}
	}
}

// TestACompletionNeedsNoPayload: a worker with nothing to report completes its
// tasks, alone and in a batch. The record and the callback get no payload that
// nobody sent.
func TestACompletionNeedsNoPayload(t *testing.T) {
	ctx := context.Background()
	stores, items := claimedBatch(t, 3)
	for i := range items {
		items[i].SubmitResultRequest.Result = nil
	}
	callbacks := &captureCallback{}
	svc := NewResultsService(stores.results, nil, callbacks, slog.Default(), time.Now, time.UTC)

	if _, err := svc.Submit(ctx, items[0].TaskID, items[0].SubmitResultRequest); err != nil {
		t.Fatalf("a completion without a payload: %v", err)
	}
	if out, err := svc.BatchSubmit(ctx, items[1:]); err != nil || out[0].Err != nil || out[1].Err != nil {
		t.Fatalf("a batch of completions without a payload: %+v, %v", out, err)
	}
	for _, item := range items {
		rec, task, err := svc.Get(ctx, item.TaskID)
		if err != nil || task.Status != domain.StatusCompleted || rec.Status != domain.StatusCompleted || rec.Result != nil {
			t.Errorf("task %+v with the result %+v, %v; want it completed without a payload", task, rec, err)
		}
	}
	sent := callbacks.snapshot()
	if len(sent) != len(items) {
		t.Fatalf("%d callbacks, want one per task", len(sent))
	}
	for _, call := range sent {
		if call.rec.Result != nil {
			t.Errorf("the callback of %s got the payload %v", call.task.ID, call.rec.Result)
		}
	}
}

// TestBatchSubmitLooksAtTheTaskFirst: an item whose result is incomplete says
// what is wrong with its task before it says what is wrong with the result, as
// a single result does.
func TestBatchSubmitLooksAtTheTaskFirst(t *testing.T) {
	ctx := context.Background()
	stores, items := claimedBatch(t, 4)
	if _, err := stores.tasks.Defer(ctx, items[3].TaskID, scopeWorker, scopeTenantA, coretask.Deferral{}, coretask.Limits{}); err != nil {
		t.Fatalf("defer: %v", err)
	}
	for i := range items {
		items[i].SubmitResultRequest.Status = domain.StatusFailed
	}
	items[1].SubmitResultRequest.TenantID = scopeTenantB
	items[2].SubmitResultRequest.WorkerID = "another-worker"
	unknown := items[0]
	unknown.TaskID = "no-such-task"
	svc := NewResultsService(stores.results, nil, nil, slog.Default(), time.Now, time.UTC)

	wants := []error{errErrorRequired, domain.ErrTaskNotFound, domain.ErrNotLeaseOwner, domain.ErrTaskNotInProgress, domain.ErrTaskNotFound}
	out, err := svc.BatchSubmit(ctx, append(items, unknown))
	if err != nil || len(out) != len(wants) {
		t.Fatalf("batch: %+v, %v", out, err)
	}
	for i, want := range wants {
		if !errors.Is(out[i].Err, want) || out[i].Result != nil {
			t.Errorf("batch item %d: %+v, want %v", i, out[i], want)
		}
	}
	for i, item := range append(items, unknown) {
		if _, err := svc.Submit(ctx, item.TaskID, item.SubmitResultRequest); !errors.Is(err, wants[i]) {
			t.Errorf("single result %d: %v, want %v", i, err, wants[i])
		}
	}
	failing := NewResultsService(&failingResults{get: domain.ErrTaskExpired}, nil, nil, slog.Default(), time.Now, time.UTC)
	if out, err := failing.BatchSubmit(ctx, items[:1]); err != nil || !errors.Is(out[0].Err, domain.ErrTaskNotFound) {
		t.Errorf("expired task: %+v, %v; want ErrTaskNotFound", out, err)
	}
}
