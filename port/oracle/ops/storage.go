//nolint:revive // the interfaces of the services say what the methods do.
package ops

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The tasks that are there, in the queue render of the tenant acme. The worker w1 has one,
// another is a dead letter, and the third is done.
const (
	taskHeld = "t1"
	taskDead = "t2"
	taskDone = "t3"
	// taskOfBytes is the one of theQueueOfBytes on the node. No other answer shows it.
	taskOfBytes = "t5"

	theQueue = "render"
	// theQueueOfBytes has a task for who claims it, whose payload is no UTF-8.
	theQueueOfBytes = "bytes"
	theTenant       = "acme"
	theWorker       = "w1"
)

// theTime is the time of everything in the answers.
var theTime = time.Date(2026, 10, 19, 12, 30, 59, 123456789, time.UTC)

// theTask returns one of the tasks, or the error for any other ID.
func theTask(id string) (*domain.Task, error) {
	claimed := theTime.Add(time.Second)
	t := &domain.Task{
		ID: id, Command: theQueue, Payload: `{"html":"\u003cb\u003e"}`, Priority: 5, Attempts: 1, MaxAttempts: 3, TenantID: theTenant, CreatedAt: theTime, UpdatedAt: claimed,
	}
	attempt := domain.Attempt{N: 1, WorkerID: theWorker, ClaimedAt: &claimed, EndedAt: claimed}
	switch id {
	case taskHeld:
		t.Status, t.LastKnownLocation = domain.StatusInProgress, domain.LocationInProgress
		t.WorkerID, t.LeaseUntil, t.ClaimedAt = theWorker, coretask.LeaseText(claimed.Add(time.Minute)), &claimed
		return t, nil
	case taskDead:
		t.Status, t.LastKnownLocation, t.Error = domain.StatusFailed, domain.LocationDLQ, "no <b>"
		attempt.Outcome, attempt.Error = domain.AttemptNacked, t.Error
	case taskDone:
		t.Status, t.LastKnownLocation, t.ResultKey = domain.StatusCompleted, domain.LocationNone, "codeq:results"
		attempt.Outcome = domain.AttemptCompleted
	default:
		return nil, domain.ErrTaskNotFound
	}
	t.FinishedAt, t.AttemptLog = &claimed, []domain.Attempt{attempt}
	return t, nil
}

// held returns a task that the worker may work on.
func held(id, worker, tenant string) (*domain.Task, error) {
	t, err := theTask(id)
	switch {
	case err != nil:
		return nil, err
	case t.TenantID != tenant:
		return nil, domain.ErrTaskNotFound
	}
	return t, coretask.SubmitterMay(t, worker)
}

// askedTasks is the storage of the tasks. The services do not ask for what it does not have.
type askedTasks struct {
	repository.TaskRepository
	repository.ResultRepository

	asked *asked
}

func (askedTasks) RequireCurrentLeader(context.Context, string) error { return nil }

// Enqueue makes a task as the store of the server does for a queue without a topic.
func (askedTasks) Enqueue(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, maxAttempts int, _, deduplicationKey, taskID string, runAt time.Time, tenantID string) (*domain.Task, error) {
	if !coretask.RequestedExpiry(ctx).IsZero() {
		return nil, errExpiryNeedsPolicy
	}
	if taskID == "" {
		taskID = "t4"
	}
	key, most := coretask.RequestedConcurrency(ctx)
	parent, state := coretask.TraceContext(ctx)
	return &domain.Task{
		ID: taskID, Command: cmd, Payload: payload, Priority: coretask.NormalizePriority(priority), Webhook: webhook, Metadata: coretask.RequestedMetadata(ctx), TraceParent: parent, TraceState: state,
		Status: domain.StatusPending, LastKnownLocation: coretask.EnqueueLocation(runAt.After(time.Now())), MaxAttempts: maxAttempts, MaxDeferrals: coretask.RequestedMaxDeferrals(ctx), DeduplicationKey: deduplicationKey,
		ConcurrencyKey: key, ConcurrencyLimit: most, TenantID: tenantID, CreatedAt: theTime, UpdatedAt: theTime,
	}, nil
}

func (a askedTasks) EnqueueMany(creates []coretask.Create) []coretask.Created {
	made := make([]coretask.Created, len(creates))
	for i, c := range creates {
		made[i].Task, made[i].Err = a.Enqueue(c.Context, c.Command, c.Payload, c.Priority, c.Webhook, c.MaxAttempts, c.IdempotencyKey, c.DeduplicationKey, c.TaskID, c.RunAt, c.TenantID)
	}
	return made
}

// Claim gives the worker the task that it has, as if it had it only now.
func (askedTasks) Claim(_ context.Context, workerID string, commands []domain.Command, _, _, _ int, tenantID string) (*domain.Task, bool, error) {
	t, err := theTask(taskHeld)
	t.WorkerID = workerID
	if slices.Contains(commands, theQueueOfBytes) {
		t.Command, t.Payload = theQueueOfBytes, "\"\xff\""
		return t, true, err
	}
	if !isTheQueue(tenantID, commands...) {
		return nil, false, nil
	}
	return t, true, err
}

func (a askedTasks) ClaimMany(ctx context.Context, workerID string, commands []domain.Command, _, _, _, _ int, tenantID string) ([]*domain.Task, error) {
	t, found, err := a.Claim(ctx, workerID, commands, 0, 0, 0, tenantID)
	if !found {
		return nil, err
	}
	return []*domain.Task{t}, err
}

// isTheQueue reports whether one of the commands names the queue that has tasks.
func isTheQueue(tenantID string, commands ...domain.Command) bool {
	for _, command := range commands {
		if tenantID == theTenant && strings.EqualFold(strings.TrimSpace(string(command)), theQueue) {
			return true
		}
	}
	return false
}

// ClaimWaiter returns one that does not wait.
func (askedTasks) ClaimWaiter([]domain.Command, string) repository.ClaimWaiter { return noWait{} }

type noWait struct{}

func (noWait) Wait(context.Context) bool { return false }

func (noWait) Close() {}

func (askedTasks) Get(_ context.Context, id string) (*domain.Task, error) { return theTask(id) }

func (askedTasks) GetTask(_ context.Context, id string) (*domain.Task, error) { return theTask(id) }

func (askedTasks) Heartbeat(_ context.Context, id, worker, tenant string, _ int) (coretask.Extended, error) {
	t, err := held(id, worker, tenant)
	if err != nil {
		return coretask.Extended{}, err
	}
	return coretask.Extended{LeaseUntil: t.LeaseUntil}, nil
}

func (askedTasks) Progress(_ context.Context, id, worker, tenant string, _ json.RawMessage) (bool, error) {
	_, err := held(id, worker, tenant)
	return false, err
}

func (askedTasks) Nack(_ context.Context, id, worker, tenant string, nack coretask.Nack, _ coretask.Limits) (coretask.Returned, error) {
	t, err := held(id, worker, tenant)
	if nack.Backoff {
		nack.DelaySeconds = 1 // a fixed backoff of a second
	}
	if nack.NotRetryable {
		return coretask.Returned{Task: t, DeadLettered: true}, err
	}
	return coretask.Returned{Task: t, DelaySeconds: nack.DelaySeconds}, err
}

func (askedTasks) Defer(_ context.Context, id, worker, tenant string, deferral coretask.Deferral, _ coretask.Limits) (coretask.Returned, error) {
	t, err := held(id, worker, tenant)
	if err != nil {
		return coretask.Returned{}, err
	}
	t.Deferrals = 1
	return coretask.Returned{Task: t, DelaySeconds: deferral.DelaySeconds, Deferred: !deferral.Abandoned}, nil
}

func (askedTasks) Release(_ context.Context, claimed *domain.Task, _ coretask.Limits) (coretask.Returned, error) {
	return coretask.Returned{Task: claimed}, nil
}

func (askedTasks) CancelTask(ctx context.Context, cancel coretask.Cancel) (coretask.Cancelled, error) {
	t, err := theTask(cancel.TaskID)
	if err != nil || !cancel.Names(t) {
		return coretask.Cancelled{}, domain.ErrTaskNotFound
	}
	if err := coretask.AlreadyFinished(t); err != nil {
		return coretask.Cancelled{}, err
	}
	audit.FromContext(ctx).Text(audit.DetailStatus, string(t.Status))
	t.CancelRequestedAt, t.CancelReason = &t.UpdatedAt, cancel.Reason
	return coretask.Cancelled{Task: t}, nil
}

func (askedTasks) QueueStats(_ context.Context, cmd domain.Command, tenantID string) (*domain.QueueStats, error) {
	stats := &domain.QueueStats{Command: cmd, DispatchStats: &domain.DispatchStats{}}
	if isTheQueue(tenantID, cmd) {
		stats.InProgress, stats.DLQ, stats.InFlight = 1, 1, 1
	}
	return stats, nil
}

func (a askedTasks) ListQueues(ctx context.Context, query domain.QueueQuery) (*domain.QueuePage, error) {
	if query.Cursor != "" {
		return nil, domain.ErrInvalidCursor
	}
	page := &domain.QueuePage{Queues: []domain.QueueStats{}}
	if query.AllTenants || query.TenantID == theTenant {
		stats, _ := a.QueueStats(ctx, theQueue, theTenant)
		if query.AllTenants {
			stats.TenantID = theTenant
		}
		page.Queues = append(page.Queues, *stats)
	}
	return page, nil
}

func (askedTasks) ListTasks(_ context.Context, cmd domain.Command, tenantID string, state domain.QueueState, metadata map[string]string, _ int, cursor string) (*domain.TaskPage, error) {
	if cursor != "" {
		return nil, domain.ErrInvalidCursor
	}
	page := &domain.TaskPage{Tasks: []*domain.Task{}}
	id := map[domain.QueueState]string{domain.QueueStateInProgress: taskHeld, domain.QueueStateDLQ: taskDead, domain.QueueStateFailed: taskDead, domain.QueueStateCompleted: taskDone}[state]
	if t, err := theTask(id); err == nil && len(metadata) == 0 && isTheQueue(tenantID, cmd) {
		page.Tasks = append(page.Tasks, t)
	}
	return page, nil
}

func (askedTasks) CleanupFinished(ctx context.Context, _ string, _ int, _ time.Time) (int, error) {
	audit.FromContext(ctx).Count(audit.DetailDeleted, 0)
	return 0, nil
}

func (askedTasks) RequeueDLQTask(ctx context.Context, id string) (*domain.Task, error) {
	t, err := theTask(id)
	if err != nil {
		return nil, err
	}
	audit.FromContext(ctx).Text(audit.DetailCommand, string(t.Command))
	if t.LastKnownLocation != domain.LocationDLQ {
		return nil, domain.ErrTaskNotInDLQ
	}
	t.Status, t.LastKnownLocation, t.Error, t.Attempts, t.FinishedAt = domain.StatusPending, domain.LocationPending, "", 0, nil
	return t, nil
}

func (askedTasks) RequeueDLQ(ctx context.Context, cmd domain.Command, tenantID string, _ int) (*domain.DLQRequeue, error) {
	if !isTheQueue(tenantID, cmd) {
		return &domain.DLQRequeue{}, nil
	}
	audit.FromContext(ctx).Count(audit.DetailRequeued, 1)
	return &domain.DLQRequeue{Requeued: 1}, nil
}

func (askedTasks) DeleteTask(ctx context.Context, id string) error {
	t, err := theTask(id)
	if err != nil {
		return err
	}
	audit.FromContext(ctx).Text(audit.DetailCommand, string(t.Command))
	if t.Status == domain.StatusInProgress {
		return domain.ErrTaskInProgress
	}
	audit.FromContext(ctx).Text(audit.DetailStatus, string(t.Status))
	return nil
}

func (askedTasks) AwaitClaims(context.Context) error { return nil }

// PurgeQueue has only the dead letter to delete.
func (a askedTasks) PurgeQueue(ctx context.Context, cmd domain.Command, tenantID string, state domain.QueueState, limit int) (*domain.QueuePurge, error) {
	a.asked.record("PurgeQueue", "command", cmd, "tenantId", tenantID, "state", state, "limit", limit)
	purged := 0
	if state == domain.QueueStateDLQ && isTheQueue(tenantID, cmd) {
		purged = 1
	}
	audit.FromContext(ctx).Count(audit.DetailPurged, purged)
	return &domain.QueuePurge{Purged: purged}, nil
}

func (askedTasks) GetTaskAndResult(_ context.Context, id string) (*domain.Task, *domain.ResultRecord, error) {
	t, err := theTask(id)
	switch {
	case err != nil:
		return nil, nil, err
	case t.Status != domain.StatusCompleted:
		return t, nil, errNoResult
	}
	return t, &domain.ResultRecord{TaskID: id, Status: t.Status, Result: map[string]any{"ok": true}, CompletedAt: *t.FinishedAt}, nil
}

func (a askedTasks) Finish(ctx context.Context, submission coretask.Submission) (coretask.Finished, error) {
	finished := a.FinishMany(ctx, []coretask.Submission{submission})[0]
	return finished, finished.Err
}

// FinishMany takes one result of a task, as the store does.
func (askedTasks) FinishMany(_ context.Context, submissions []coretask.Submission) []coretask.Finished {
	finished, taken := make([]coretask.Finished, len(submissions)), map[string]bool{}
	for i, s := range submissions {
		t, err := held(s.Result.TaskID, s.WorkerID, s.TenantID)
		switch {
		case err != nil:
		case taken[t.ID]:
			err = domain.ErrTaskNotInProgress
		default:
			err = coretask.OutcomeMay(t, s.Result.Status)
			taken[t.ID] = err == nil
		}
		finished[i] = coretask.Finished{Task: t, Err: err}
	}
	return finished
}
