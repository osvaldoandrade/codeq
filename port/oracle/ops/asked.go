//nolint:revive,goconst // the interfaces of the handlers say what the methods do, and the names of their arguments are a table.
package ops

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/internal/core/fanout"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/observability/tracing"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// asked is a service behind the handlers of the API. It writes down what it is
// asked for, which is how a handler has read the request, and answers the same each
// time.
type asked struct {
	calls []call
	// now is the text of the time at which the request came, when a handler has asked
	// with it. The oracle answers "now" in its place.
	now string
}

// call is one call of a service: its name, and its arguments by theirs.
type call struct {
	Call string         `json:"call"`
	With map[string]any `json:"with"`
}

// with is a list of names and values.
func (a *asked) record(name string, with ...any) {
	values := make(map[string]any, len(with)/2)
	for pair := range slices.Chunk(with, 2) {
		values[pair[0].(string)] = pair[1] //nolint:forcetypeassert // the names are constants here.
	}
	a.calls = append(a.calls, call{name, values})
}

// theTime is the time of everything in the answers.
var theTime = time.Date(2026, 10, 19, 12, 30, 59, 123456789, time.UTC)

// theTask is the task that every request finds.
func theTask(id string) *domain.Task {
	claimed := theTime.Add(time.Second)
	return &domain.Task{
		ID: id, Command: "render", Payload: `{"html":"\u003cb\u003e"}`, Priority: 5, Status: domain.StatusInProgress, LastKnownLocation: domain.LocationInProgress,
		WorkerID: "w1", LeaseUntil: coretask.LeaseText(claimed.Add(time.Minute)), ClaimedAt: &claimed, Attempts: 1, MaxAttempts: 3, TenantID: "acme", CreatedAt: theTime, UpdatedAt: claimed,
	}
}

func theResult(id string, status domain.TaskStatus) *domain.ResultRecord {
	return &domain.ResultRecord{TaskID: id, Status: status, CompletedAt: theTime}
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

func (a *asked) CreateTask(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, maxAttempts int, idempotencyKey, deduplicationKey, taskID string, runAt time.Time, delaySeconds int, tenantID string) (*domain.Task, error) {
	a.record("CreateTask", create(coretask.Create{
		Context: ctx, Command: cmd, Payload: payload, Priority: priority, Webhook: webhook, MaxAttempts: maxAttempts,
		IdempotencyKey: idempotencyKey, DeduplicationKey: deduplicationKey, TaskID: taskID, RunAt: runAt, DelaySeconds: delaySeconds, TenantID: tenantID,
	})...)
	return theTask("t1"), nil
}

func (a *asked) CreateTasks(creates []coretask.Create) []coretask.Created {
	made := make([]coretask.Created, len(creates))
	for i, c := range creates {
		a.record("CreateTasks", create(c)...)
		made[i].Task = theTask("t1")
	}
	return made
}

func (a *asked) Publish(ctx context.Context, m fanout.Message, runAt time.Time, delaySeconds int) (fanout.Published, error) {
	parent, state := tracing.TraceContextStrings(ctx)
	a.record("Publish", "message", m, "runAt", runAt, "delaySeconds", delaySeconds, "traceParent", parent, "traceState", state)
	published := fanout.Published{MessageID: "m1"}
	published.Add("mail", "search")
	return published, nil
}

func (a *asked) ReleaseClaims(context.Context, []*domain.Task) {}

func (a *asked) ClaimTask(_ context.Context, workerID string, commands []domain.Command, leaseSeconds, waitSeconds int, tenantID string) (*domain.Task, bool, error) {
	a.record("ClaimTask", "workerId", workerID, "commands", commands, "leaseSeconds", leaseSeconds, "waitSeconds", waitSeconds, "tenantId", tenantID)
	return theTask("t1"), true, nil
}

func (a *asked) ClaimManyTasks(_ context.Context, workerID string, commands []domain.Command, leaseSeconds, waitSeconds, most int, tenantID string) ([]*domain.Task, error) {
	a.record("ClaimManyTasks", "workerId", workerID, "commands", commands, "leaseSeconds", leaseSeconds, "waitSeconds", waitSeconds, "count", most, "tenantId", tenantID)
	return []*domain.Task{theTask("t1")}, nil
}

func (a *asked) GetTask(_ context.Context, id string) (*domain.Task, error) { return theTask(id), nil }

func (a *asked) Heartbeat(_ context.Context, taskID, workerID, tenantID string, extendSeconds int) (coretask.Extended, error) {
	a.record("Heartbeat", "taskId", taskID, "workerId", workerID, "tenantId", tenantID, "extendSeconds", extendSeconds)
	return coretask.Extended{LeaseUntil: coretask.LeaseText(theTime)}, nil
}

func (a *asked) ReportProgress(_ context.Context, taskID, workerID, tenantID string, progress json.RawMessage) (bool, error) {
	a.record("ReportProgress", "taskId", taskID, "workerId", workerID, "tenantId", tenantID, "progress", string(progress))
	return true, nil
}

func (a *asked) NackTask(_ context.Context, taskID, workerID, tenantID string, nack coretask.Nack) (coretask.Returned, error) {
	a.record("NackTask", "taskId", taskID, "workerId", workerID, "tenantId", tenantID, "nack", nack)
	return coretask.Returned{Task: theTask(taskID), DelaySeconds: nack.DelaySeconds}, nil
}

func (a *asked) DeferTask(_ context.Context, taskID, workerID, tenantID string, delaySeconds int, reason string) (coretask.Returned, error) {
	a.record("DeferTask", "taskId", taskID, "workerId", workerID, "tenantId", tenantID, "delaySeconds", delaySeconds, "reason", reason)
	return coretask.Returned{Task: theTask(taskID), DelaySeconds: delaySeconds, Deferred: true}, nil
}

func (a *asked) Abandon(_ context.Context, taskID, workerID, tenantID string) (coretask.Returned, error) {
	a.record("Abandon", "taskId", taskID, "workerId", workerID, "tenantId", tenantID)
	return coretask.Returned{Task: theTask(taskID)}, nil
}

func (a *asked) TaskToCancel(_ context.Context, id string) (*domain.Task, error) {
	return theTask(id), nil
}

func (a *asked) CancelTask(_ context.Context, cancel coretask.Cancel) (*domain.Task, error) {
	a.record("CancelTask", "cancel", cancel)
	return theTask(cancel.TaskID), nil
}

func (a *asked) QueueStats(_ context.Context, cmd domain.Command, tenantID string) (*domain.QueueStats, error) {
	a.record("QueueStats", "command", cmd, "tenantId", tenantID)
	return &domain.QueueStats{Command: cmd, Ready: 2, ReadyByPriority: []domain.PriorityCount{{Priority: 9, Count: 2}}, DispatchStats: &domain.DispatchStats{InFlight: 1, MaxDispatchPerSecond: 2.5}}, nil
}

func (a *asked) ListQueues(_ context.Context, query domain.QueueQuery) (*domain.QueuePage, error) {
	a.record("ListQueues", "query", query)
	return &domain.QueuePage{Queues: []domain.QueueStats{{Command: "render", TenantID: "acme"}}, NextCursor: "next"}, nil
}

func (a *asked) ListTasks(_ context.Context, cmd domain.Command, tenantID string, state domain.QueueState, metadata map[string]string, limit int, cursor string) (*domain.TaskPage, error) {
	a.record("ListTasks", "command", cmd, "tenantId", tenantID, "state", state, "metadata", metadata, "limit", limit, "cursor", cursor)
	return &domain.TaskPage{Tasks: []*domain.Task{theTask("t1")}}, nil
}

func (a *asked) Pause(_ context.Context, cmd domain.Command, tenantID, by, reason string) (domain.QueuePause, error) {
	a.record("Pause", "command", cmd, "tenantId", tenantID, "by", by, "reason", reason)
	at := theTime
	return domain.QueuePause{Paused: true, PausedAt: &at, PausedBy: by, PauseReason: reason}, nil
}

func (a *asked) Resume(_ context.Context, cmd domain.Command, tenantID, by, reason string) error {
	a.record("Resume", "command", cmd, "tenantId", tenantID, "by", by, "reason", reason)
	return nil
}

func (a *asked) Purge(_ context.Context, cmd domain.Command, tenantID, by string, state domain.QueueState, limit int) (*domain.QueuePurge, error) {
	a.record("Purge", "command", cmd, "tenantId", tenantID, "by", by, "state", state, "limit", limit)
	return &domain.QueuePurge{Purged: 1, Remaining: true}, nil
}

func (a *asked) RequeueDLQTask(_ context.Context, taskID string) (*domain.Task, error) {
	a.record("RequeueDLQTask", "taskId", taskID)
	return theTask(taskID), nil
}

func (a *asked) RequeueDLQ(_ context.Context, cmd domain.Command, tenantID string, limit int) (*domain.DLQRequeue, error) {
	a.record("RequeueDLQ", "command", cmd, "tenantId", tenantID, "limit", limit)
	return &domain.DLQRequeue{Requeued: 1}, nil
}

func (a *asked) DeleteTask(_ context.Context, taskID string) error {
	a.record("DeleteTask", "taskId", taskID)
	return nil
}

func (a *asked) CleanupExpired(_ context.Context, tenantID string, limit int, before time.Time) (int, error) {
	shown := before.Format(time.RFC3339Nano)
	if time.Since(before).Abs() < time.Hour {
		shown, a.now = "now", before.Format(time.RFC3339)
	}
	a.record("CleanupExpired", "tenantId", tenantID, "limit", limit, "before", shown)
	return 3, nil
}

func (a *asked) Submit(_ context.Context, taskID string, req domain.SubmitResultRequest) (*domain.ResultRecord, error) {
	a.record("Submit", "taskId", taskID, "tenantId", req.TenantID, "submitted", req)
	return theResult(taskID, req.Status), nil
}

func (a *asked) Get(_ context.Context, taskID string) (*domain.ResultRecord, *domain.Task, error) {
	return theResult(taskID, domain.StatusCompleted), theTask(taskID), nil
}

func (a *asked) BatchSubmit(_ context.Context, items []domain.BatchSubmitItem) ([]domain.BatchSubmitResponse, error) {
	answers := make([]domain.BatchSubmitResponse, len(items))
	for i, item := range items {
		a.record("BatchSubmit", "taskId", item.TaskID, "tenantId", item.SubmitResultRequest.TenantID, "submitted", item.SubmitResultRequest)
		answers[i] = domain.BatchSubmitResponse{TaskID: item.TaskID, Result: theResult(item.TaskID, item.SubmitResultRequest.Status)}
	}
	return answers, nil
}

// askedSchedules, askedTopics, askedSubscriptions and askedCallbacks are asked for the
// handlers whose services have methods with the same names.
type (
	askedSchedules     struct{ *asked }
	askedTopics        struct{ *asked }
	askedSubscriptions struct{ *asked }
	askedCallbacks     struct{ *asked }
	askedTrail         struct{ *asked }
)

func (a askedSchedules) Upsert(_ context.Context, tenantID, name string, spec schedule.Spec) (schedule.Schedule, bool, error) {
	a.record("UpsertSchedule", "tenantId", tenantID, "name", name, "spec", spec)
	return schedule.Schedule{ScheduleID: schedule.PhysicalID(tenantID, name), TenantID: tenantID, Name: name, Spec: spec, Version: 1, CreatedAt: theTime, UpdatedAt: theTime}, true, nil
}

func (a askedSchedules) Get(_ context.Context, tenantID, name string) (schedule.Schedule, error) {
	return schedule.Schedule{}, &schedule.NotFoundError{ScheduleID: schedule.PhysicalID(tenantID, name)}
}

func (a askedSchedules) List(_ context.Context, tenantID string) ([]schedule.Schedule, error) {
	a.record("ListSchedules", "tenantId", tenantID)
	return nil, nil
}

func (a askedSchedules) ListPage(_ context.Context, tenantID string, limit int, cursor string) (schedule.Page, error) {
	a.record("ListSchedulePage", "tenantId", tenantID, "limit", limit, "cursor", cursor)
	return schedule.Page{Schedules: []schedule.Schedule{}}, nil
}

func (a askedSchedules) Delete(_ context.Context, tenantID, name string) error {
	a.record("DeleteSchedule", "tenantId", tenantID, "name", name)
	return nil
}

func (a askedSchedules) Run(_ context.Context, tenantID, name string, grant schedule.CommandGrant) (*domain.Task, error) {
	a.record("RunSchedule", "tenantId", tenantID, "name", name, "mayCreateReserved", grant.MayCreate("cf-build"))
	return theTask("t1"), nil
}

func (a askedTopics) Upsert(_ context.Context, tenantID, name string, policy queuetopic.Policy) (topic queuetopic.Topic, created, changed bool, err error) {
	a.record("UpsertTopic", "tenantId", tenantID, "name", name, "policy", policy)
	return queuetopic.Topic{TopicID: queuetopic.PhysicalID(tenantID, name), TenantID: tenantID, TopicName: name, Policy: policy, Version: 1, CreatedAt: theTime, UpdatedAt: theTime}, true, true, nil
}

func (a askedTopics) Get(_ context.Context, tenantID, name string) (queuetopic.Topic, error) {
	a.record("GetTopic", "tenantId", tenantID, "name", name)
	return queuetopic.Topic{TenantID: tenantID, TopicName: name, CreatedAt: theTime, UpdatedAt: theTime}, nil
}

func (a askedTopics) List(_ context.Context, tenantID string, limit int, cursor string) (queuetopic.Page, error) {
	a.record("ListTopics", "tenantId", tenantID, "limit", limit, "cursor", cursor)
	return queuetopic.Page{Topics: []queuetopic.Topic{}}, nil
}

func (a askedTopics) Delete(_ context.Context, tenantID, name string) error {
	a.record("DeleteTopic", "tenantId", tenantID, "name", name)
	return nil
}

func (a askedSubscriptions) Upsert(_ context.Context, tenantID, topicName, name string, policy queuetopic.Policy, filter *queuetopic.Filter) (queuetopic.Subscription, bool, error) {
	a.record("UpsertSubscription", "tenantId", tenantID, "topicName", topicName, "name", name, "policy", policy, "filter", filter)
	return queuetopic.Subscription{
		TenantID: tenantID, TopicName: topicName, Name: name, Command: queuetopic.SubscriptionCommand(topicName, name), Policy: policy, Filter: filter, Version: 1, CreatedAt: theTime, UpdatedAt: theTime,
	}, true, nil
}

func (a askedSubscriptions) Get(_ context.Context, tenantID, topicName, name string) (queuetopic.Subscription, error) {
	a.record("GetSubscription", "tenantId", tenantID, "topicName", topicName, "name", name)
	return queuetopic.Subscription{}, nil
}

func (a askedSubscriptions) List(_ context.Context, tenantID, topicName string, limit int, cursor string) (queuetopic.SubscriptionPage, error) {
	a.record("ListSubscriptions", "tenantId", tenantID, "topicName", topicName, "limit", limit, "cursor", cursor)
	return queuetopic.SubscriptionPage{Subscriptions: []queuetopic.Subscription{}}, nil
}

func (a askedSubscriptions) Delete(_ context.Context, tenantID, topicName, name, by string, purge bool) error {
	a.record("DeleteSubscription", "tenantId", tenantID, "topicName", topicName, "name", name, "by", by, "purge", purge)
	return nil
}

func (a askedCallbacks) List(_ context.Context, tenantID string, state callback.State, limit int, cursor string) (*callback.Page, error) {
	a.record("ListCallbacks", "tenantId", tenantID, "state", state, "limit", limit, "cursor", cursor)
	task := theTask("t1")
	task.Status, task.Webhook = domain.StatusCompleted, "https://hooks.example/a?b=c&d=e"
	event := callback.NewEvent("evt-t1", task, "", nil, theTime)
	return &callback.Page{Deliveries: []callback.Delivery{callback.NewDelivery(event, task, theTime)}, NextCursor: "next"}, nil
}

func (a askedCallbacks) Redeliver(_ context.Context, tenantID, eventID string) error {
	a.record("Redeliver", "tenantId", tenantID, "eventId", eventID)
	return nil
}

func (a askedTrail) Open(audit.Subject) *audit.Entry                    { return nil }
func (a askedTrail) Finish(context.Context, *audit.Entry, audit.Answer) {}

func (a askedTrail) List(_ context.Context, query audit.Query) (audit.Page, error) {
	a.record("ListAudit", "query", query)
	return audit.Page{Records: []audit.Record{{ID: "e1", At: theTime, TenantID: "acme", Actor: "root", Action: query.Action, Detail: map[string]any{audit.DetailReason: "<late>", audit.DetailPurged: 2}}}}, nil
}
