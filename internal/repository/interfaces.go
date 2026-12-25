package repository

import (
	"context"
	"encoding/json"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// TaskRepository is the queue storage contract. The server implements it
// with Pebble. Callers depend on this interface, not on a backend.
type TaskRepository interface {
	Enqueue(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, maxAttempts int, idempotencyKey, deduplicationKey, taskID string, visibleAt time.Time, tenantID string) (*domain.Task, error)
	// EnqueueWithReady behaves like Enqueue but also reports whether this insert just
	// transitioned the immediate pending queue from empty to non-empty.
	EnqueueWithReady(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, maxAttempts int, idempotencyKey, deduplicationKey, taskID string, visibleAt time.Time, tenantID string) (*domain.Task, bool, error)
	Claim(ctx context.Context, workerID string, commands []domain.Command, leaseSeconds int, inspectLimit int, maxAttemptsDefault int, tenantID string) (*domain.Task, bool, error)
	// Heartbeat, Progress, Abandon and Nack are the lease-holder operations.
	// A lease belongs to a worker inside a tenant (ADR 0018 rule 2): a task
	// that is not of tenantID fails with "not-found", exactly as an unknown
	// task does, before anything else about it is examined. An empty
	// workerID skips the worker comparison of Abandon and Nack (internal
	// lease repair); the tenant is compared on every call.
	Heartbeat(ctx context.Context, taskID, workerID, tenantID string, extendSeconds int) error
	// Progress stores the progress value reported by the worker holding the
	// lease of an in-progress task. It fails with "not-found", "not-owner"
	// or "not-in-progress" like the other lease-holder operations.
	Progress(ctx context.Context, taskID, workerID, tenantID string, progress json.RawMessage) error
	Abandon(ctx context.Context, taskID, workerID, tenantID string) error
	Nack(ctx context.Context, taskID, workerID, tenantID string, delaySeconds int, maxAttemptsDefault int, reason string) (int, bool, error)
	MoveDueDelayed(ctx context.Context, cmd domain.Command, limit int) (int, error)
	PendingLength(ctx context.Context, cmd domain.Command) (int64, error)
	Get(ctx context.Context, taskID string) (*domain.Task, error)
	// AdminQueues counts the queue entries of one tenant, by command and
	// queue. It counts no entry of another tenant.
	AdminQueues(ctx context.Context, tenantID string) (map[string]any, error)
	QueueStats(ctx context.Context, cmd domain.Command, tenantID string) (*domain.QueueStats, error)
	// ListTasks returns up to limit tasks of one (cmd, tenant) queue state,
	// resuming after cursor (empty for the first page). See ADR 0005.
	ListTasks(ctx context.Context, cmd domain.Command, tenantID string, state domain.QueueState, limit int, cursor string) (*domain.TaskPage, error)
	// CleanupFinished removes up to limit finished (completed or failed)
	// tasks of one tenant whose retention ended at or before the given time,
	// with their results. It leaves every other task, and every retention
	// entry of another tenant, in place. The sweep across tenants belongs to
	// the background reaper and is not part of this contract.
	CleanupFinished(ctx context.Context, tenantID string, limit int, before time.Time) (int, error)
	// RequeueDLQTask moves one dead-lettered task back to the ready queue
	// of its priority with no attempts and no error. It fails with
	// "not-found" or domain.ErrTaskNotInDLQ. See ADR 0009.
	RequeueDLQTask(ctx context.Context, taskID string) (*domain.Task, error)
	// RequeueDLQ requeues up to limit tasks of the (cmd, tenant) dead-letter
	// queue and reports whether entries remain. limit 0 only reports.
	RequeueDLQ(ctx context.Context, cmd domain.Command, tenantID string, limit int) (*domain.DLQRequeue, error)
	// DeleteTask removes a task that is not in progress, its result and the
	// queue index entry that points at it. It fails with "not-found" or
	// domain.ErrTaskInProgress. See ADR 0009 for what it leaves behind.
	DeleteTask(ctx context.Context, taskID string) error
}

// ResultRepository stores task results and the completion transition.
type ResultRepository interface {
	GetTask(ctx context.Context, id string) (*domain.Task, error)
	GetTaskAndResult(ctx context.Context, id string) (*domain.Task, *domain.ResultRecord, error)
	SaveResult(ctx context.Context, rec domain.ResultRecord, cmd domain.Command, tenantID string) error
	GetResult(ctx context.Context, id string) (*domain.ResultRecord, error)
	UpdateTaskOnComplete(ctx context.Context, id string, cmd domain.Command, tenantID string, status domain.TaskStatus, errorMsg string) error
	RemoveFromInprogAndClearLease(ctx context.Context, id string, cmd domain.Command, tenantID string) error
	DecodeBase64(s string) ([]byte, error)
	GetTasksBatch(ctx context.Context, ids []string) (map[string]*domain.Task, error)
	BatchUpdateTasksOnComplete(ctx context.Context, updates []domain.TaskCompleteUpdate) error
	BatchRemoveFromInprogAndClearLease(ctx context.Context, deletes []domain.TaskDeleteInfo) error
}

// SubscriptionRepository stores worker subscriptions for queue-ready notifications.
type SubscriptionRepository interface {
	Create(ctx context.Context, sub domain.Subscription, ttlSeconds int) (*domain.Subscription, error)
	Heartbeat(ctx context.Context, id string, ttlSeconds int) (*domain.Subscription, error)
	Get(ctx context.Context, id string) (*domain.Subscription, error)
	ListActive(ctx context.Context, cmd domain.Command, now time.Time) ([]domain.Subscription, error)
	HasActive(ctx context.Context, cmd domain.Command) bool
	AllowNotify(ctx context.Context, id string, minIntervalSeconds int) (bool, error)
	AllowNotifyBatch(ctx context.Context, subs []domain.Subscription) (map[string]bool, error)
	NextGroupIndex(ctx context.Context, cmd domain.Command, groupID string, mod int) (int, error)
	CleanupExpired(ctx context.Context, limit int, before time.Time) (int, error)
}
