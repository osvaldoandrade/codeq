package services

import (
	"context"
	"fmt"
	"log/slog"
	"path"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/internal/observability/tracing"
	"github.com/osvaldoandrade/codeq/internal/providers"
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
	// Get returns a task and its result. A task without a result comes back
	// with an error that has the code of domain.ErrNotFound.
	Get(ctx context.Context, taskID string) (*domain.ResultRecord, *domain.Task, error)
	// BatchSubmit answers for every item. It also returns an error when
	// storage or replication kept every valid item from being completed;
	// each of those items carries it too.
	BatchSubmit(ctx context.Context, items []domain.BatchSubmitItem) ([]domain.BatchSubmitResponse, error)
}

type resultsService struct {
	repo     repository.ResultRepository
	uploader providers.Uploader
	callback ResultCallbackService
	logger   *slog.Logger
	now      func() time.Time
	loc      *time.Location
}

func NewResultsService(repo repository.ResultRepository, uploader providers.Uploader, callback ResultCallbackService, logger *slog.Logger, now func() time.Time, loc *time.Location) ResultsService {
	return &resultsService{repo: repo, uploader: uploader, callback: callback, logger: logger, now: now, loc: loc}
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

	if err := submitterMay(task, req.WorkerID); err != nil {
		return nil, refused(span, err)
	}

	var outs []domain.ArtifactOut
	var outsMu sync.Mutex

	// First pass: collect artifacts to upload and existing artifacts with URLs
	var toUpload []domain.ArtifactIn
	for _, a := range req.Artifacts {
		if a.URL != "" {
			outsMu.Lock()
			outs = append(outs, domain.ArtifactOut{Name: a.Name, URL: a.URL})
			outsMu.Unlock()
			continue
		}
		if a.ContentBase64 == "" {
			continue
		}
		toUpload = append(toUpload, a)
	}

	// Second pass: decode and upload artifacts concurrently (max 5 concurrent uploads)
	if len(toUpload) > 0 {
		sem := make(chan struct{}, 5)
		var wg sync.WaitGroup
		var uploadErr error
		var errMu sync.Mutex

		for _, a := range toUpload {
			wg.Add(1)
			go func(artifact domain.ArtifactIn) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()

				if uploadErr != nil {
					return
				}

				data, err := s.repo.DecodeBase64(artifact.ContentBase64)
				if err != nil {
					errMu.Lock()
					if uploadErr == nil {
						span.RecordError(err)
						uploadErr = domain.ErrInvalidRequest.Withf("artifact %q: 'contentBase64' is not valid base64", artifact.Name)
					}
					errMu.Unlock()
					return
				}

				objPath := path.Join("results", taskID, artifact.Name)
				url, err := s.uploader.UploadBytes(taskCtx, objPath, artifact.ContentType, data)
				if err != nil {
					errMu.Lock()
					if uploadErr == nil {
						span.RecordError(err)
						uploadErr = fmt.Errorf("artifact %s upload: %w", artifact.Name, err)
					}
					errMu.Unlock()
					return
				}

				outsMu.Lock()
				outs = append(outs, domain.ArtifactOut{Name: artifact.Name, URL: url})
				outsMu.Unlock()
			}(a)
		}

		wg.Wait()
		if uploadErr != nil {
			return nil, refused(span, uploadErr)
		}
	}

	if err := validateOutcome(req); err != nil {
		return nil, refused(span, err)
	}

	rec := domain.ResultRecord{
		TaskID:      taskID,
		Status:      req.Status,
		Result:      req.Result,
		Error:       req.Error,
		Artifacts:   outs,
		CompletedAt: s.now().In(s.loc),
	}
	if err := s.repo.SaveResult(taskCtx, rec, task.Command, task.TenantID); err != nil {
		span.RecordError(err)
		return nil, refused(span, expiredIsUnknown(err))
	}

	if err := s.repo.UpdateTaskOnComplete(taskCtx, taskID, task.Command, task.TenantID, req.Status, req.Error); err != nil {
		span.RecordError(err)
		return nil, refused(span, expiredIsUnknown(err))
	}

	reason := ""
	if req.Status == domain.StatusFailed {
		reason = coretask.ReasonFailedResult
	}
	metrics.TaskCompletedTotal.WithLabelValues(string(task.Command), string(req.Status), reason).Inc()
	if d := rec.CompletedAt.Sub(task.CreatedAt).Seconds(); d >= 0 {
		metrics.TaskProcessingLatencySeconds.WithLabelValues(string(task.Command), string(req.Status)).Observe(d)
	}

	if s.callback != nil {
		s.callback.Send(context.WithoutCancel(taskCtx), *task, rec)
	}

	return &rec, nil
}

// submitterMay reports why workerID may not complete t, with the errors of
// the other lease-holder operations. The caller has compared the tenant. An
// empty workerID skips the comparison of the worker.
func submitterMay(t *domain.Task, workerID string) error {
	if t.Status != domain.StatusInProgress {
		return domain.ErrTaskNotInProgress
	}
	if t.WorkerID != "" && workerID != "" && t.WorkerID != workerID {
		return domain.ErrNotLeaseOwner
	}
	return nil
}

// Results that say less than their status requires.
var (
	errResultRequired = domain.ErrInvalidRequest.Withf("'result' is required when 'status' is COMPLETED")
	errErrorRequired  = domain.ErrInvalidRequest.Withf("'error' is required when 'status' is FAILED")
	errInvalidStatus  = domain.ErrInvalidRequest.Withf("invalid 'status' (use COMPLETED or FAILED)")
)

// validateOutcome checks that a result carries what its status requires.
func validateOutcome(req domain.SubmitResultRequest) error {
	switch req.Status {
	case domain.StatusCompleted:
		if req.Result == nil {
			return errResultRequired
		}
	case domain.StatusFailed:
		if strings.TrimSpace(req.Error) == "" {
			return errErrorRequired
		}
	default:
		return errInvalidStatus
	}
	return nil
}

// Get returns a task and its result.
func (s *resultsService) Get(ctx context.Context, taskID string) (*domain.ResultRecord, *domain.Task, error) {
	task, res, err := s.repo.GetTaskAndResult(ctx, taskID)
	if err != nil {
		return nil, task, expiredIsUnknown(err)
	}
	return res, task, nil
}

// BatchSubmit optimizes batch result submissions by batching Redis operations
func (s *resultsService) BatchSubmit(ctx context.Context, items []domain.BatchSubmitItem) ([]domain.BatchSubmitResponse, error) {
	if len(items) == 0 {
		return []domain.BatchSubmitResponse{}, nil
	}

	responses := make([]domain.BatchSubmitResponse, len(items))

	// Collect the IDs of the tasks this node may decide about
	taskIDs, err := s.submittable(ctx, items, responses)
	if err != nil {
		return responses, err
	}

	// Batch fetch all tasks in a single pipelined operation (RTT: 1)
	tasks, err := s.repo.GetTasksBatch(ctx, taskIDs)
	if err != nil {
		// On batch fetch error, fall back to individual submissions
		for i, item := range items {
			rec, err := s.Submit(ctx, item.TaskID, item.SubmitResultRequest)
			responses[i] = domain.BatchSubmitResponse{TaskID: item.TaskID, Result: rec, Err: err}
		}
		return responses, nil
	}

	// Validate all tasks and collect results
	// Use indexMap to track original item index for each valid result
	resultRecords := make([]domain.ResultRecord, 0, len(items))
	taskCompletions := make([]domain.TaskCompleteUpdate, 0, len(items))
	taskDeletes := make([]domain.TaskDeleteInfo, 0, len(items))
	indexMap := make([]int, 0, len(items)) // Maps result index back to item index

	now := s.now().In(s.loc)

	for i, item := range items {
		if responses[i].Err != nil {
			continue // refused by the leader gate
		}
		req := item.SubmitResultRequest

		// A task of another tenant answers as an unknown task does.
		task, ok := tasks[item.TaskID]
		if !ok || task.TenantID != req.TenantID {
			responses[i] = domain.BatchSubmitResponse{TaskID: item.TaskID, Err: domain.ErrTaskNotFound}
			continue
		}
		err := submitterMay(task, req.WorkerID)
		if err == nil {
			err = validateOutcome(req)
		}
		if err != nil {
			responses[i] = domain.BatchSubmitResponse{TaskID: item.TaskID, Err: err}
			continue
		}

		// Create result record
		rec := domain.ResultRecord{
			TaskID:      item.TaskID,
			Status:      req.Status,
			Result:      req.Result,
			Error:       req.Error,
			Artifacts:   []domain.ArtifactOut{},
			CompletedAt: now,
		}

		resultRecords = append(resultRecords, rec)
		taskCompletions = append(taskCompletions, domain.TaskCompleteUpdate{
			ID:       item.TaskID,
			Status:   req.Status,
			ErrorMsg: req.Error,
		})
		taskDeletes = append(taskDeletes, domain.TaskDeleteInfo{
			ID:       item.TaskID,
			Command:  task.Command,
			TenantID: task.TenantID,
		})
		indexMap = append(indexMap, i) // Track original index
	}

	// Batch save all results. Pass cmd+tenant from the corresponding taskDeletes
	// entry (built in lockstep with resultRecords) so the sharded wrapper routes
	// directly to the right shard instead of fanning out per record.
	//
	// Only a task whose result was stored is completed below. The error of an
	// item says what happened to its task, so a refused one is left in progress
	// for the worker to submit again.
	saved := 0
	var saveErr error
	for i, rec := range resultRecords {
		td := taskDeletes[i]
		if err := s.repo.SaveResult(ctx, rec, td.Command, td.TenantID); err != nil {
			saveErr = expiredIsUnknown(err)
			responses[indexMap[i]] = domain.BatchSubmitResponse{TaskID: items[indexMap[i]].TaskID, Err: saveErr}
			continue
		}
		resultRecords[saved], taskCompletions[saved], indexMap[saved] = rec, taskCompletions[i], indexMap[i]
		saved++
	}
	if saved == 0 {
		return responses, saveErr
	}
	resultRecords, taskCompletions, indexMap = resultRecords[:saved], taskCompletions[:saved], indexMap[:saved]

	// Batch update tasks (RTT: 1 for all task updates)
	if err := s.repo.BatchUpdateTasksOnComplete(ctx, taskCompletions); err != nil {
		err = expiredIsUnknown(err)
		for i := range taskCompletions {
			responses[indexMap[i]] = domain.BatchSubmitResponse{TaskID: items[indexMap[i]].TaskID, Err: err}
		}
		return responses, err
	}

	// inprog removal + lease deletion are part of BatchUpdateTasksOnComplete's
	// TxPipeline (kept atomic to avoid resurrection by the claim-time requeue probe).

	// Populate successful responses
	for i := range resultRecords {
		origIdx := indexMap[i]
		responses[origIdx] = domain.BatchSubmitResponse{
			TaskID: items[origIdx].TaskID,
			Result: &resultRecords[i],
		}
	}

	// Webhook fan-out for each successful submission (parity with Submit's
	// callback hook). Send is fire-and-forget internally, so this stays
	// cheap on the response path.
	if s.callback != nil {
		callbackCtx := context.WithoutCancel(ctx)
		for i := range resultRecords {
			task, ok := tasks[items[indexMap[i]].TaskID]
			if !ok || task == nil {
				continue
			}
			s.callback.Send(callbackCtx, *task, resultRecords[i])
		}
	}

	return responses, nil
}

// submittable passes every item of a batch through the leader gate of its
// task and returns the IDs that passed. A refused item gets the gate's error
// as its response, so the items of a group led elsewhere do not hold back
// those of the groups this node leads. When no item passed it returns the
// first refusal.
func (s *resultsService) submittable(ctx context.Context, items []domain.BatchSubmitItem, responses []domain.BatchSubmitResponse) ([]string, error) {
	ids := make([]string, 0, len(items))
	var refused error
	for i, item := range items {
		if err := s.repo.RequireCurrentLeader(ctx, item.TaskID); err != nil {
			responses[i] = domain.BatchSubmitResponse{TaskID: item.TaskID, Err: err}
			if refused == nil {
				refused = err
			}
			continue
		}
		ids = append(ids, item.TaskID)
	}
	if len(ids) == 0 {
		return nil, refused
	}
	return ids, nil
}
