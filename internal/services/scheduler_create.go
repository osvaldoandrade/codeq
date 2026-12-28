package services

import (
	"context"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// CreateTask validates and enqueues a task, or returns the task an
// idempotency or deduplication key resolves to. The task keeps the trace
// context that is active in ctx.
func (s *schedulerService) CreateTask(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, maxAttempts int, idempotencyKey, deduplicationKey, taskID string, runAt time.Time, delaySeconds int, tenantID string) (*domain.Task, error) {
	c := coretask.Create{
		Context: ctx, Command: cmd, Payload: payload, Priority: priority, Webhook: webhook, MaxAttempts: maxAttempts,
		IdempotencyKey: idempotencyKey, DeduplicationKey: deduplicationKey, TaskID: taskID,
		RunAt: runAt, DelaySeconds: delaySeconds, TenantID: tenantID,
	}
	span, err := s.beginCreate(&c)
	defer span.End()
	if err != nil {
		return nil, refused(span, err)
	}
	var created coretask.Created
	created.Task, created.Ready, created.Err = s.repo.EnqueueWithReady(c.Context, c.Command, c.Payload, c.Priority, c.Webhook, c.MaxAttempts, c.IdempotencyKey, c.DeduplicationKey, c.TaskID, c.RunAt, c.TenantID)
	created = s.endCreate(span, &c, created)
	return created.Task, created.Err
}

// CreateTasks creates the tasks of a batch. Each create has a span of its own, which
// lasts until the store has written the batch.
func (s *schedulerService) CreateTasks(creates []coretask.Create) []coretask.Created {
	out, spans := make([]coretask.Created, len(creates)), make([]trace.Span, len(creates))
	valid, items := make([]coretask.Create, 0, len(creates)), make([]int, 0, len(creates))
	for i, c := range creates {
		var err error
		if spans[i], err = s.beginCreate(&c); err != nil {
			out[i].Err = refused(spans[i], err)
			spans[i].End()
			continue
		}
		valid, items = append(valid, c), append(items, i)
	}
	for n, created := range s.repo.EnqueueMany(valid) {
		i := items[n]
		out[i] = s.endCreate(spans[i], &valid[n], created)
		spans[i].End()
	}
	return out
}

// beginCreate starts the span of a create and completes c for the store: when the task
// can be claimed, how many attempts it has, and the trace that it keeps. The error says
// why the store is not asked at all. The caller ends the span.
func (s *schedulerService) beginCreate(c *coretask.Create) (trace.Span, error) {
	request := c.Context
	ctx, span := otel.Tracer("codeq/scheduler").Start(request, "codeq.task.create",
		trace.WithAttributes(
			attribute.String("codeq.command", string(c.Command)),
			attribute.Int("codeq.priority", c.Priority),
			attribute.Bool("codeq.has_webhook", strings.TrimSpace(c.Webhook) != ""),
			attribute.Bool("codeq.has_idempotency_key", strings.TrimSpace(c.IdempotencyKey) != ""),
			attribute.String("codeq.tenant_id", c.TenantID),
		),
	)
	if c.DeduplicationKey != "" {
		// Set only when present: an attribute in the start options costs an
		// allocation on every create, including the ones without a key.
		span.SetAttributes(attribute.Bool("codeq.has_deduplication_key", true))
	}

	if err := validateCreate(c.Command, c.Webhook, c.IdempotencyKey, c.DeduplicationKey, c.TaskID); err != nil {
		return span, err
	}
	if err := s.checkWebhook(c.Webhook); err != nil {
		return span, err
	}
	var err error
	if c.RunAt, err = s.visibleAt(c.RunAt, c.DelaySeconds); err != nil {
		return span, err
	}
	if err := s.validateRequested(ctx); err != nil {
		return span, err
	}
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = s.maxAttemptsDefault
		ctx = coretask.WithServerAttempts(ctx)
	}
	c.Context = keepTrace(ctx, request)
	return span, nil
}

// endCreate notes in the span what the store made of c, and tells the subscriptions of
// the queue, which are those of the task's tenant, that there is a task to claim.
func (s *schedulerService) endCreate(span trace.Span, c *coretask.Create, created coretask.Created) coretask.Created {
	if created.Err != nil {
		span.RecordError(created.Err)
		return coretask.Created{Err: refused(span, created.Err)}
	}
	span.SetAttributes(attribute.String("codeq.task_id", created.Task.ID))
	if s.notifier != nil && created.Ready {
		s.notifier.NotifyQueueReady(c.Context, c.Command, c.TenantID)
	}
	return created
}
