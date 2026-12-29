package services

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/internal/observability/tracing"
	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// ResultsService stores the results workers submit. Its errors carry the
// codes of pkg/domain; an error without a code is a failure of the server.
type ResultsService interface {
	// Submit stores the result of a task and completes it. It is a
	// lease-holder operation and fails like the others: see
	// SchedulerService.Heartbeat.
	Submit(ctx context.Context, taskID string, req domain.SubmitResultRequest) (*domain.ResultRecord, error)
	// Get returns a task and its result. A task that has none yet comes back
	// with an error that has the code of domain.ErrNotFound.
	Get(ctx context.Context, taskID string) (*domain.ResultRecord, *domain.Task, error)
	// BatchSubmit answers for every item. It also returns an error when
	// storage or replication kept every valid item from being completed;
	// each of those items carries it too.
	BatchSubmit(ctx context.Context, items []domain.BatchSubmitItem) ([]domain.BatchSubmitResponse, error)
}

type resultsService struct {
	repo     repository.ResultRepository
	callback ResultCallbackService
	logger   *slog.Logger
	now      func() time.Time
	loc      *time.Location
}

// NewResultsService returns the service that takes the results of tasks and reads them.
func NewResultsService(repo repository.ResultRepository, callback ResultCallbackService, logger *slog.Logger, now func() time.Time, loc *time.Location) ResultsService {
	return &resultsService{repo: repo, callback: callback, logger: logger, now: now, loc: loc}
}

// Submit stores the result of a task and finishes it. Whether it may is
// decided from the task as stored, so the task is read behind the leader gate.
func (s *resultsService) Submit(ctx context.Context, taskID string, req domain.SubmitResultRequest) (*domain.ResultRecord, error) {
	if err := s.repo.RequireCurrentLeader(ctx, taskID); err != nil {
		return nil, err
	}
	task, err := s.repo.GetTask(ctx, taskID)
	if err != nil {
		return nil, expiredIsUnknown(err)
	}
	// A lease belongs to a worker inside a tenant (ADR 0018 rule 2). A task
	// of another tenant answers as an unknown task does, before its trace
	// context, worker or status is read.
	if task.TenantID != req.TenantID {
		return nil, domain.ErrTaskNotFound
	}

	taskCtx := tracing.ContextWithRemoteParent(ctx, task.TraceParent, task.TraceState)
	taskCtx, span := otel.Tracer("codeq/results").Start(taskCtx, "codeq.task.submit_result",
		trace.WithAttributes(
			attribute.String("codeq.task_id", taskID),
			attribute.String("codeq.command", string(task.Command)),
			attribute.String("codeq.tenant_id", task.TenantID),
			attribute.String("codeq.submit.status", string(req.Status)),
		),
	)
	defer span.End()

	if err := submitterMay(task, req.WorkerID, req.Status); err != nil {
		return nil, refused(span, err)
	}

	if err := validateOutcome(req); err != nil {
		return nil, refused(span, err)
	}

	rec := domain.ResultRecord{
		TaskID:      taskID,
		Status:      req.Status,
		Result:      req.Result,
		Error:       req.Error,
		Artifacts:   keptArtifacts(req.Artifacts),
		CompletedAt: s.now().In(s.loc),
	}
	// The task may be somebody else's by now. The store looks again before it
	// writes.
	traceParent, traceState := tracing.TraceContextStrings(taskCtx)
	finished, err := s.repo.Finish(taskCtx, coretask.Submission{
		WorkerID: req.WorkerID, TenantID: req.TenantID, Result: rec, TraceParent: traceParent, TraceState: traceState,
	})
	if err != nil {
		span.RecordError(err)
		return nil, refused(span, expiredIsUnknown(err))
	}
	rec = coretask.SettledResult(finished.Task, rec)

	countResult(finished.Task, rec)

	if s.callback != nil && !finished.CallbackStored {
		s.callback.Send(context.WithoutCancel(taskCtx), *task, rec)
	}

	return &rec, nil
}

// countResult counts a task that ended with the result of its worker.
func countResult(t *domain.Task, result domain.ResultRecord) {
	command, status := metrics.Command(t.Command), string(result.Status)
	reason := ""
	if result.Status == domain.StatusFailed {
		reason = coretask.ReasonFailedResult
	}
	metrics.TaskCompletedTotal.WithLabelValues(command, status, reason).Inc()
	if d := result.CompletedAt.Sub(t.CreatedAt).Seconds(); d >= 0 {
		metrics.TaskProcessingLatencySeconds.WithLabelValues(command, status).Observe(d)
	}
	countRun(t, result.CompletedAt)
}

// countRun counts the time that a worker had t until it ended the delivery.
func countRun(t *domain.Task, ended time.Time) {
	if d, known := coretask.RunTime(t, ended); known {
		metrics.TaskRunSeconds.WithLabelValues(metrics.Command(t.Command)).Observe(d.Seconds())
	}
}

// Results that are refused for what they say.
var (
	errErrorRequired  = domain.ErrInvalidRequest.Withf("'error' is required when 'status' is FAILED")
	errInvalidStatus  = domain.ErrInvalidRequest.Withf("invalid 'status' (use COMPLETED, FAILED or CANCELLED)")
	errNumberTooLarge = domain.ErrInvalidRequest.Withf("invalid 'result' (a number in it is larger than 1.7976931348623157e308)")
)

// keptArtifacts returns the artifacts as the result keeps them, in the order of
// the request. One without a link is left out.
func keptArtifacts(artifacts []domain.ArtifactIn) []domain.ArtifactOut {
	kept := make([]domain.ArtifactOut, 0, len(artifacts))
	for _, a := range artifacts {
		if a.URL != "" {
			kept = append(kept, domain.ArtifactOut(a))
		}
	}
	return kept
}

// validateOutcome checks that a result carries what its status requires, and
// that whoever reads it can.
func validateOutcome(req domain.SubmitResultRequest) error {
	if !fitsDouble(req.Result) {
		return errNumberTooLarge
	}
	switch req.Status {
	case domain.StatusCompleted:
		// Its payload is optional. A worker with nothing to report has done the
		// task all the same, and after a refusal it would be done again.
	case domain.StatusFailed:
		if strings.TrimSpace(req.Error) == "" {
			return errErrorRequired
		}
	case domain.StatusCancelled:
		// Whoever asked for the cancel has said why.
	default:
		return errInvalidStatus
	}
	return nil
}

// fitsDouble reports whether a float64 can hold every number in value, if only
// roughly. Most JSON decoders fail on one that it cannot, and with it on the
// whole answer or callback that has the result.
func fitsDouble(value any) bool {
	switch v := value.(type) {
	case json.Number:
		_, err := v.Float64()
		return err == nil
	case []any:
		for _, item := range v {
			if !fitsDouble(item) {
				return false
			}
		}
	case map[string]any:
		for _, item := range v {
			if !fitsDouble(item) {
				return false
			}
		}
	}
	return true
}

// Get returns a task and its result. A task that ended without one, for example because
// its last delivery came back or its lease ran out, will not get one, so the result says
// how the task ended, like the callback does.
func (s *resultsService) Get(ctx context.Context, taskID string) (*domain.ResultRecord, *domain.Task, error) {
	task, res, err := s.repo.GetTaskAndResult(ctx, taskID)
	if errors.Is(err, domain.ErrNotFound) && task != nil && task.Status.Finished() && task.ResultKey == "" {
		end := coretask.EndRecord(task)
		return &end, task, nil
	}
	if err != nil {
		return nil, task, expiredIsUnknown(err)
	}
	return res, task, nil
}

// BatchSubmit stores the results of several tasks and completes them.
//
// Every item has its own answer. The error is for the batch: it is set when no
// result was stored and this node failed on one, never because items were refused.
func (s *resultsService) BatchSubmit(ctx context.Context, items []domain.BatchSubmitItem) ([]domain.BatchSubmitResponse, error) {
	responses := make([]domain.BatchSubmitResponse, len(items))
	submissions := make([]coretask.Submission, 0, len(items))
	positions := make([]int, 0, len(items)) // of each submission in items
	now := s.now().In(s.loc)
	traceParent, traceState := tracing.TraceContextStrings(ctx)
	for i, item := range items {
		responses[i].TaskID = item.TaskID
		req := item.SubmitResultRequest
		err := namedWorker(req.WorkerID)
		if err == nil {
			err = validateOutcome(req)
		}
		if err != nil {
			responses[i].Err = s.invalidItem(ctx, item, err)
			continue
		}
		submissions = append(submissions, coretask.Submission{WorkerID: req.WorkerID, TenantID: req.TenantID, Result: domain.ResultRecord{
			TaskID:      item.TaskID,
			Status:      req.Status,
			Result:      req.Result,
			Error:       req.Error,
			Artifacts:   keptArtifacts(req.Artifacts),
			CompletedAt: now,
		}, TraceParent: traceParent, TraceState: traceState})
		positions = append(positions, i)
	}
	if len(submissions) == 0 {
		return responses, nil
	}

	completed := 0
	var failure error // of this node, which answers for a batch it stored nothing of
	callbackCtx := context.WithoutCancel(ctx)
	for j, finished := range s.repo.FinishMany(ctx, submissions) {
		if err := expiredIsUnknown(finished.Err); err != nil {
			responses[positions[j]].Err = err
			// A batch without a leader is sent to the new one, all of it. One of which
			// something may be stored is not, so any other failure comes first.
			if nodeFailed(err) && (failure == nil || errors.Is(failure, domain.ErrLeaderUnavailable)) {
				failure = err
			}
			continue
		}
		completed++
		submissions[j].Result = coretask.SettledResult(finished.Task, submissions[j].Result)
		responses[positions[j]].Result = &submissions[j].Result
		countResult(finished.Task, submissions[j].Result)
		if s.callback != nil && !finished.CallbackStored {
			s.callback.Send(callbackCtx, *finished.Task, submissions[j].Result)
		}
	}
	if completed > 0 {
		return responses, nil
	}
	return responses, failure
}

// nodeFailed reports an error that has nothing to do with the result it is the
// answer to: this node could not store it, or cannot say whether it did. Any other
// error refuses the one result, for what it says or for the state of its task.
func nodeFailed(err error) bool {
	switch domain.CodeOf(err) {
	case domain.ErrInternal.Code, domain.ErrLeaderUnavailable.Code, domain.ErrOutcomeUnknown.Code:
		return true
	default:
		return false
	}
}

// submitterMay reports why workerID may not finish t, a task of its tenant, with
// status.
func submitterMay(t *domain.Task, workerID string, status domain.TaskStatus) error {
	if err := namedWorker(workerID); err != nil {
		return err
	}
	if err := coretask.SubmitterMay(t, workerID); err != nil {
		return err
	}
	return coretask.OutcomeMay(t, status)
}

// invalidItem is the answer to an item that names no worker, or whose result
// says less than its status requires. What is wrong with the task comes first,
// as in Submit. The read only chooses between refusals and decides no write, so
// it needs no leader gate.
func (s *resultsService) invalidItem(ctx context.Context, item domain.BatchSubmitItem, invalid error) error {
	task, err := s.repo.GetTask(ctx, item.TaskID)
	if err != nil {
		return expiredIsUnknown(err)
	}
	if task.TenantID != item.SubmitResultRequest.TenantID {
		return domain.ErrTaskNotFound
	}
	if err := submitterMay(task, item.SubmitResultRequest.WorkerID, item.SubmitResultRequest.Status); err != nil {
		return err
	}
	return invalid
}
