package services

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// SchedulerService creates, leases and administers tasks. Its errors carry
// the codes of pkg/domain; an error without a code is a failure of the
// server.
type SchedulerService interface {
	CreateTask(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, maxAttempts int, idempotencyKey, deduplicationKey, taskID string, runAt time.Time, delaySeconds int, tenantID string) (*domain.Task, error)
	ClaimTask(ctx context.Context, workerID string, commands []domain.Command, leaseSeconds int, waitSeconds int, tenantID string) (*domain.Task, bool, error)
	// ClaimManyTasks pops up to max tasks in one round-trip when the
	// underlying repo supports batched claim (Pebble does via Phase 7's
	// ClaimMany). Falls back to looping ClaimTask for repos that don't.
	// Returns the claimed tasks in pop order; may return fewer than max
	// (or nil) if the queue emptied. waitSeconds=0 — caller controls
	// polling for the batch path.
	ClaimManyTasks(ctx context.Context, workerID string, commands []domain.Command, leaseSeconds int, max int, tenantID string) ([]*domain.Task, error)
	// Heartbeat, ReportProgress, Abandon and NackTask are the lease-holder
	// operations. The holder is workerID inside tenantID (ADR 0018 rule 2).
	// They fail with, in this order: domain.ErrTaskNotFound for an unknown
	// task and for a task of another tenant, domain.ErrTaskNotInProgress for
	// a task nobody holds, and domain.ErrNotLeaseOwner for a task another
	// worker holds.
	Heartbeat(ctx context.Context, taskID, workerID, tenantID string, extendSeconds int) error
	// ReportProgress stores the progress value the lease holder reports for
	// an in-progress task. It is validated by the caller.
	ReportProgress(ctx context.Context, taskID, workerID, tenantID string, progress json.RawMessage) error
	Abandon(ctx context.Context, taskID, workerID, tenantID string) error
	NackTask(ctx context.Context, taskID, workerID, tenantID string, delaySeconds int, reason string) (int, bool, error)
	GetTask(ctx context.Context, id string) (*domain.Task, error)
	// AdminQueues counts the queue entries of one tenant.
	AdminQueues(ctx context.Context, tenantID string) (map[string]any, error)
	QueueStats(ctx context.Context, cmd domain.Command, tenantID string) (*domain.QueueStats, error)
	ListTasks(ctx context.Context, cmd domain.Command, tenantID string, state domain.QueueState, limit int, cursor string) (*domain.TaskPage, error)
	// RequeueDLQTask moves one dead-lettered task back to the ready queue
	// as a fresh run (ADR 0009).
	RequeueDLQTask(ctx context.Context, taskID string) (*domain.Task, error)
	// RequeueDLQ requeues up to limit tasks of a (cmd, tenant) dead-letter
	// queue. limit 0 means DefaultDLQRequeueLimit; a limit outside
	// 1..MaxDLQRequeueLimit fails with domain.ErrInvalidRequeueLimit.
	RequeueDLQ(ctx context.Context, cmd domain.Command, tenantID string, limit int) (*domain.DLQRequeue, error)
	// DeleteTask removes a task that is not in progress (ADR 0009).
	DeleteTask(ctx context.Context, taskID string) error

	// CleanupExpired removes up to limit finished tasks of one tenant whose
	// retention ended at or before `before` (now when zero). A `before`
	// later than now fails with domain.ErrCleanupBeforeInFuture.
	CleanupExpired(ctx context.Context, tenantID string, limit int, before time.Time) (int, error)
}

// batchClaimer is the optional repo interface implemented by Pebble's
// TaskRepository (Phase 7). Redis-backed repos don't implement it and
// fall back to the loop in ClaimManyTasks.
type batchClaimer interface {
	ClaimMany(ctx context.Context, workerID string, commands []domain.Command, leaseSeconds int, max int, inspectLimit int, maxAttemptsDefault int, tenantID string) ([]*domain.Task, error)
}

// WebhookPolicy decides whether the server may call a URL a client supplied:
// the webhook of a task or the callback URL of a subscription. It returns a
// typed error for a destination the operator's outbound policy refuses.
// internal/webhookpolicy implements it.
type WebhookPolicy interface {
	Check(rawURL string) error
}

// SchedulerOption sets an optional collaborator of the scheduler service.
type SchedulerOption func(*schedulerService)

// WithWebhookPolicy makes the scheduler refuse a create whose webhook the
// outbound policy does not allow. Without it only the URL shape is checked.
func WithWebhookPolicy(policy WebhookPolicy) SchedulerOption {
	return func(s *schedulerService) { s.webhooks = policy }
}

// WithLimits makes the scheduler refuse a delay or a lease over the declared
// limits. Without it neither is bounded.
func WithLimits(l limits.Limits) SchedulerOption {
	return func(s *schedulerService) { s.limits = l }
}

type schedulerService struct {
	repo                repository.TaskRepository
	notifier            NotifierService
	callback            ResultCallbackService
	webhooks            WebhookPolicy
	limits              limits.Limits
	tz                  *time.Location
	now                 func() time.Time
	defaultLease        int
	requeueInspectLimit int
	maxAttemptsDefault  int
	backoffMaxSeconds   int
}

// NewSchedulerService builds the scheduler over the task repository.
func NewSchedulerService(repo repository.TaskRepository, notifier NotifierService, callback ResultCallbackService, tz *time.Location, now func() time.Time, defaultLease, inspectLimit, maxAttemptsDefault int, backoffPolicy string, backoffBaseSeconds int, backoffMaxSeconds int, opts ...SchedulerOption) SchedulerService {
	if maxAttemptsDefault <= 0 {
		maxAttemptsDefault = 5
	}
	if backoffMaxSeconds <= 0 {
		backoffMaxSeconds = 900
	}
	s := &schedulerService{
		repo:                repo,
		notifier:            notifier,
		callback:            callback,
		tz:                  tz,
		now:                 now,
		defaultLease:        defaultLease,
		requeueInspectLimit: inspectLimit,
		maxAttemptsDefault:  maxAttemptsDefault,
		backoffMaxSeconds:   backoffMaxSeconds,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// checkWebhook applies the outbound policy to the webhook of a new task.
// validateCreate has already required an absolute http(s) URL; the policy
// adds what the operator restricts beyond that.
func (s *schedulerService) checkWebhook(webhook string) error {
	if webhook == "" || s.webhooks == nil {
		return nil
	}
	return s.webhooks.Check(webhook)
}

// refused marks the span of a request that fails with err and returns err.
// The span carries the code, which is the same for every request that fails
// in the same way.
func refused(span trace.Span, err error) error {
	span.SetStatus(codes.Error, domain.CodeOf(err))
	return err
}

// expiredIsUnknown reports a task past its deadline as an unknown task. Only
// a create says that a task expired; to every other request the task no
// longer exists, whether the sweep has removed it yet or not.
func expiredIsUnknown(err error) error {
	if errors.Is(err, domain.ErrTaskExpired) {
		return domain.ErrTaskNotFound
	}
	return err
}

// Requests the scheduler refuses with invalid_request, besides the ones
// pkg/domain names.
var (
	errInvalidWebhook  = domain.ErrInvalidRequest.Withf("invalid 'webhook' (use an absolute http or https URL)")
	errCommandRequired = domain.ErrInvalidRequest.Withf("'command' is required")
	errWorkerRequired  = domain.ErrInvalidRequest.Withf("workerId is required")
)

// validateCreate rejects a create the scheduler must not enqueue: an empty
// command, a webhook that is not an absolute http(s) URL, a malformed task ID,
// or two keys that would each decide what the create does.
//
// It does not hold the command to domain.ValidCommand. Whoever takes a new
// command from a client does: the HTTP handlers, the producer stream and the
// schedule service. A schedule stored before that rule still creates its
// tasks here.
func validateCreate(cmd domain.Command, webhook, idempotencyKey, deduplicationKey, taskID string) error {
	if strings.TrimSpace(string(cmd)) == "" {
		return errCommandRequired
	}
	if webhook != "" {
		u, err := url.Parse(webhook)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return errInvalidWebhook
		}
	}
	if idempotencyKey != "" && deduplicationKey != "" {
		return domain.ErrDeduplicationWithIdempotency
	}
	return validateTaskID(idempotencyKey, deduplicationKey, taskID)
}

// validateTaskID rejects a client-chosen ID that is malformed or combined
// with another create key. An empty ID means the server chooses one.
func validateTaskID(idempotencyKey, deduplicationKey, taskID string) error {
	if taskID == "" {
		return nil
	}
	if !domain.ValidTaskID(taskID) {
		return domain.ErrInvalidTaskID
	}
	if idempotencyKey != "" {
		return domain.ErrTaskIDWithIdempotency
	}
	if deduplicationKey != "" {
		return domain.ErrTaskIDWithDeduplication
	}
	return nil
}

// visibleAt is when a new task becomes claimable: runAt wins over
// delaySeconds, and the zero time means immediately. Both are held to the
// declared limit, also when runAt wins.
func (s *schedulerService) visibleAt(runAt time.Time, delaySeconds int) (time.Time, error) {
	if runAt.IsZero() && delaySeconds <= 0 {
		return time.Time{}, nil
	}
	now := s.now()
	if err := s.limits.Delay(delaySeconds, runAt, now); err != nil {
		return time.Time{}, err
	}
	if !runAt.IsZero() {
		return runAt, nil
	}
	return now.Add(time.Duration(delaySeconds) * time.Second), nil
}

// CreateTask validates and enqueues a task, or returns the task an
// idempotency or deduplication key resolves to.
func (s *schedulerService) CreateTask(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, maxAttempts int, idempotencyKey, deduplicationKey, taskID string, runAt time.Time, delaySeconds int, tenantID string) (*domain.Task, error) {
	ctx, span := otel.Tracer("codeq/scheduler").Start(ctx, "codeq.task.create",
		trace.WithAttributes(
			attribute.String("codeq.command", string(cmd)),
			attribute.Int("codeq.priority", priority),
			attribute.Bool("codeq.has_webhook", strings.TrimSpace(webhook) != ""),
			attribute.Bool("codeq.has_idempotency_key", strings.TrimSpace(idempotencyKey) != ""),
			attribute.String("codeq.tenant_id", tenantID),
		),
	)
	defer span.End()
	if deduplicationKey != "" {
		// Set only when present: an attribute in the start options costs an
		// allocation on every create, including the ones without a key.
		span.SetAttributes(attribute.Bool("codeq.has_deduplication_key", true))
	}

	if err := validateCreate(cmd, webhook, idempotencyKey, deduplicationKey, taskID); err != nil {
		return nil, refused(span, err)
	}
	if err := s.checkWebhook(webhook); err != nil {
		return nil, refused(span, err)
	}
	visibleAt, err := s.visibleAt(runAt, delaySeconds)
	if err != nil {
		return nil, refused(span, err)
	}
	if maxAttempts <= 0 {
		maxAttempts = s.maxAttemptsDefault
	}

	task, ready, err := s.repo.EnqueueWithReady(ctx, cmd, payload, priority, webhook, maxAttempts, idempotencyKey, deduplicationKey, taskID, visibleAt, tenantID)
	if err != nil {
		span.RecordError(err)
		return nil, refused(span, err)
	}
	span.SetAttributes(attribute.String("codeq.task_id", task.ID))
	if s.notifier != nil && ready {
		// `ready` is true only when this insert transitioned the priority queue from 0→1
		// (immediate tasks only). The signal comes from the LPush result inside the enqueue
		// pipeline, so we no longer pay a separate LLEN RTT on the create hot path.
		// Only subscriptions of the task's tenant are notified.
		s.notifier.NotifyQueueReady(ctx, cmd, tenantID)
	}
	return task, nil
}

// ClaimManyTasks dispatches to repo.ClaimMany when the backend supports
// it (Pebble), or falls back to looping ClaimTask. The fast path packs
// up to `max` claims into one Pebble batch with one commit. Single-RTT
// regardless of N, which is what makes Phase 6 Q2's worker batch
// actually faster instead of just structurally batched.
func (s *schedulerService) ClaimManyTasks(ctx context.Context, workerID string, commands []domain.Command, leaseSeconds int, max int, tenantID string) ([]*domain.Task, error) {
	if workerID == "" {
		return nil, errWorkerRequired
	}
	if err := s.limits.ClaimLease(leaseSeconds); err != nil {
		return nil, err
	}
	if max <= 0 {
		return nil, nil
	}
	if len(commands) == 0 {
		commands = []domain.Command{domain.CmdGenerateMaster, domain.CmdGenerateCreative}
	}
	if leaseSeconds <= 0 {
		leaseSeconds = s.defaultLease
	}
	if bc, ok := s.repo.(batchClaimer); ok {
		tasks, err := bc.ClaimMany(ctx, workerID, commands, leaseSeconds, max, s.requeueInspectLimit, s.maxAttemptsDefault, tenantID)
		for _, t := range tasks {
			metrics.TaskClaimedTotal.WithLabelValues(string(t.Command)).Inc()
		}
		return tasks, err
	}
	// Fallback: loop ClaimTask (no batch optimisation on this backend).
	out := make([]*domain.Task, 0, max)
	for range max {
		t, ok, err := s.repo.Claim(ctx, workerID, commands, leaseSeconds, s.requeueInspectLimit, s.maxAttemptsDefault, tenantID)
		if err != nil {
			return out, err
		}
		if !ok || t == nil {
			break
		}
		metrics.TaskClaimedTotal.WithLabelValues(string(t.Command)).Inc()
		out = append(out, t)
	}
	return out, nil
}

func (s *schedulerService) ClaimTask(ctx context.Context, workerID string, commands []domain.Command, leaseSeconds int, waitSeconds int, tenantID string) (*domain.Task, bool, error) {
	if workerID == "" {
		return nil, false, errWorkerRequired
	}
	if err := s.limits.ClaimLease(leaseSeconds); err != nil {
		return nil, false, err
	}
	if len(commands) == 0 {
		commands = []domain.Command{domain.CmdGenerateMaster, domain.CmdGenerateCreative}
	}
	if leaseSeconds <= 0 {
		leaseSeconds = s.defaultLease
	}
	if waitSeconds <= 0 {
		task, ok, err := s.repo.Claim(ctx, workerID, commands, leaseSeconds, s.requeueInspectLimit, s.maxAttemptsDefault, tenantID)
		if ok && task != nil {
			metrics.TaskClaimedTotal.WithLabelValues(string(task.Command)).Inc()
		}
		return task, ok, err
	}
	if waitSeconds > 30 {
		waitSeconds = 30
	}
	deadline := time.Now().Add(time.Duration(waitSeconds) * time.Second)
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		task, ok, err := s.repo.Claim(ctx, workerID, commands, leaseSeconds, s.requeueInspectLimit, s.maxAttemptsDefault, tenantID)
		if err != nil || ok {
			if ok && task != nil {
				metrics.TaskClaimedTotal.WithLabelValues(string(task.Command)).Inc()
			}
			return task, ok, err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, false, nil
		}
		sleep := 250 * time.Millisecond
		if remaining < sleep {
			sleep = remaining
		}
		timer.Reset(sleep)
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-timer.C:
		}
	}
}

// Heartbeat extends the lease workerID of tenantID holds on a task.
func (s *schedulerService) Heartbeat(ctx context.Context, taskID, workerID, tenantID string, extendSeconds int) error {
	if err := s.limits.ExtendLease(extendSeconds); err != nil {
		return err
	}
	if extendSeconds <= 0 {
		extendSeconds = s.defaultLease
	}
	return expiredIsUnknown(s.repo.Heartbeat(ctx, taskID, workerID, tenantID, extendSeconds))
}

// ReportProgress passes the validated progress value to the repository.
func (s *schedulerService) ReportProgress(ctx context.Context, taskID, workerID, tenantID string, progress json.RawMessage) error {
	return expiredIsUnknown(s.repo.Progress(ctx, taskID, workerID, tenantID, progress))
}

// Abandon gives a task workerID of tenantID holds back to the ready queue.
func (s *schedulerService) Abandon(ctx context.Context, taskID, workerID, tenantID string) error {
	return expiredIsUnknown(s.repo.Abandon(ctx, taskID, workerID, tenantID))
}

// NackTask counts a failed attempt of a task workerID of tenantID holds and
// requeues it after delaySeconds, or dead-letters it and sends its callback.
func (s *schedulerService) NackTask(ctx context.Context, taskID, workerID, tenantID string, delaySeconds int, reason string) (int, bool, error) {
	if workerID == "" {
		return 0, false, errWorkerRequired
	}
	// The read snapshots the task for the callback and refuses early what it
	// can judge, so it comes behind the leader gate, like the repository's
	// own. It reports an expired task before the tenant can be compared, so
	// that one case is left to the repository, which compares the tenant
	// first: an expired task of another tenant is not found.
	if err := s.repo.RequireCurrentLeader(ctx, taskID); err != nil {
		return 0, false, err
	}
	t, err := s.repo.Get(ctx, taskID)
	switch {
	case errors.Is(err, domain.ErrTaskExpired):
		t = nil
	case err != nil:
		return 0, false, err
	default:
		if err := leaseHolderMay(t, workerID, tenantID); err != nil {
			return 0, false, err
		}
	}
	delaySeconds = min(max(delaySeconds, 0), s.backoffMaxSeconds)
	attempts, terminal, err := s.repo.Nack(ctx, taskID, workerID, tenantID, delaySeconds, s.maxAttemptsDefault, reason)
	if err != nil {
		return attempts, terminal, expiredIsUnknown(err)
	}
	if terminal {
		s.sendDeadLetterCallback(ctx, t, reason)
	}
	return attempts, terminal, nil
}

// leaseHolderMay reports why workerID of tenantID may not act on t as its
// lease holder, with the errors of the repository and in the same order: the
// tenant, then the status, then the worker.
func leaseHolderMay(t *domain.Task, workerID, tenantID string) error {
	switch {
	case t.TenantID != tenantID:
		return domain.ErrTaskNotFound
	case t.Status != domain.StatusInProgress:
		return domain.ErrTaskNotInProgress
	case t.WorkerID != workerID:
		return domain.ErrNotLeaseOwner
	}
	return nil
}

// sendDeadLetterCallback sends the result callback of a task its last nack
// dead-lettered. t is the task as read before the nack; nil sends nothing.
func (s *schedulerService) sendDeadLetterCallback(ctx context.Context, t *domain.Task, reason string) {
	if s.callback == nil || t == nil {
		return
	}
	if reason == "" {
		reason = "MAX_ATTEMPTS"
	}
	rec := domain.ResultRecord{
		TaskID:      t.ID,
		Status:      domain.StatusFailed,
		Error:       reason,
		CompletedAt: s.now().In(s.tz),
	}
	s.callback.Send(context.WithoutCancel(ctx), *t, rec)
}

func (s *schedulerService) GetTask(ctx context.Context, id string) (*domain.Task, error) {
	task, err := s.repo.Get(ctx, id)
	return task, expiredIsUnknown(err)
}

// AdminQueues counts the queue entries of one tenant.
func (s *schedulerService) AdminQueues(ctx context.Context, tenantID string) (map[string]any, error) {
	return s.repo.AdminQueues(ctx, tenantID)
}

func (s *schedulerService) QueueStats(ctx context.Context, cmd domain.Command, tenantID string) (*domain.QueueStats, error) {
	return s.repo.QueueStats(ctx, cmd, tenantID)
}

const (
	// DefaultTaskListLimit is the page size of a task listing that sets none.
	DefaultTaskListLimit = 100
	// MaxTaskListLimit bounds a page: every task carries its payload.
	MaxTaskListLimit = 500
)

// ListTasks validates the listing request and pages the repository.
func (s *schedulerService) ListTasks(ctx context.Context, cmd domain.Command, tenantID string, state domain.QueueState, limit int, cursor string) (*domain.TaskPage, error) {
	if strings.TrimSpace(string(cmd)) == "" {
		return nil, errCommandRequired
	}
	if _, err := domain.ParseQueueState(string(state)); err != nil {
		return nil, err
	}
	if limit == 0 {
		limit = DefaultTaskListLimit
	}
	if limit < 1 || limit > MaxTaskListLimit {
		return nil, domain.ErrInvalidListLimit
	}
	return s.repo.ListTasks(ctx, cmd, tenantID, state, limit, cursor)
}

// CleanupExpired removes finished tasks of one tenant past their retention.
// The cutoff may not lie in the future: that would end the retention of
// finished tasks early. The sweep across tenants is the reaper's, never a
// caller's.
func (s *schedulerService) CleanupExpired(ctx context.Context, tenantID string, limit int, before time.Time) (int, error) {
	now := s.now()
	if before.IsZero() {
		before = now
	}
	if before.After(now) {
		return 0, domain.ErrCleanupBeforeInFuture
	}
	if limit <= 0 {
		limit = 1000
	}
	return s.repo.CleanupFinished(ctx, tenantID, limit, before)
}

const (
	// DefaultDLQRequeueLimit is the number of tasks a bulk requeue moves
	// when the caller sets no limit.
	DefaultDLQRequeueLimit = 100
	// MaxDLQRequeueLimit bounds one bulk requeue call. The repository
	// commits in small chunks; this caps how long one HTTP call runs.
	MaxDLQRequeueLimit = 1000
)

// RequeueDLQTask requeues one dead-lettered task and wakes the workers
// subscribed to its command.
func (s *schedulerService) RequeueDLQTask(ctx context.Context, taskID string) (*domain.Task, error) {
	task, err := s.repo.RequeueDLQTask(ctx, taskID)
	if err != nil {
		return nil, expiredIsUnknown(err)
	}
	s.notifyReady(ctx, task.Command, task.TenantID)
	return task, nil
}

// RequeueDLQ validates the request, requeues one page of the dead-letter
// queue and wakes the subscribed workers when anything moved.
func (s *schedulerService) RequeueDLQ(ctx context.Context, cmd domain.Command, tenantID string, limit int) (*domain.DLQRequeue, error) {
	if strings.TrimSpace(string(cmd)) == "" {
		return nil, errCommandRequired
	}
	if limit == 0 {
		limit = DefaultDLQRequeueLimit
	}
	if limit < 1 || limit > MaxDLQRequeueLimit {
		return nil, domain.ErrInvalidRequeueLimit
	}
	out, err := s.repo.RequeueDLQ(ctx, cmd, tenantID, limit)
	if err != nil {
		return nil, err
	}
	if out.Requeued > 0 {
		s.notifyReady(ctx, cmd, tenantID)
	}
	return out, nil
}

// DeleteTask deletes a task that is not in progress.
func (s *schedulerService) DeleteTask(ctx context.Context, taskID string) error {
	return expiredIsUnknown(s.repo.DeleteTask(ctx, taskID))
}

// notifyReady tells the subscriptions of tenantID that cmd has ready tasks.
func (s *schedulerService) notifyReady(ctx context.Context, cmd domain.Command, tenantID string) {
	if s.notifier != nil {
		s.notifier.NotifyQueueReady(ctx, cmd, tenantID)
	}
}
