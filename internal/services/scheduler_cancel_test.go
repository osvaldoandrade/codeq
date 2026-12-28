package services

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/repository"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// ADR 0019 as the services apply it: when a task can be cancelled, who hears of
// it, and which results its worker may submit.

const withdrawn = "order 4711 was withdrawn"

// always is the answer of a cluster whose nodes all know what a cancel is, and
// errNotYet the one of a cluster with an older node.
func always() error { return nil }

var errNotYet = domain.ErrFeatureUnavailable.Withf("cancellation needs a newer cluster")

// cancelOf asks to cancel task, as somebody who may.
func cancelOf(task *domain.Task) coretask.Cancel {
	return coretask.Cancel{TaskID: task.ID, TenantID: task.TenantID, Command: task.Command, Reason: withdrawn}
}

// withdrawFixture is a deliveryFixture that cancels tasks and records whom it
// tells of a request.
type withdrawFixture struct {
	*deliveryFixture
	told []*domain.Task
}

func newWithdrawFixture(t *testing.T) *withdrawFixture {
	t.Helper()
	f := &withdrawFixture{}
	f.deliveryFixture = newDeliveryFixture(t, WithCancellation(always), WithCancelNotice(func(task *domain.Task) { f.told = append(f.told, task) }))
	return f
}

func (f *withdrawFixture) cancel(t *testing.T, task *domain.Task) *domain.Task {
	t.Helper()
	cancelled, err := f.CancelTask(context.Background(), cancelOf(task))
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	return cancelled
}

// TestCancelWaitsForTheWholeCluster: until every node knows what a cancelled task
// is, a cancel is refused with the answer of the cluster and changes nothing. The
// cluster is asked each time, so the feature opens without a restart.
func TestCancelWaitsForTheWholeCluster(t *testing.T) {
	ctx := context.Background()
	var answer error = errNotYet
	for name, opts := range map[string][]SchedulerOption{
		"nobody to ask": nil,
		"not yet":       {WithCancellation(func() error { return answer })},
	} {
		f := newDeliveryFixture(t, opts...)
		task := f.held(ctx, t, 1)
		want := domain.ErrFeatureUnavailable
		if opts != nil {
			want = errNotYet
		}
		if got, err := f.CancelTask(ctx, cancelOf(task)); got != nil || !errors.Is(err, want) || !errors.Is(f.CancellationAvailable(), want) {
			t.Errorf("%s: %+v, %v, available: %v; want %v", name, got, err, f.CancellationAvailable(), want)
		}
		if got, err := f.GetTask(ctx, task.ID); err != nil || got.CancelRequestedAt != nil {
			t.Errorf("%s: the refused request is stored: %+v, %v", name, got, err)
		}
		if opts == nil {
			continue
		}
		answer = nil
		if got, err := f.CancelTask(ctx, cancelOf(task)); err != nil || got.CancelRequestedAt == nil || f.CancellationAvailable() != nil {
			t.Errorf("after the upgrade: %+v, %v, available: %v; want the request on the task", got, err, f.CancellationAvailable())
		}
	}
}

// gatedTasks answers for the leadership of a shard and knows one task. It counts
// how often somebody reads it.
type gatedTasks struct {
	repository.TaskRepository
	gate  error
	reads int
}

func (r *gatedTasks) RequireCurrentLeader(context.Context, string) error { return r.gate }

func (r *gatedTasks) Get(_ context.Context, id string) (*domain.Task, error) {
	r.reads++
	return &domain.Task{ID: id}, nil
}

// TestTheTaskToCancelComesFromItsLeader: another node may not have the task yet
// and would take it for an unknown one. It does not even look, and says who
// leads.
func TestTheTaskToCancelComesFromItsLeader(t *testing.T) {
	elsewhere := &pebblestore.NotLeaderError{LeaderURL: "http://the-leader"}
	for name, tc := range map[string]struct {
		leader error
		reads  int
	}{
		"the leader":   {nil, 1},
		"another node": {elsewhere, 0},
	} {
		repo := &gatedTasks{gate: tc.leader}
		svc := NewSchedulerService(repo, nil, nil, time.UTC, time.Now, 60, 50, 3, "fixed", 1, 900, WithCancellation(always))
		task, err := svc.TaskToCancel(context.Background(), "t-1")
		if !errors.Is(err, tc.leader) || (err == nil) != (task != nil) || repo.reads != tc.reads {
			t.Errorf("%s: %+v, %v after %d reads; want %v after %d", name, task, err, repo.reads, tc.leader, tc.reads)
		}
	}
}

// TestTheAuditTrailSaysWhyATaskWasCancelled, in the words of who asked for it.
func TestTheAuditTrailSaysWhyATaskWasCancelled(t *testing.T) {
	f := newWithdrawFixture(t)
	task := f.held(t.Context(), t, 1)
	entry := audit.Open(audit.Subject{TenantID: task.TenantID, Action: audit.TaskCancel}, true, time.Now)
	if _, err := f.CancelTask(audit.NewContext(t.Context(), entry), cancelOf(task)); err != nil {
		t.Fatal(err)
	}
	record, verdict := entry.Close(audit.Answer{})
	want := map[string]any{audit.DetailCommand: string(task.Command), audit.DetailReason: withdrawn, audit.DetailStatus: string(domain.StatusInProgress)}
	if verdict != audit.Settled || !maps.Equal(record.Detail, want) {
		t.Fatalf("verdict %d and detail %v; want %v in the commit of the request", verdict, record.Detail, want)
	}
}

func TestCancelRefusesALongReason(t *testing.T) {
	ctx := context.Background()
	f := newWithdrawFixture(t)
	task := f.held(ctx, t, 1)
	cancel := cancelOf(task)
	cancel.Reason = strings.Repeat("r", coretask.MaxCancelReason+1)
	if _, err := f.CancelTask(ctx, cancel); domain.CodeOf(err) != domain.ErrInvalidRequest.Code {
		t.Fatalf("a reason over the limit: %v", err)
	}
	if got, err := f.GetTask(ctx, task.ID); err != nil || got.CancelRequestedAt != nil || len(f.told) != 0 {
		t.Fatalf("the refused cancel left %+v, %v and told %d workers", got, err, len(f.told))
	}
}

// expectOneCallback checks that the producer heard once that task ended
// CANCELLED, with the reason of the cancel.
func (f *deliveryFixture) expectOneCallback(t *testing.T, id string) {
	t.Helper()
	got := f.callbacks.snapshot()
	if len(got) != 1 || got[0].task.ID != id || got[0].rec.TaskID != id || got[0].rec.Status != domain.StatusCancelled ||
		got[0].rec.Error != withdrawn || got[0].rec.CompletedAt.IsZero() {
		t.Fatalf("callbacks %+v; want one CANCELLED of task %s with the reason", got, id)
	}
}

// TestCancelOfAWaitingTaskSendsItsCallback, once: a repeated cancel returns the
// task and nobody hears of it. No worker is told, because none has the task.
func TestCancelOfAWaitingTaskSendsItsCallback(t *testing.T) {
	ctx := context.Background()
	f := newWithdrawFixture(t)
	task, err := f.CreateTask(ctx, deliveryCommand, `{}`, 0, "https://hook.example/done", 3, "", "", "", time.Time{}, 0, deliveryTenant)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if got := f.cancel(t, task); got.Status != domain.StatusCancelled || got.Error != withdrawn {
			t.Fatalf("the cancel answers with %+v", got)
		}
	}
	f.expectOneCallback(t, task.ID)
	if len(f.told) != 0 {
		t.Fatalf("a worker was told of %+v", f.told[0])
	}
}

// TestCancelOfAHeldTaskTellsItsWorker each time somebody asks, and the producer
// only when the task ends, however its worker gives it back.
func TestCancelOfAHeldTaskTellsItsWorker(t *testing.T) {
	ctx := context.Background()
	for name, giveBack := range map[string]func(f *withdrawFixture, id string) (coretask.Returned, error){
		"nack": func(f *withdrawFixture, id string) (coretask.Returned, error) {
			return f.NackTask(ctx, id, deliveryWorker, deliveryTenant, coretask.Nack{Reason: "boom"})
		},
		"nack that ends the attempts": func(f *withdrawFixture, id string) (coretask.Returned, error) {
			return f.NackTask(ctx, id, deliveryWorker, deliveryTenant, coretask.Nack{Reason: "boom", NotRetryable: true})
		},
		"defer": func(f *withdrawFixture, id string) (coretask.Returned, error) {
			return f.DeferTask(ctx, id, deliveryWorker, deliveryTenant, 30, "no room")
		},
		"abandon": func(f *withdrawFixture, id string) (coretask.Returned, error) {
			return f.Abandon(ctx, id, deliveryWorker, deliveryTenant)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWithdrawFixture(t)
			task := f.held(ctx, t, 3)
			for i := range 2 {
				if got := f.cancel(t, task); got.Status != domain.StatusInProgress || got.CancelRequestedAt == nil {
					t.Fatalf("the cancel answers with %+v", got)
				}
				if len(f.told) != i+1 || f.told[i].ID != task.ID || f.told[i].WorkerID != deliveryWorker || f.told[i].CancelReason != withdrawn {
					t.Fatalf("cancel %d told %+v; want the worker of the task", i+1, f.told)
				}
			}
			if told, err := f.Heartbeat(ctx, task.ID, deliveryWorker, deliveryTenant, 60); err != nil || !told {
				t.Fatalf("heartbeat: cancelRequested=%v, %v", told, err)
			}
			if told, err := f.ReportProgress(ctx, task.ID, deliveryWorker, deliveryTenant, []byte(`{"pct":1}`)); err != nil || !told {
				t.Fatalf("progress: cancelRequested=%v, %v", told, err)
			}
			if got := f.callbacks.snapshot(); len(got) != 0 {
				t.Fatalf("a callback was sent while the worker had the task: %+v", got)
			}
			if returned, err := giveBack(f, task.ID); err != nil || !returned.Cancelled || returned.DeadLettered || returned.Deferred {
				t.Fatalf("%s: %+v, %v; want the task cancelled", name, returned, err)
			}
			f.expectOneCallback(t, task.ID)
		})
	}
}

// TestReleaseOfACancelledClaimEndsTheTask: the server takes back a claim whose
// worker never got the task. If somebody has asked to cancel it by then, nobody
// gets it, and its producer hears of that.
func TestReleaseOfACancelledClaimEndsTheTask(t *testing.T) {
	ctx := context.Background()
	f := newWithdrawFixture(t)
	task := f.held(ctx, t, 3)
	f.cancel(t, task)
	f.ReleaseClaims(ctx, []*domain.Task{task})
	if got, err := f.GetTask(ctx, task.ID); err != nil || got.Status != domain.StatusCancelled {
		t.Fatalf("the task is %+v, %v", got, err)
	}
	f.expectOneCallback(t, task.ID)
}

// submitted is one way to submit a result: alone or in a batch.
type submitted struct {
	name string
	run  func(svc ResultsService, id string, req domain.SubmitResultRequest) (*domain.ResultRecord, error)
}

func bothWaysToSubmit() []submitted {
	ctx := context.Background()
	return []submitted{
		{"alone", func(svc ResultsService, id string, req domain.SubmitResultRequest) (*domain.ResultRecord, error) {
			return svc.Submit(ctx, id, req)
		}},
		{"in a batch", func(svc ResultsService, id string, req domain.SubmitResultRequest) (*domain.ResultRecord, error) {
			out, err := svc.BatchSubmit(ctx, []domain.BatchSubmitItem{{TaskID: id, SubmitResultRequest: req}})
			if err != nil {
				return nil, err
			}
			return out[0].Result, out[0].Err
		}},
	}
}

// uploadCounter counts the artifacts it is given.
type uploadCounter struct{ n int }

func (u *uploadCounter) UploadBytes(context.Context, string, string, []byte) (string, error) {
	u.n++
	return "https://storage.example/artifact", nil
}

// TestACancelledResultNeedsARequest: a worker may stop a task only when somebody
// has withdrawn it. It is told so before its artifacts are stored.
func TestACancelledResultNeedsARequest(t *testing.T) {
	ctx := context.Background()
	for _, way := range bothWaysToSubmit() {
		t.Run(way.name, func(t *testing.T) {
			stores, items := claimedBatch(t, 1)
			cb, uploads := &captureCallback{}, &uploadCounter{}
			svc := NewResultsService(stores.results, uploads, cb, slog.Default(), time.Now, time.UTC)
			id := items[0].TaskID
			stopped := domain.SubmitResultRequest{
				WorkerID: scopeWorker, TenantID: scopeTenantA, Status: domain.StatusCancelled,
				Artifacts: []domain.ArtifactIn{{Name: "log", ContentBase64: "bG9n"}},
			}
			if got, err := way.run(svc, id, stopped); got != nil || !errors.Is(err, domain.ErrCancelNotRequested) {
				t.Fatalf("without a request: %+v, %v; want ErrCancelNotRequested", got, err)
			}
			if task, err := stores.tasks.Get(ctx, id); err != nil || task.Status != domain.StatusInProgress || task.WorkerID != scopeWorker {
				t.Fatalf("the refused result changed the task: %+v, %v", task, err)
			}
			if uploads.n != 0 || len(cb.snapshot()) != 0 {
				t.Fatalf("the refused result stored %d artifacts and sent %d callbacks", uploads.n, len(cb.snapshot()))
			}

			if _, err := stores.tasks.CancelTask(ctx, coretask.Cancel{TaskID: id, TenantID: scopeTenantA, Command: "render", Reason: withdrawn}); err != nil {
				t.Fatal(err)
			}
			got, err := way.run(svc, id, stopped)
			if err != nil || got.Status != domain.StatusCancelled || got.Error != withdrawn {
				t.Fatalf("after a request: %+v, %v; want CANCELLED with the reason of the cancel", got, err)
			}
			if calls := cb.snapshot(); len(calls) != 1 || calls[0].rec.Status != domain.StatusCancelled || calls[0].rec.Error != withdrawn {
				t.Fatalf("callbacks %+v; want one CANCELLED with the reason", calls)
			}
		})
	}
}

// TestAWorkerSettlesACancelledTaskAsItLikes: it may have finished the work
// before it heard, and its result counts. What it says about a stop wins over
// the reason of the cancel.
func TestAWorkerSettlesACancelledTaskAsItLikes(t *testing.T) {
	ctx := context.Background()
	for _, way := range bothWaysToSubmit() {
		for _, tc := range []struct {
			req       domain.SubmitResultRequest
			wantError string
		}{
			{domain.SubmitResultRequest{Status: domain.StatusCompleted, Result: map[string]any{"ok": true}}, ""},
			{domain.SubmitResultRequest{Status: domain.StatusFailed, Error: "boom"}, "boom"},
			{domain.SubmitResultRequest{Status: domain.StatusCancelled, Error: "stopped after step 3"}, "stopped after step 3"},
		} {
			stores, items := claimedBatch(t, 1)
			cb := &captureCallback{}
			svc := NewResultsService(stores.results, nil, cb, slog.Default(), time.Now, time.UTC)
			id := items[0].TaskID
			if _, err := stores.tasks.CancelTask(ctx, coretask.Cancel{TaskID: id, TenantID: scopeTenantA, Command: "render", Reason: withdrawn}); err != nil {
				t.Fatal(err)
			}
			tc.req.WorkerID, tc.req.TenantID = scopeWorker, scopeTenantA
			got, err := way.run(svc, id, tc.req)
			if err != nil || got.Status != tc.req.Status || got.Error != tc.wantError {
				t.Errorf("%s %s: %+v, %v", tc.req.Status, way.name, got, err)
				continue
			}
			task, err := stores.tasks.Get(ctx, id)
			if err != nil || task.Status != tc.req.Status || task.Error != tc.wantError || task.CancelRequestedAt == nil || task.CancelReason != withdrawn {
				t.Errorf("%s %s: the task is %+v, %v", tc.req.Status, way.name, task, err)
			}
			if calls := cb.snapshot(); len(calls) != 1 || calls[0].rec.Status != tc.req.Status || calls[0].rec.Error != tc.wantError {
				t.Errorf("%s %s: callbacks %+v", tc.req.Status, way.name, calls)
			}
		}
	}
}
