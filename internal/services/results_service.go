package services

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/internal/observability/tracing"
	"github.com/osvaldoandrade/codeq/internal/providers"
	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

type ResultsService interface {
	Submit(ctx context.Context, taskID string, req domain.SubmitResultRequest) (*domain.ResultRecord, error)
	Get(ctx context.Context, taskID string) (*domain.ResultRecord, *domain.Task, error)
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
	// A lease belongs to a worker inside a tenant (ADR 0018 rule 2). A task
	// of another tenant answers as an unknown task does, before its trace
	// context, worker or status is read.
	if err != nil || task.TenantID != req.TenantID {
		return nil, errors.New("task not found")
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

	if task.WorkerID != "" && req.WorkerID != "" && task.WorkerID != req.WorkerID {
		span.SetStatus(codes.Error, "not-owner")
		return nil, errors.New("not-owner")
	}
	if task.Status != domain.StatusInProgress {
		span.SetStatus(codes.Error, "not-in-progress")
		return nil, errors.New("not-in-progress")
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
						uploadErr = fmt.Errorf("artifact %s base64 decode: %w", artifact.Name, err)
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
			span.SetStatus(codes.Error, uploadErr.Error())
			return nil, uploadErr
		}
	}

	switch req.Status {
	case domain.StatusCompleted:
		if req.Result == nil {
			span.SetStatus(codes.Error, "result required")
			return nil, errors.New("result required when status=COMPLETED")
		}
	case domain.StatusFailed:
		if strings.TrimSpace(req.Error) == "" {
			span.SetStatus(codes.Error, "error required")
			return nil, errors.New("error required when status=FAILED")
		}
	default:
		span.SetStatus(codes.Error, "invalid status")
		return nil, errors.New("invalid status")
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
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}

	if err := s.repo.UpdateTaskOnComplete(taskCtx, taskID, task.Command, task.TenantID, req.Status, req.Error); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, err
	}

	metrics.TaskCompletedTotal.WithLabelValues(string(task.Command), string(req.Status)).Inc()
	if d := rec.CompletedAt.Sub(task.CreatedAt).Seconds(); d >= 0 {
		metrics.TaskProcessingLatencySeconds.WithLabelValues(string(task.Command), string(req.Status)).Observe(d)
	}

	if s.callback != nil {
		s.callback.Send(context.WithoutCancel(taskCtx), *task, rec)
	}

	return &rec, nil
}

func (s *resultsService) Get(ctx context.Context, taskID string) (*domain.ResultRecord, *domain.Task, error) {
	task, res, err := s.repo.GetTaskAndResult(ctx, taskID)
	if err != nil {
		// Handle case where task exists but result doesn't
		if task != nil {
			return nil, task, errors.New("result not found")
		}
		return nil, nil, errors.New("task not found")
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
			if err != nil {
				responses[i] = domain.BatchSubmitResponse{TaskID: item.TaskID, Error: err.Error()}
			} else {
				responses[i] = domain.BatchSubmitResponse{TaskID: item.TaskID, Result: rec}
			}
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
		if responses[i].Error != "" {
			continue // refused by the leader gate
		}
		req := item.SubmitResultRequest

		// A task of another tenant answers as an unknown task does.
		task, ok := tasks[item.TaskID]
		if !ok || task.TenantID != req.TenantID {
			responses[i] = domain.BatchSubmitResponse{TaskID: item.TaskID, Error: "task not found"}
			continue
		}

		// Validate worker ownership
		if task.WorkerID != "" && req.WorkerID != "" && task.WorkerID != req.WorkerID {
			responses[i] = domain.BatchSubmitResponse{TaskID: item.TaskID, Error: "not-owner"}
			continue
		}

		// Validate task status
		if task.Status != domain.StatusInProgress {
			responses[i] = domain.BatchSubmitResponse{TaskID: item.TaskID, Error: "not-in-progress"}
			continue
		}

		// Validate result status and fields
		switch req.Status {
		case domain.StatusCompleted:
			if req.Result == nil {
				responses[i] = domain.BatchSubmitResponse{TaskID: item.TaskID, Error: "result required when status=COMPLETED"}
				continue
			}
		case domain.StatusFailed:
			if strings.TrimSpace(req.Error) == "" {
				responses[i] = domain.BatchSubmitResponse{TaskID: item.TaskID, Error: "error required when status=FAILED"}
				continue
			}
		default:
			responses[i] = domain.BatchSubmitResponse{TaskID: item.TaskID, Error: "invalid status"}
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
	for i, rec := range resultRecords {
		td := taskDeletes[i]
		if err := s.repo.SaveResult(ctx, rec, td.Command, td.TenantID); err != nil {
			responses[indexMap[i]] = domain.BatchSubmitResponse{TaskID: items[indexMap[i]].TaskID, Error: err.Error()}
		}
	}

	// Batch update tasks (RTT: 1 for all task updates)
	if len(taskCompletions) > 0 {
		if err := s.repo.BatchUpdateTasksOnComplete(ctx, taskCompletions); err != nil {
			// Mark all as failed
			for i := range taskCompletions {
				responses[indexMap[i]].Error = err.Error()
				responses[indexMap[i]].Result = nil
			}
			return responses, err
		}
	}

	// inprog removal + lease deletion are part of BatchUpdateTasksOnComplete's
	// TxPipeline (kept atomic to avoid resurrection by the claim-time requeue probe).

	// Populate successful responses
	for i := range resultRecords {
		origIdx := indexMap[i]
		if responses[origIdx].Error == "" {
			responses[origIdx] = domain.BatchSubmitResponse{
				TaskID: items[origIdx].TaskID,
				Result: &resultRecords[i],
			}
		}
	}

	// Webhook fan-out for each successful submission (parity with Submit's
	// callback hook). Send is fire-and-forget internally, so this stays
	// cheap on the response path.
	if s.callback != nil {
		callbackCtx := context.WithoutCancel(ctx)
		for i := range resultRecords {
			origIdx := indexMap[i]
			if responses[origIdx].Error != "" {
				continue
			}
			task, ok := tasks[items[origIdx].TaskID]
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
			responses[i] = domain.BatchSubmitResponse{TaskID: item.TaskID, Error: err.Error()}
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
