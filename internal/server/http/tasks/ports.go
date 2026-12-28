// Package tasks serves the task, result, queue and dead-letter HTTP API.
package tasks

import (
	"context"
	"encoding/json"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The interfaces below are what each handler needs from the scheduler. They
// are declared here, by the consumer, so a handler can be tested with a fake
// of two methods instead of the scheduler's full surface.

type taskCreator interface {
	CreateTask(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, maxAttempts int, idempotencyKey, deduplicationKey, taskID string, runAt time.Time, delaySeconds int, tenantID string) (*domain.Task, error)
}

// batchCreator creates the tasks of a batch together. Each create has its own outcome.
type batchCreator interface {
	CreateTasks(creates []coretask.Create) []coretask.Created
}

type taskClaimer interface {
	claimReleaser
	ClaimTask(ctx context.Context, workerID string, commands []domain.Command, leaseSeconds int, waitSeconds int, tenantID string) (*domain.Task, bool, error)
}

type batchClaimer interface {
	claimReleaser
	ClaimManyTasks(ctx context.Context, workerID string, commands []domain.Command, leaseSeconds, waitSeconds, max int, tenantID string) ([]*domain.Task, error)
}

type claimReleaser interface {
	ReleaseClaims(ctx context.Context, claimed []*domain.Task)
}

type taskReader interface {
	GetTask(ctx context.Context, id string) (*domain.Task, error)
}

// leaseHolder is the worker's side of a claimed task. Every operation first
// reads the task to check that the caller's binding owns it, and passes the
// tenant of the token with the worker identity: a lease belongs to a worker
// inside a tenant (ADR 0018 rule 2).
type leaseHolder interface {
	taskReader
	Heartbeat(ctx context.Context, taskID, workerID, tenantID string, extendSeconds int) (coretask.Extended, error)
	ReportProgress(ctx context.Context, taskID, workerID, tenantID string, progress json.RawMessage) (cancelRequested bool, err error)
	NackTask(ctx context.Context, taskID, workerID, tenantID string, nack coretask.Nack) (coretask.Returned, error)
	DeferTask(ctx context.Context, taskID, workerID, tenantID string, delaySeconds int, reason string) (coretask.Returned, error)
	Abandon(ctx context.Context, taskID, workerID, tenantID string) (coretask.Returned, error)
}

// queueInspector is the read-only admin view of the queues.
type queueInspector interface {
	AdminQueues(ctx context.Context, tenantID string) (map[string]any, error)
	AdminQueuesAllTenants(ctx context.Context) (map[string]any, error)
	QueueStats(ctx context.Context, cmd domain.Command, tenantID string) (*domain.QueueStats, error)
	ListQueues(ctx context.Context, query domain.QueueQuery) (*domain.QueuePage, error)
	ListTasks(ctx context.Context, cmd domain.Command, tenantID string, state domain.QueueState, metadata map[string]string, limit int, cursor string) (*domain.TaskPage, error)
}

// queueController pauses, resumes and purges a queue. by is the subject of the
// token that asks for it.
type queueController interface {
	Pause(ctx context.Context, cmd domain.Command, tenantID, by, reason string) (domain.QueuePause, error)
	Resume(ctx context.Context, cmd domain.Command, tenantID, by, reason string) error
	Purge(ctx context.Context, cmd domain.Command, tenantID, by string, state domain.QueueState, limit int) (*domain.QueuePurge, error)
}

// queueOperator is the admin operations that change queue contents.
type queueOperator interface {
	taskReader
	RequeueDLQTask(ctx context.Context, taskID string) (*domain.Task, error)
	RequeueDLQ(ctx context.Context, cmd domain.Command, tenantID string, limit int) (*domain.DLQRequeue, error)
	DeleteTask(ctx context.Context, taskID string) error
	CleanupExpired(ctx context.Context, tenantID string, limit int, before time.Time) (int, error)
}
