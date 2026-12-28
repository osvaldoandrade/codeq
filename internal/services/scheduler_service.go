package services

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/core/limits"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/observability/tracing"
	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// SchedulerService creates, leases and administers tasks. Its errors carry
// the codes of pkg/domain; an error without a code is a failure of the
// server.
type SchedulerService interface {
	CreateTask(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, maxAttempts int, idempotencyKey, deduplicationKey, taskID string, runAt time.Time, delaySeconds int, tenantID string) (*domain.Task, error)
	// ClaimTask claims one task. When there is none it waits up to
	// waitSeconds (at most 30) for one, and reports false if none came.
	ClaimTask(ctx context.Context, workerID string, commands []domain.Command, leaseSeconds int, waitSeconds int, tenantID string) (*domain.Task, bool, error)
	// AwaitTask is ClaimTask that waits for as long as the caller says: until
	// wait ends. The claim itself runs under ctx, so the end of the wait
	// never interrupts one that is about to commit, and AwaitTask looks for
	// a task at least once. It returns nil when wait ended first.
	AwaitTask(ctx, wait context.Context, workerID string, commands []domain.Command, leaseSeconds int, tenantID string) (*domain.Task, error)
	// AwaitManyTasks is ClaimManyTasks that waits like AwaitTask for the
	// first task. It does not wait for the batch to fill.
	AwaitManyTasks(ctx, wait context.Context, workerID string, commands []domain.Command, leaseSeconds int, max int, tenantID string) ([]*domain.Task, error)
	// ClaimManyTasks pops up to max tasks in one round-trip when the
	// underlying repo supports batched claim (Pebble does via Phase 7's
	// ClaimMany). Falls back to looping ClaimTask for repos that don't.
	// Returns the claimed tasks in pop order; may return fewer than max
	// (or nil) if the queue emptied. It never waits.
	ClaimManyTasks(ctx context.Context, workerID string, commands []domain.Command, leaseSeconds int, max int, tenantID string) ([]*domain.Task, error)
	// Heartbeat, ReportProgress, NackTask, DeferTask and Abandon are the
	// lease-holder operations. The holder is workerID inside tenantID
	// (ADR 0018 rule 2). They fail with, in this order:
	// domain.ErrTaskNotFound for an unknown task and for a task of another
	// tenant, domain.ErrTaskNotInProgress for a task nobody holds, and
	// domain.ErrNotLeaseOwner for a task another worker holds.
	//
	// Heartbeat and ReportProgress tell the worker whether somebody has asked
	// to cancel its task. The others end such a task CANCELLED (ADR 0019).
	Heartbeat(ctx context.Context, taskID, workerID, tenantID string, extendSeconds int) (coretask.Extended, error)
	// ReportProgress stores the progress value the lease holder reports for
	// an in-progress task. It is validated by the caller.
	ReportProgress(ctx context.Context, taskID, workerID, tenantID string, progress json.RawMessage) (cancelRequested bool, err error)
	// NackTask gives back a task whose run failed. A delay over the maximum
	// backoff is shortened to it. A nack that leaves the delay to the server
	// and names one too fails with domain.ErrInvalidRequest.
	NackTask(ctx context.Context, taskID, workerID, tenantID string, nack coretask.Nack) (coretask.Returned, error)
	// DeferTask gives back a task the worker did not run, after a delay that
	// follows the rule of NackTask. The delivery is undone and counts as a
	// deferral. Once the task has used up its deferrals the delivery counts,
	// as with a nack (ADR 0016).
	DeferTask(ctx context.Context, taskID, workerID, tenantID string, delaySeconds int, reason string) (coretask.Returned, error)
	// Abandon is DeferTask without a delay.
	Abandon(ctx context.Context, taskID, workerID, tenantID string) (coretask.Returned, error)
	// ReleaseClaims gives back tasks that did not reach the worker they were
	// claimed for, as the claim returned them. Each delivery is undone and the
	// task can be claimed at once. It is best effort and goes on when ctx has
	// ended, which is usually why it is called: a task it cannot give back
	// returns when its lease ends.
	ReleaseClaims(ctx context.Context, claimed []*domain.Task)
	GetTask(ctx context.Context, id string) (*domain.Task, error)
	// CancellationAvailable returns nil while tasks can be cancelled, and
	// otherwise the error of every CancelTask (WithCancellation).
	CancellationAvailable() error
	// TaskToCancel is GetTask for a caller that has to see a task to know
	// whether it may cancel it. On a node that does not lead the task it names
	// the leader.
	TaskToCancel(ctx context.Context, id string) (*domain.Task, error)
	// CancelTask cancels the task that cancel names, for a caller that may, and
	// returns the task as it is then: CANCELLED when it waited, and in progress
	// with a cancel request when a worker holds it. Repeating a cancel returns
	// the task and changes nothing. It fails with domain.ErrTaskNotFound,
	// domain.ErrTaskAlreadyFinished, or what WithCancellation refuses it with.
	CancelTask(ctx context.Context, cancel coretask.Cancel) (*domain.Task, error)
	// AdminQueues counts the queue entries of one tenant.
	AdminQueues(ctx context.Context, tenantID string) (map[string]any, error)
	// AdminQueuesAllTenants counts the queue entries of every tenant. The
	// caller must be an operator (ADR 0018 rule 4).
	AdminQueuesAllTenants(ctx context.Context) (map[string]any, error)
	QueueStats(ctx context.Context, cmd domain.Command, tenantID string) (*domain.QueueStats, error)
	// ListQueues returns one page of the queues that have a task or are paused.
	// Whoever asks for those of all tenants must be an operator.
	ListQueues(ctx context.Context, query domain.QueueQuery) (*domain.QueuePage, error)
	// ListTasks returns one page of the tasks in a queue state that carry
	// every entry of metadata; an empty metadata lists them all. A page with a
	// cursor is not the last one, however few tasks it holds.
	ListTasks(ctx context.Context, cmd domain.Command, tenantID string, state domain.QueueState, metadata map[string]string, limit int, cursor string) (*domain.TaskPage, error)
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
// TaskRepository. A repository without it is asked for one task at a time.
type batchClaimer interface {
	ClaimMany(ctx context.Context, workerID string, commands []domain.Command, leaseSeconds int, max int, inspectLimit int, maxAttemptsDefault int, tenantID string) ([]*domain.Task, error)
}

// shardLeaders is the optional repo interface of a store with several shards. Its
// Claim passes over the shards that other nodes lead, so it finds nothing on a node
// that leads none, and does not say why. A store with one shard refuses such a
// claim itself.
type shardLeaders interface {
	// LeaderElsewhere returns the error that names the node to go to when this one
	// leads no shard and that one leads them all, and nil otherwise.
	LeaderElsewhere() error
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

// WithMaxDeferralsDefault bounds the deferrals of a task that sets no
// maxDeferrals of its own. Without it, or with a value that is not positive,
// the bound is task.DefaultMaxDeferrals.
func WithMaxDeferralsDefault(maxDeferrals int) SchedulerOption {
	return func(s *schedulerService) { s.maxDeferralsDefault = maxDeferrals }
}

// WithConcurrencyKeys lets a create give its task a concurrency key while
// available returns nil. Otherwise such a create fails with what it returns. A
// release before v0.7.0 does not know the keys, and one of them that leads would
// hand out more tasks of a key than its limit allows. available is asked for every
// create with a key. Without this option every such create is accepted.
func WithConcurrencyKeys(available func() error) SchedulerOption {
	return func(s *schedulerService) { s.concurrencyKeys = available }
}

// WithClaimsUntil lets nobody claim a task any more once end is over. A claim that
// waits ends then, like one whose queue stayed empty, and a later one finds nothing. A
// node that stops needs that: whoever got a task from it now would have to report to
// another one. Without this option claims never end.
func WithClaimsUntil(end context.Context) SchedulerOption {
	return func(s *schedulerService) { s.claimsEnd = end }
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
	maxDeferralsDefault int
	backoffMaxSeconds   int
	// cancellation says why tasks cannot be cancelled now; nil means never.
	cancellation func() error
	// concurrencyKeys says why no task can get a concurrency key now; nil means
	// that every task can.
	concurrencyKeys func() error
	// cancelNotice is told of cancel requests; nil when nobody listens.
	cancelNotice func(task *domain.Task)
	// claimsEnd is over once nobody may claim a task any more.
	claimsEnd context.Context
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
		claimsEnd:           context.Background(),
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
	errClaimForNothing = domain.ErrInvalidRequest.Withf("'commands' is required: neither the request nor the eventTypes of the token name a command")
	errDelayAndBackoff = domain.ErrInvalidRequest.Withf("'delaySeconds' must be absent or 0 when 'backoff' is true: the server chooses the delay")
	errMaxDeferrals    = domain.ErrInvalidRequest.Withf("invalid 'maxDeferrals' (must be >= 0; 0 means the default of the server)")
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

// validateRequested checks what a create carries in its context.
func (s *schedulerService) validateRequested(ctx context.Context) error {
	if domain.RequestedMaxDeferrals(ctx) < 0 {
		return errMaxDeferrals
	}
	if err := domain.ValidateMetadata(domain.RequestedTaskMetadata(ctx)); err != nil {
		return err
	}
	key, limit := domain.RequestedConcurrency(ctx)
	if err := domain.ValidateConcurrency(key, limit); err != nil {
		return err
	}
	if key == "" || s.concurrencyKeys == nil {
		return nil
	}
	return s.concurrencyKeys()
}

// keepTrace returns ctx with the trace context the new task keeps. It is the
// one of the request, so that what happens to the task later shows up below the
// request that created it. A create that came without one belongs to the span of
// the create itself, which ctx holds: a slot of a schedule starts its own trace.
func keepTrace(ctx, request context.Context) context.Context {
	parent, state := tracing.TraceContextStrings(request)
	if parent == "" {
		parent, state = tracing.TraceContextStrings(ctx)
	}
	return domain.WithTaskTraceContext(ctx, parent, state)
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
// idempotency or deduplication key resolves to. The task keeps the trace
// context that is active in ctx.
func (s *schedulerService) CreateTask(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, maxAttempts int, idempotencyKey, deduplicationKey, taskID string, runAt time.Time, delaySeconds int, tenantID string) (*domain.Task, error) {
	request := ctx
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
	if err := s.validateRequested(ctx); err != nil {
		return nil, refused(span, err)
	}
	if maxAttempts <= 0 {
		maxAttempts = s.maxAttemptsDefault
		ctx = coretask.WithServerAttempts(ctx)
	}

	task, ready, err := s.repo.EnqueueWithReady(keepTrace(ctx, request), cmd, payload, priority, webhook, maxAttempts, idempotencyKey, deduplicationKey, taskID, visibleAt, tenantID)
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
	c, err := s.newClaim(workerID, commands, leaseSeconds, tenantID)
	if err != nil || max <= 0 {
		return nil, err
	}
	return s.claimMany(ctx, c, max)
}

// ClaimTask claims one task, waiting up to waitSeconds for it.
func (s *schedulerService) ClaimTask(ctx context.Context, workerID string, commands []domain.Command, leaseSeconds int, waitSeconds int, tenantID string) (*domain.Task, bool, error) {
	c, err := s.newClaim(workerID, commands, leaseSeconds, tenantID)
	if err != nil {
		return nil, false, err
	}
	var task *domain.Task
	claim := func() (bool, error) {
		var err error
		if task, err = s.claimOne(ctx, c); task == nil && err == nil {
			err = s.leaderElsewhere()
		}
		return task != nil, err
	}
	if waitSeconds <= 0 {
		_, err = claim()
	} else {
		wait, cancel := context.WithTimeout(ctx, time.Duration(min(waitSeconds, maxClaimWaitSeconds))*time.Second)
		defer cancel()
		err = s.untilClaimed(ctx, wait, c, claim)
	}
	return task, task != nil, err
}

// namedWorker refuses an operation on a lease that does not say which worker
// acts. A lease belongs to a worker inside a tenant (ADR 0018 rule 2), and
// there is no value of workerID that stands for any other worker, or for none.
// A lease that runs out is taken back by the storage and by no operation here.
func namedWorker(workerID string) error {
	if strings.TrimSpace(workerID) == "" {
		return errWorkerRequired
	}
	return nil
}

// Heartbeat extends the lease workerID of tenantID holds on a task.
func (s *schedulerService) Heartbeat(ctx context.Context, taskID, workerID, tenantID string, extendSeconds int) (coretask.Extended, error) {
	if err := namedWorker(workerID); err != nil {
		return coretask.Extended{}, err
	}
	if err := s.limits.ExtendLease(extendSeconds); err != nil {
		return coretask.Extended{}, err
	}
	if extendSeconds <= 0 {
		extendSeconds = s.defaultLease
	}
	extended, err := s.repo.Heartbeat(ctx, taskID, workerID, tenantID, extendSeconds)
	return extended, expiredIsUnknown(err)
}

// ReportProgress passes the validated progress value to the repository.
func (s *schedulerService) ReportProgress(ctx context.Context, taskID, workerID, tenantID string, progress json.RawMessage) (cancelRequested bool, err error) {
	if err := namedWorker(workerID); err != nil {
		return false, err
	}
	cancelRequested, err = s.repo.Progress(ctx, taskID, workerID, tenantID, progress)
	return cancelRequested, expiredIsUnknown(err)
}

// NackTask gives back a task workerID of tenantID holds and whose run failed.
func (s *schedulerService) NackTask(ctx context.Context, taskID, workerID, tenantID string, nack coretask.Nack) (coretask.Returned, error) {
	if err := namedWorker(workerID); err != nil {
		return coretask.Returned{}, err
	}
	if nack.Backoff && nack.DelaySeconds != 0 {
		return coretask.Returned{}, errDelayAndBackoff
	}
	nack.DelaySeconds = s.returnDelay(nack.DelaySeconds)
	returned, err := s.repo.Nack(ctx, taskID, workerID, tenantID, nack, s.deliveryLimits())
	if err == nil {
		countRun(returned.Task, returned.Task.UpdatedAt)
	}
	return s.finishReturn(ctx, returned, err)
}

// DeferTask gives back a task workerID of tenantID holds and did not run.
func (s *schedulerService) DeferTask(ctx context.Context, taskID, workerID, tenantID string, delaySeconds int, reason string) (coretask.Returned, error) {
	return s.giveBack(ctx, taskID, workerID, tenantID, coretask.Deferral{DelaySeconds: s.returnDelay(delaySeconds), Reason: reason})
}

// Abandon gives a task workerID of tenantID holds back to the ready queue.
func (s *schedulerService) Abandon(ctx context.Context, taskID, workerID, tenantID string) (coretask.Returned, error) {
	return s.giveBack(ctx, taskID, workerID, tenantID, coretask.Deferral{Abandoned: true})
}

func (s *schedulerService) giveBack(ctx context.Context, taskID, workerID, tenantID string, deferral coretask.Deferral) (coretask.Returned, error) {
	if err := namedWorker(workerID); err != nil {
		return coretask.Returned{}, err
	}
	returned, err := s.repo.Defer(ctx, taskID, workerID, tenantID, deferral, s.deliveryLimits())
	if err == nil {
		slog.DebugContext(ctx, "task given back unused", "task", taskID, "tenant", tenantID, "worker", workerID,
			"outcome", deferral.Outcome(), "reason", deferral.Reason, "delaySeconds", returned.DelaySeconds, "deferrals", returned.Deferrals())
	}
	return s.finishReturn(ctx, returned, err)
}

// releaseTimeout bounds one ReleaseClaims. Nobody waits for it, but it keeps a
// stream or a request open.
const releaseTimeout = 5 * time.Second

// ReleaseClaims gives back claims nobody received.
func (s *schedulerService) ReleaseClaims(ctx context.Context, claimed []*domain.Task) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
	defer cancel()
	for _, task := range claimed {
		returned, err := s.repo.Release(ctx, task, s.deliveryLimits())
		_, err = s.finishReturn(ctx, returned, err)
		if err != nil && !deliveryEnded(err) {
			slog.WarnContext(ctx, "codeq: a claim nobody received was not given back; the task returns when its lease ends",
				"event", "codeq_claim_release_failed", "task", task.ID, "command", string(task.Command), "tenant", task.TenantID, "error", err)
		}
	}
}

// deliveryEnded reports an error of a lease-holder operation that says the
// delivery is over: the task moved on, and trying again cannot help.
func deliveryEnded(err error) bool {
	return errors.Is(err, domain.ErrTaskNotFound) || errors.Is(err, domain.ErrTaskNotInProgress) || errors.Is(err, domain.ErrNotLeaseOwner)
}

// returnDelay is the delay applied to a task that is given back: what the
// worker asked for, within zero and the maximum backoff.
func (s *schedulerService) returnDelay(delaySeconds int) int {
	return min(max(delaySeconds, 0), s.backoffMaxSeconds)
}

// deliveryLimits are the server's bounds for the tasks that set none of their
// own.
func (s *schedulerService) deliveryLimits() coretask.Limits {
	return coretask.Limits{MaxAttempts: s.maxAttemptsDefault, MaxDeferrals: s.maxDeferralsDefault}
}

// finishReturn ends an operation that gave a task back. The producer of a task
// that ended with it gets the result callback.
func (s *schedulerService) finishReturn(ctx context.Context, returned coretask.Returned, err error) (coretask.Returned, error) {
	if err != nil {
		return coretask.Returned{}, expiredIsUnknown(err)
	}
	if returned.DeadLettered || returned.Cancelled {
		s.sendEndCallback(ctx, returned.Task)
	}
	return returned, nil
}

// sendEndCallback sends the result callback of t, which ended without a result
// of its worker: dead-lettered or cancelled.
func (s *schedulerService) sendEndCallback(ctx context.Context, t *domain.Task) {
	if s.callback == nil {
		return
	}
	s.callback.Send(context.WithoutCancel(ctx), *t, coretask.EndRecord(t))
}

func (s *schedulerService) GetTask(ctx context.Context, id string) (*domain.Task, error) {
	task, err := s.repo.Get(ctx, id)
	return task, expiredIsUnknown(err)
}

// AdminQueues counts the queue entries of one tenant.
func (s *schedulerService) AdminQueues(ctx context.Context, tenantID string) (map[string]any, error) {
	return s.repo.AdminQueues(ctx, tenantID)
}

// AdminQueuesAllTenants counts the queue entries of every tenant.
func (s *schedulerService) AdminQueuesAllTenants(ctx context.Context) (map[string]any, error) {
	return s.repo.AdminQueuesAllTenants(ctx)
}

func (s *schedulerService) QueueStats(ctx context.Context, cmd domain.Command, tenantID string) (*domain.QueueStats, error) {
	return s.repo.QueueStats(ctx, cmd, tenantID)
}

// ListQueues validates the size of the page and pages the repository.
func (s *schedulerService) ListQueues(ctx context.Context, query domain.QueueQuery) (*domain.QueuePage, error) {
	var err error
	if query.Limit, err = pageSize(query.Limit); err != nil {
		return nil, err
	}
	return s.repo.ListQueues(ctx, query)
}

const (
	// DefaultListLimit is the page size of a listing of tasks or queues that sets
	// none.
	DefaultListLimit = 100
	// MaxListLimit bounds a page: every task carries its payload, and the tasks of
	// every queue are counted.
	MaxListLimit = 500
)

// pageSize returns how many entries the page of a listing has at most when limit
// was asked for.
func pageSize(limit int) (int, error) {
	if limit == 0 {
		return DefaultListLimit, nil
	}
	if limit < 1 || limit > MaxListLimit {
		return 0, domain.ErrInvalidListLimit
	}
	return limit, nil
}

// ListTasks validates the listing request and pages the repository.
func (s *schedulerService) ListTasks(ctx context.Context, cmd domain.Command, tenantID string, state domain.QueueState, metadata map[string]string, limit int, cursor string) (*domain.TaskPage, error) {
	if strings.TrimSpace(string(cmd)) == "" {
		return nil, errCommandRequired
	}
	if _, err := domain.ParseQueueState(string(state)); err != nil {
		return nil, err
	}
	if err := domain.ValidateMetadataFilter(metadata); err != nil {
		return nil, err
	}
	limit, err := pageSize(limit)
	if err != nil {
		return nil, err
	}
	return s.repo.ListTasks(ctx, cmd, tenantID, state, metadata, limit, cursor)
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
	audit.FromContext(ctx).Text(audit.DetailBefore, before.UTC().Format(time.RFC3339))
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
	audit.FromContext(ctx).Flag(audit.DetailRemaining, out.Remaining)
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
