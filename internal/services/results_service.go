package services

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path"
	"path/filepath"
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

	if err := submitterMay(task, req.WorkerID, req.Status); err != nil {
		return nil, refused(span, err)
	}

	var outs []domain.ArtifactOut
	var outsMu sync.Mutex

	// First pass: collect artifacts to upload and existing artifacts with URLs
	var toUpload []domain.ArtifactIn
	var objPaths []string // of toUpload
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
		objPath, err := artifactPath(taskID, a.Name)
		if err != nil {
			return nil, refused(span, err)
		}
		toUpload = append(toUpload, a)
		objPaths = append(objPaths, objPath)
	}

	// Second pass: decode and upload artifacts concurrently (max 5 concurrent uploads)
	if len(toUpload) > 0 {
		sem := make(chan struct{}, 5)
		var wg sync.WaitGroup
		var uploadErr error
		var errMu sync.Mutex

		for i, a := range toUpload {
			wg.Add(1)
			go func(artifact domain.ArtifactIn, objPath string) {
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
			}(a, objPaths[i])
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
	// Uploads take time, and the task may be somebody else's by now. The store
	// looks again before it writes.
	finished, err := s.repo.Finish(taskCtx, coretask.Submission{WorkerID: req.WorkerID, TenantID: req.TenantID, Result: rec})
	if err != nil {
		span.RecordError(err)
		return nil, refused(span, expiredIsUnknown(err))
	}
	rec = coretask.SettledResult(finished, rec)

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

// Results that are refused for what they say.
var (
	errErrorRequired  = domain.ErrInvalidRequest.Withf("'error' is required when 'status' is FAILED")
	errInvalidStatus  = domain.ErrInvalidRequest.Withf("invalid 'status' (use COMPLETED, FAILED or CANCELLED)")
	errNumberTooLarge = domain.ErrInvalidRequest.Withf("invalid 'result' (a number in it is larger than 1.7976931348623157e308)")
)

// artifactPath returns where the content of an inline artifact is stored, in the
// directory of its result. The name is cleaned, so /log.txt and ./log.txt are both
// log.txt there. A name that leaves the directory, that is empty then or that no
// file can have is refused.
func artifactPath(taskID, name string) (string, error) {
	inside := path.Join(".", name) // relative, so that a leading ".." stays visible
	if _, err := filepath.Localize(inside); err != nil || inside == "." {
		return "", domain.ErrInvalidRequest.Withf("artifact %q: invalid 'name' (use a path that stays with the result, like logs/out.txt)", name)
	}
	return "results/" + taskID + "/" + inside, nil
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

// Get returns a task and its result.
func (s *resultsService) Get(ctx context.Context, taskID string) (*domain.ResultRecord, *domain.Task, error) {
	task, res, err := s.repo.GetTaskAndResult(ctx, taskID)
	if err != nil {
		return nil, task, expiredIsUnknown(err)
	}
	return res, task, nil
}

// BatchSubmit stores the results of several tasks and completes them.
func (s *resultsService) BatchSubmit(ctx context.Context, items []domain.BatchSubmitItem) ([]domain.BatchSubmitResponse, error) {
	responses := make([]domain.BatchSubmitResponse, len(items))
	submissions := make([]coretask.Submission, 0, len(items))
	positions := make([]int, 0, len(items)) // of each submission in items
	now := s.now().In(s.loc)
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
			Artifacts:   []domain.ArtifactOut{},
			CompletedAt: now,
		}})
		positions = append(positions, i)
	}
	if len(submissions) == 0 {
		return responses, nil
	}

	completed := 0
	var failure error // the first one that is not about the item
	callbackCtx := context.WithoutCancel(ctx)
	for j, finished := range s.repo.FinishMany(ctx, submissions) {
		response := &responses[positions[j]]
		if finished.Err != nil {
			response.Err = expiredIsUnknown(finished.Err)
			if failure == nil && !deliveryEnded(response.Err) {
				failure = response.Err
			}
			continue
		}
		completed++
		submissions[j].Result = coretask.SettledResult(finished.Task, submissions[j].Result)
		response.Result = &submissions[j].Result
		if s.callback != nil {
			s.callback.Send(callbackCtx, *finished.Task, submissions[j].Result)
		}
	}
	if completed > 0 {
		return responses, nil
	}
	return responses, failure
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
