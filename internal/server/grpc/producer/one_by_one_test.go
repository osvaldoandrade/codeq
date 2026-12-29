package producer

import (
	"context"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// singleCreator is a fake that knows how to create one task.
type singleCreator interface {
	CreateTask(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, maxAttempts int, idempotencyKey, deduplicationKey, taskID string, runAt time.Time, delaySeconds int, tenantID string) (*domain.Task, error)
}

// oneByOne lets such a fake create the tasks of a batch too, one after another.
type oneByOne struct{ singleCreator }

func (o oneByOne) CreateTasks(creates []coretask.Create) []coretask.Created {
	out := make([]coretask.Created, len(creates))
	for i, c := range creates {
		out[i].Task, out[i].Err = o.CreateTask(c.Context, c.Command, c.Payload, c.Priority, c.Webhook, c.MaxAttempts, c.IdempotencyKey, c.DeduplicationKey, c.TaskID, c.RunAt, c.DelaySeconds, c.TenantID)
	}
	return out
}

// It has no task to cancel.
func (oneByOne) CancellationAvailable() error { return nil }

func (oneByOne) TaskToCancel(context.Context, string) (*domain.Task, error) {
	return nil, domain.ErrTaskNotFound
}

func (oneByOne) CancelTask(context.Context, coretask.Cancel) (*domain.Task, error) {
	return nil, domain.ErrTaskNotFound
}
