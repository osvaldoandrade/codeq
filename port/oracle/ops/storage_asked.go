//nolint:revive // the interfaces of the services say what the methods do, and the names of their arguments are a table.
package ops

import (
	"context"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/internal/core/fanout"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	"github.com/osvaldoandrade/codeq/internal/repository"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// What the services ask of the store of the server is written down here, and the store answers.
type (
	askedTasks struct {
		*pebblestore.TaskRepository
		*asked
	}
	askedQueues struct {
		*pebblestore.QueueStateStore
		*asked
	}
	askedCallbacks struct {
		pebblestore.Outboxes
		*asked
	}
	askedTopics struct {
		*pebblestore.TopicStore
		*asked
	}
	askedMessages struct {
		*pebblestore.Publisher
		*asked
	}
	askedSchedules struct {
		*pebblestore.ScheduleStore
		*asked
	}
	// askedTrail is the trail of a node that has no store, which those of a cluster are.
	askedTrail struct{ *asked }
)

// ClaimWaiter returns one that does not wait, so a claim looks for a task once.
func (askedTasks) ClaimWaiter([]domain.Command, string) repository.ClaimWaiter { return noWait{} }

type noWait struct{}

func (noWait) Wait(context.Context) bool { return false }

func (noWait) Close() {}

func (a askedTasks) PurgeQueue(ctx context.Context, cmd domain.Command, tenantID string, state domain.QueueState, limit int) (*domain.QueuePurge, error) {
	a.record("PurgeQueue", "command", cmd, "tenantId", tenantID, "state", state, "limit", limit)
	return a.TaskRepository.PurgeQueue(ctx, cmd, tenantID, state, limit)
}

func (a askedQueues) Pause(ctx context.Context, cmd domain.Command, tenantID string, pause domain.QueuePause) (domain.QueuePause, bool, error) {
	a.record("Pause", "command", cmd, "tenantId", tenantID, "pause", pause)
	return a.QueueStateStore.Pause(ctx, cmd, tenantID, pause)
}

func (a askedQueues) Resume(ctx context.Context, cmd domain.Command, tenantID string) (domain.QueuePause, error) {
	a.record("Resume", "command", cmd, "tenantId", tenantID)
	return a.QueueStateStore.Resume(ctx, cmd, tenantID)
}

func (a askedCallbacks) List(ctx context.Context, tenantID string, state callback.State, limit int, cursor string) (*callback.Page, error) {
	a.record("ListCallbacks", "tenantId", tenantID, "state", state, "limit", limit, "cursor", cursor)
	return a.Outboxes.List(ctx, tenantID, state, limit, cursor)
}

func (a askedCallbacks) Redeliver(ctx context.Context, tenantID, eventID string) error {
	a.record("Redeliver", "tenantId", tenantID, "eventId", eventID)
	return a.Outboxes.Redeliver(ctx, tenantID, eventID)
}

func (a askedTopics) Upsert(ctx context.Context, desired queuetopic.Topic) (topic queuetopic.Topic, created, changed bool, err error) {
	a.record("UpsertTopic", "topic", desired)
	return a.TopicStore.Upsert(ctx, desired)
}

func (a askedTopics) Get(ctx context.Context, tenantID, name string) (queuetopic.Topic, error) {
	a.record("GetTopic", "tenantId", tenantID, "name", name)
	return a.TopicStore.Get(ctx, tenantID, name)
}

func (a askedTopics) List(ctx context.Context, tenantID string, limit int, cursor string) (queuetopic.Page, error) {
	a.record("ListTopics", "tenantId", tenantID, "limit", limit, "cursor", cursor)
	return a.TopicStore.List(ctx, tenantID, limit, cursor)
}

func (a askedTopics) Delete(ctx context.Context, tenantID, name string) error {
	a.record("DeleteTopic", "tenantId", tenantID, "name", name)
	return a.TopicStore.Delete(ctx, tenantID, name)
}

func (a askedTopics) UpsertSubscription(ctx context.Context, desired queuetopic.Subscription) (queuetopic.Subscription, bool, error) {
	a.record("UpsertSubscription", "subscription", desired)
	return a.TopicStore.UpsertSubscription(ctx, desired)
}

func (a askedTopics) GetSubscription(ctx context.Context, tenantID, topicName, name string) (queuetopic.Subscription, error) {
	a.record("GetSubscription", "tenantId", tenantID, "topicName", topicName, "name", name)
	return a.TopicStore.GetSubscription(ctx, tenantID, topicName, name)
}

func (a askedTopics) Subscriptions(ctx context.Context, tenantID, topicName string, limit int, cursor string) (queuetopic.SubscriptionPage, error) {
	a.record("ListSubscriptions", "tenantId", tenantID, "topicName", topicName, "limit", limit, "cursor", cursor)
	return a.TopicStore.Subscriptions(ctx, tenantID, topicName, limit, cursor)
}

func (a askedTopics) DeleteSubscription(ctx context.Context, tenantID, topicName, name string, vacate func(context.Context) error) error {
	a.record("DeleteSubscription", "tenantId", tenantID, "topicName", topicName, "name", name)
	return a.TopicStore.DeleteSubscription(ctx, tenantID, topicName, name, vacate)
}

// Publish writes the payload down by itself, because it can be no UTF-8, and so the time, which
// can be one that JSON does not have.
func (a askedMessages) Publish(ctx context.Context, m fanout.Message) (fanout.Published, error) {
	rest := m
	rest.Payload, rest.VisibleAt = "", time.Time{}
	a.record("Publish", "message", rest, "payload", m.Payload, "visibleAt", m.VisibleAt)
	return a.Publisher.Publish(ctx, m)
}

func (a askedSchedules) Upsert(ctx context.Context, desired schedule.Schedule) (schedule.Schedule, bool, error) {
	a.record("UpsertSchedule", "schedule", desired)
	return a.ScheduleStore.Upsert(ctx, desired)
}

func (a askedSchedules) Get(ctx context.Context, tenantID, name string) (schedule.Schedule, error) {
	a.record("GetSchedule", "tenantId", tenantID, "name", name)
	return a.ScheduleStore.Get(ctx, tenantID, name)
}

func (a askedSchedules) ListPage(ctx context.Context, tenantID string, limit int, cursor string) (schedule.Page, error) {
	a.record("ListSchedules", "tenantId", tenantID, "limit", limit, "cursor", cursor)
	return a.ScheduleStore.ListPage(ctx, tenantID, limit, cursor)
}

func (a askedSchedules) Delete(ctx context.Context, tenantID, name string) error {
	a.record("DeleteSchedule", "tenantId", tenantID, "name", name)
	return a.ScheduleStore.Delete(ctx, tenantID, name)
}

func (a askedSchedules) RecordRun(ctx context.Context, scheduleID string, run schedule.Run) error {
	a.record("RecordRun", "scheduleId", scheduleID, "run", run)
	return a.ScheduleStore.RecordRun(ctx, scheduleID, run)
}

// askedAudit is the trail of a server with a store. What the store takes, storage.left finds in
// it.
type askedAudit struct {
	*pebblestore.AuditStore
	*asked
}

func (a askedAudit) List(ctx context.Context, query audit.Query) (audit.Page, error) {
	a.record("ListAudit", "query", query)
	return a.AuditStore.List(ctx, query)
}

// Append leaves out the ID of the record, which is a new one each time.
func (a askedTrail) Append(record audit.Record) error {
	record.ID = ""
	if err := a.writes(); err != nil {
		a.record("AppendAudit", "record", record, "refused", true)
		return err
	}
	a.record("AppendAudit", "record", record)
	return nil
}

// List has nothing to list: no question of a cluster is for it.
func (askedTrail) List(context.Context, audit.Query) (audit.Page, error) { return audit.Page{}, nil }
