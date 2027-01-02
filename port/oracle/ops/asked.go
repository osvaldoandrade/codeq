//nolint:revive,goconst // the interfaces of the services say what the methods do, and the names of their arguments are a table.
package ops

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"slices"
	"sync"
	"time"
	"unicode/utf8"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/observability/tracing"
	"github.com/osvaldoandrade/codeq/internal/services"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// asked writes down what the handlers ask of the services for tasks and results, which is how
// they have read a request, and what every other service asks of the storage.
type asked struct {
	mu    sync.Mutex
	calls []call
	// machineTime is the text of the time of the machine, when a handler has asked with it.
	machineTime string
	// all, when it is there, gets what the node asks for in a cluster in which another one got
	// the question.
	all  *asked
	node string
	// writes, when it is there, says why the storage takes no record.
	writes func() error
}

// call is one call: its name, and its arguments by theirs.
type call struct {
	Call string         `json:"call"`
	With map[string]any `json:"with"`
}

// with is a list of names and values. A text that is no UTF-8 is written down like a field of a
// vector, because JSON has no way to say it, and a time that JSON does not have as the text of it.
func (a *asked) record(name string, with ...any) {
	if a.all != nil {
		a.all.record(name, append(with, "node", a.node)...)
		return
	}
	values := make(map[string]any, len(with)/2)
	for pair := range slices.Chunk(with, 2) {
		value := pair[1]
		if text := reflect.ValueOf(value); text.Kind() == reflect.String && !utf8.ValidString(text.String()) {
			value = map[string]string{"hex": hex.EncodeToString([]byte(text.String()))}
		}
		if at, isTime := value.(time.Time); isTime {
			value = at.Format(time.RFC3339Nano)
		}
		values[pair[0].(string)] = value //nolint:forcetypeassert // the names are constants here.
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, call{name, values})
}

// askedScheduler writes down what the scheduler of the server is asked for, and lets it answer.
type askedScheduler struct {
	services.SchedulerService
	*asked
}

// create is a create as the scheduler gets it, with what its context says.
func create(c coretask.Create) []any {
	key, most := coretask.RequestedConcurrency(c.Context)
	parent, state := tracing.TraceContextStrings(c.Context)
	return []any{
		"command", c.Command, "payload", c.Payload, "priority", c.Priority, "webhook", c.Webhook, "maxAttempts", c.MaxAttempts,
		"idempotencyKey", c.IdempotencyKey, "deduplicationKey", c.DeduplicationKey, "taskId", c.TaskID, "runAt", c.RunAt, "delaySeconds", c.DelaySeconds, "tenantId", c.TenantID,
		"expiresAt", coretask.RequestedExpiry(c.Context), "maxDeferrals", coretask.RequestedMaxDeferrals(c.Context), "metadata", coretask.RequestedMetadata(c.Context),
		"concurrencyKey", key, "concurrencyLimit", most, "traceParent", parent, "traceState", state,
	}
}

func (a askedScheduler) CreateTask(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, maxAttempts int, idempotencyKey, deduplicationKey, taskID string, runAt time.Time, delaySeconds int, tenantID string) (*domain.Task, error) {
	a.record("CreateTask", create(coretask.Create{
		Context: ctx, Command: cmd, Payload: payload, Priority: priority, Webhook: webhook, MaxAttempts: maxAttempts,
		IdempotencyKey: idempotencyKey, DeduplicationKey: deduplicationKey, TaskID: taskID, RunAt: runAt, DelaySeconds: delaySeconds, TenantID: tenantID,
	})...)
	return a.SchedulerService.CreateTask(ctx, cmd, payload, priority, webhook, maxAttempts, idempotencyKey, deduplicationKey, taskID, runAt, delaySeconds, tenantID)
}

func (a askedScheduler) CreateTasks(creates []coretask.Create) []coretask.Created {
	for _, c := range creates {
		a.record("CreateTasks", create(c)...)
	}
	return a.SchedulerService.CreateTasks(creates)
}

func (a askedScheduler) ClaimTask(ctx context.Context, workerID string, commands []domain.Command, leaseSeconds, waitSeconds int, tenantID string) (*domain.Task, bool, error) {
	a.record("ClaimTask", "workerId", workerID, "commands", commands, "leaseSeconds", leaseSeconds, "waitSeconds", waitSeconds, "tenantId", tenantID)
	return a.SchedulerService.ClaimTask(ctx, workerID, commands, leaseSeconds, waitSeconds, tenantID)
}

func (a askedScheduler) ClaimManyTasks(ctx context.Context, workerID string, commands []domain.Command, leaseSeconds, waitSeconds, most int, tenantID string) ([]*domain.Task, error) {
	a.record("ClaimManyTasks", "workerId", workerID, "commands", commands, "leaseSeconds", leaseSeconds, "waitSeconds", waitSeconds, "count", most, "tenantId", tenantID)
	return a.SchedulerService.ClaimManyTasks(ctx, workerID, commands, leaseSeconds, waitSeconds, most, tenantID)
}

func (a askedScheduler) AwaitTask(ctx, wait context.Context, workerID string, commands []domain.Command, leaseSeconds int, tenantID string) (*domain.Task, error) {
	a.record("AwaitTask", "workerId", workerID, "commands", commands, "leaseSeconds", leaseSeconds, "tenantId", tenantID)
	return a.SchedulerService.AwaitTask(ctx, wait, workerID, commands, leaseSeconds, tenantID)
}

func (a askedScheduler) AwaitManyTasks(ctx, wait context.Context, workerID string, commands []domain.Command, leaseSeconds, most int, tenantID string) ([]*domain.Task, error) {
	a.record("AwaitManyTasks", "workerId", workerID, "commands", commands, "leaseSeconds", leaseSeconds, "count", most, "tenantId", tenantID)
	return a.SchedulerService.AwaitManyTasks(ctx, wait, workerID, commands, leaseSeconds, most, tenantID)
}

func (a askedScheduler) Heartbeat(ctx context.Context, taskID, workerID, tenantID string, extendSeconds int) (coretask.Extended, error) {
	a.record("Heartbeat", "taskId", taskID, "workerId", workerID, "tenantId", tenantID, "extendSeconds", extendSeconds)
	return a.SchedulerService.Heartbeat(ctx, taskID, workerID, tenantID, extendSeconds)
}

func (a askedScheduler) ReportProgress(ctx context.Context, taskID, workerID, tenantID string, progress json.RawMessage) (bool, error) {
	a.record("ReportProgress", "taskId", taskID, "workerId", workerID, "tenantId", tenantID, "progress", string(progress))
	return a.SchedulerService.ReportProgress(ctx, taskID, workerID, tenantID, progress)
}

func (a askedScheduler) NackTask(ctx context.Context, taskID, workerID, tenantID string, nack coretask.Nack) (coretask.Returned, error) {
	a.record("NackTask", "taskId", taskID, "workerId", workerID, "tenantId", tenantID, "nack", nack)
	return a.SchedulerService.NackTask(ctx, taskID, workerID, tenantID, nack)
}

func (a askedScheduler) DeferTask(ctx context.Context, taskID, workerID, tenantID string, delaySeconds int, reason string) (coretask.Returned, error) {
	a.record("DeferTask", "taskId", taskID, "workerId", workerID, "tenantId", tenantID, "delaySeconds", delaySeconds, "reason", reason)
	return a.SchedulerService.DeferTask(ctx, taskID, workerID, tenantID, delaySeconds, reason)
}

func (a askedScheduler) Abandon(ctx context.Context, taskID, workerID, tenantID string) (coretask.Returned, error) {
	a.record("Abandon", "taskId", taskID, "workerId", workerID, "tenantId", tenantID)
	return a.SchedulerService.Abandon(ctx, taskID, workerID, tenantID)
}

func (a askedScheduler) CancelTask(ctx context.Context, cancel coretask.Cancel) (*domain.Task, error) {
	a.record("CancelTask", "cancel", cancel)
	return a.SchedulerService.CancelTask(ctx, cancel)
}

func (a askedScheduler) QueueStats(ctx context.Context, cmd domain.Command, tenantID string) (*domain.QueueStats, error) {
	a.record("QueueStats", "command", cmd, "tenantId", tenantID)
	return a.SchedulerService.QueueStats(ctx, cmd, tenantID)
}

func (a askedScheduler) ListQueues(ctx context.Context, query domain.QueueQuery) (*domain.QueuePage, error) {
	a.record("ListQueues", "query", query)
	return a.SchedulerService.ListQueues(ctx, query)
}

func (a askedScheduler) ListTasks(ctx context.Context, cmd domain.Command, tenantID string, state domain.QueueState, metadata map[string]string, limit int, cursor string) (*domain.TaskPage, error) {
	a.record("ListTasks", "command", cmd, "tenantId", tenantID, "state", state, "metadata", metadata, "limit", limit, "cursor", cursor)
	return a.SchedulerService.ListTasks(ctx, cmd, tenantID, state, metadata, limit, cursor)
}

func (a askedScheduler) RequeueDLQTask(ctx context.Context, taskID string) (*domain.Task, error) {
	a.record("RequeueDLQTask", "taskId", taskID)
	return a.SchedulerService.RequeueDLQTask(ctx, taskID)
}

func (a askedScheduler) RequeueDLQ(ctx context.Context, cmd domain.Command, tenantID string, limit int) (*domain.DLQRequeue, error) {
	a.record("RequeueDLQ", "command", cmd, "tenantId", tenantID, "limit", limit)
	return a.SchedulerService.RequeueDLQ(ctx, cmd, tenantID, limit)
}

func (a askedScheduler) DeleteTask(ctx context.Context, taskID string) error {
	a.record("DeleteTask", "taskId", taskID)
	return a.SchedulerService.DeleteTask(ctx, taskID)
}

// CleanupExpired gets the time of the machine when the request names none: the handler has no
// other clock. theNow takes its place.
func (a askedScheduler) CleanupExpired(ctx context.Context, tenantID string, limit int, before time.Time) (int, error) {
	if time.Since(before).Abs() < time.Minute {
		a.machineTime, before = before.Format(time.RFC3339), theNow
	}
	a.record("CleanupExpired", "tenantId", tenantID, "limit", limit, "before", before)
	return a.SchedulerService.CleanupExpired(ctx, tenantID, limit, before)
}

// askedResults writes down what the service for results is asked for, and lets it answer.
type askedResults struct {
	services.ResultsService
	*asked
}

func (a askedResults) Submit(ctx context.Context, taskID string, req domain.SubmitResultRequest) (*domain.ResultRecord, error) {
	a.record("Submit", "taskId", taskID, "tenantId", req.TenantID, "submitted", req)
	return a.ResultsService.Submit(ctx, taskID, req)
}

func (a askedResults) BatchSubmit(ctx context.Context, items []domain.BatchSubmitItem) ([]domain.BatchSubmitResponse, error) {
	for _, item := range items {
		a.record("BatchSubmit", "taskId", item.TaskID, "tenantId", item.SubmitResultRequest.TenantID, "submitted", item.SubmitResultRequest)
	}
	return a.ResultsService.BatchSubmit(ctx, items)
}
