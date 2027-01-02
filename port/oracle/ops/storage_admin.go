//nolint:revive,goconst // the interfaces of the services say what the methods do, and the names of their arguments are a table.
package ops

import (
	"context"
	"errors"
	"time"

	schedulesapp "github.com/osvaldoandrade/codeq/internal/application/schedules"
	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/internal/core/fanout"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The topic that is there, with the subscriptions mail and search.
const theTopic = "orders"

// theCallback is the one that is there. It did not arrive.
const theCallback = "evt-0011223344556677-t1"

// thePolicy is that of the topic and of its subscriptions.
var thePolicy = queuetopic.Policy{PriorityTiers: []int{0, 5}, MaxAttempts: 5}

// What is stored of everything but the tasks.
type (
	askedQueues    struct{ *asked }
	askedCallbacks struct{ *asked }
	askedTopics    struct{ *asked }
	askedMessages  struct{ *asked }
	askedSchedules struct{ *asked }
	askedTrail     struct{ *asked }
)

func (a askedQueues) Pause(_ context.Context, cmd domain.Command, tenantID string, pause domain.QueuePause) (domain.QueuePause, bool, error) {
	a.record("Pause", "command", cmd, "tenantId", tenantID, "pause", pause)
	pause.Paused = true
	return pause, true, nil
}

func (a askedQueues) Resume(_ context.Context, cmd domain.Command, tenantID string) (domain.QueuePause, error) {
	a.record("Resume", "command", cmd, "tenantId", tenantID)
	return domain.QueuePause{}, nil
}

func (a askedCallbacks) List(_ context.Context, tenantID string, state callback.State, limit int, cursor string) (*callback.Page, error) {
	a.record("ListCallbacks", "tenantId", tenantID, "state", state, "limit", limit, "cursor", cursor)
	if cursor != "" {
		return nil, domain.ErrInvalidCursor
	}
	task, err := theTask(taskDone)
	task.Webhook = "https://hooks.example/a?b=c&d=e"
	event := callback.NewEvent(theCallback, task, "", nil, theTime)
	return &callback.Page{Deliveries: []callback.Delivery{callback.NewDelivery(event, task, theTime)}}, err
}

func (a askedCallbacks) Redeliver(ctx context.Context, tenantID, eventID string) error {
	a.record("Redeliver", "tenantId", tenantID, "eventId", eventID)
	if eventID != theCallback {
		return pebblestore.ErrNoCallback
	}
	audit.FromContext(ctx).Text(audit.DetailTaskID, taskHeld)
	return nil
}

func (a askedTopics) Upsert(ctx context.Context, desired queuetopic.Topic) (topic queuetopic.Topic, created, changed bool, err error) {
	a.record("UpsertTopic", "topic", desired)
	a.audited(ctx, 0, 1)
	desired.Version = 1
	return desired, true, true, nil
}

func (a askedTopics) Get(_ context.Context, tenantID, name string) (queuetopic.Topic, error) {
	a.record("GetTopic", "tenantId", tenantID, "name", name)
	return findTopic(tenantID, name)
}

func findTopic(tenantID, name string) (queuetopic.Topic, error) {
	if tenantID != theTenant || name != theTopic {
		return queuetopic.Topic{}, &queuetopic.NotFoundError{TopicID: queuetopic.PhysicalID(tenantID, name)}
	}
	topic, err := queuetopic.New(tenantID, name, thePolicy, theTime)
	topic.Version = 1
	return topic, err
}

func (a askedTopics) List(_ context.Context, tenantID string, limit int, cursor string) (queuetopic.Page, error) {
	a.record("ListTopics", "tenantId", tenantID, "limit", limit, "cursor", cursor)
	if cursor != "" {
		return queuetopic.Page{}, domain.ErrInvalidCursor
	}
	topic, err := findTopic(tenantID, theTopic)
	return queuetopic.Page{Topics: []queuetopic.Topic{topic}}, err
}

func (a askedTopics) Delete(ctx context.Context, tenantID, name string) error {
	a.record("DeleteTopic", "tenantId", tenantID, "name", name)
	if _, err := findTopic(tenantID, name); err != nil {
		audit.FromContext(ctx).Versions(0, 0)
		return nil //nolint:nilerr // there is nothing to delete.
	}
	return &queuetopic.SubscribedError{TopicID: queuetopic.PhysicalID(tenantID, name)}
}

func (a askedTopics) UpsertSubscription(ctx context.Context, desired queuetopic.Subscription) (queuetopic.Subscription, bool, error) {
	a.record("UpsertSubscription", "subscription", desired)
	if _, err := findTopic(desired.TenantID, desired.TopicName); err != nil {
		return queuetopic.Subscription{}, false, err
	}
	a.audited(ctx, 0, 1)
	desired.Version = 1
	return desired, true, nil
}

func (a askedTopics) GetSubscription(_ context.Context, tenantID, topicName, name string) (queuetopic.Subscription, error) {
	a.record("GetSubscription", "tenantId", tenantID, "topicName", topicName, "name", name)
	return findSubscription(tenantID, topicName, name)
}

func findSubscription(tenantID, topicName, name string) (queuetopic.Subscription, error) {
	if _, err := findTopic(tenantID, topicName); err != nil || name != "mail" && name != "search" {
		return queuetopic.Subscription{}, &queuetopic.SubscriptionNotFoundError{TopicID: queuetopic.PhysicalID(tenantID, topicName), Name: name}
	}
	subscription, err := queuetopic.NewSubscription(tenantID, topicName, name, thePolicy, nil, theTime)
	subscription.Version = 1
	return subscription, err
}

func (a askedTopics) Subscriptions(_ context.Context, tenantID, topicName string, limit int, cursor string) (queuetopic.SubscriptionPage, error) {
	a.record("ListSubscriptions", "tenantId", tenantID, "topicName", topicName, "limit", limit, "cursor", cursor)
	if cursor != "" {
		return queuetopic.SubscriptionPage{}, domain.ErrInvalidCursor
	}
	if _, err := findTopic(tenantID, topicName); err != nil {
		return queuetopic.SubscriptionPage{}, err
	}
	mail, err := findSubscription(tenantID, topicName, "mail")
	search, second := findSubscription(tenantID, topicName, "search")
	return queuetopic.SubscriptionPage{Subscriptions: []queuetopic.Subscription{mail, search}}, errors.Join(err, second)
}

func (a askedTopics) DeleteSubscription(ctx context.Context, tenantID, topicName, name string, vacate func(context.Context) error) error {
	a.record("DeleteSubscription", "tenantId", tenantID, "topicName", topicName, "name", name)
	if _, err := findSubscription(tenantID, topicName, name); err != nil {
		return nil //nolint:nilerr // there is nothing to delete.
	}
	if err := vacate(ctx); err != nil {
		return err
	}
	a.audited(ctx, 1, 0)
	return nil
}

// AllowsPriority and RequiresExpiry are of a queue without a topic.
func (askedTopics) AllowsPriority(context.Context, domain.Command, string, int) (bool, error) {
	return true, nil
}

func (askedTopics) RequiresExpiry(context.Context, domain.Command, string) (bool, error) {
	return false, nil
}

// Publish leaves out the ID that the server gives a message without one.
func (a askedMessages) Publish(_ context.Context, m fanout.Message) (fanout.Published, error) {
	if !m.Named {
		m.ID = "m1"
	}
	payload := m.Payload
	m.Payload = ""
	a.record("Publish", "message", m, "payload", payload)
	published := fanout.Published{MessageID: m.ID}
	if _, err := findTopic(m.TenantID, m.Topic); err != nil {
		return published, err
	}
	if err := checkPriority(thePolicy, m.Priority); err != nil {
		return published, err
	}
	published.Add("mail", "search")
	return published, nil
}

func (a askedSchedules) Upsert(ctx context.Context, desired schedule.Schedule) (schedule.Schedule, bool, error) {
	a.record("UpsertSchedule", "schedule", desired)
	entry := audit.FromContext(ctx)
	entry.Text(audit.DetailCommand, desired.Spec.Command)
	entry.Flag(audit.DetailPaused, desired.Spec.Paused)
	a.audited(ctx, 0, 1)
	desired.Version = 1
	return desired, true, nil
}

func (a askedSchedules) Get(_ context.Context, tenantID, name string) (schedule.Schedule, error) {
	a.record("GetSchedule", "tenantId", tenantID, "name", name)
	return findSchedule(tenantID, name)
}

// findSchedule finds nightly, for the queue that has tasks, and build, for a reserved command.
func findSchedule(tenantID, name string) (schedule.Schedule, error) {
	command, found := map[string]string{"build": "cf-build", "nightly": theQueue}[name]
	if !found || tenantID != theTenant {
		return schedule.Schedule{}, &schedule.NotFoundError{ScheduleID: schedule.PhysicalID(tenantID, name)}
	}
	sc, err := schedule.New(tenantID, name, schedule.Spec{Cron: "0 3 * * *", Timezone: "UTC", Command: command, Payload: []byte(`{"n":1}`)}, schedulesapp.ParseCron, theTime)
	sc.Version = 1
	return sc, err
}

func (a askedSchedules) Current(_ context.Context, tenantID, name string) (schedule.Schedule, error) {
	return findSchedule(tenantID, name)
}

func (a askedSchedules) List(ctx context.Context, tenantID string) ([]schedule.Schedule, error) {
	page, err := a.ListPage(ctx, tenantID, 0, "")
	return page.Schedules, err
}

func (a askedSchedules) ListPage(_ context.Context, tenantID string, limit int, cursor string) (schedule.Page, error) {
	a.record("ListSchedules", "tenantId", tenantID, "limit", limit, "cursor", cursor)
	if cursor != "" {
		return schedule.Page{}, domain.ErrInvalidCursor
	}
	page := schedule.Page{Schedules: []schedule.Schedule{}}
	for _, name := range []string{"build", "nightly"} {
		if found, err := findSchedule(tenantID, name); err == nil {
			page.Schedules = append(page.Schedules, found)
		}
	}
	return page, nil
}

func (a askedSchedules) Delete(ctx context.Context, tenantID, name string) error {
	a.record("DeleteSchedule", "tenantId", tenantID, "name", name)
	if found, err := findSchedule(tenantID, name); err == nil {
		a.audited(ctx, found.Version, 0)
	}
	return nil
}

func (a askedSchedules) Due(context.Context, time.Time) ([]schedule.Schedule, error) { return nil, nil }

func (a askedSchedules) Advance(context.Context, string, schedule.Step) (schedule.Schedule, bool, error) {
	return schedule.Schedule{}, false, nil
}

func (a askedSchedules) RecordRun(_ context.Context, scheduleID string, run schedule.Run) error {
	a.record("RecordRun", "scheduleId", scheduleID, "run", run)
	return nil
}

// audited puts the record of a write into its batch, as the store does, with the versions of
// what is written.
func (a *asked) audited(ctx context.Context, before, after int64) {
	entry := audit.FromContext(ctx)
	entry.Versions(before, after)
	entry.Stage(askedTrail{a}.Append)
	entry.Applied()
}

// Append leaves out the ID of the record, which is a new one each time.
func (a askedTrail) Append(record audit.Record) error {
	record.ID = ""
	if a.writes != nil {
		if err := a.writes(); err != nil {
			a.record("AppendAudit", "record", record, "refused", true)
			return err
		}
	}
	a.record("AppendAudit", "record", record)
	return nil
}

func (a askedTrail) List(_ context.Context, query audit.Query) (audit.Page, error) {
	a.record("ListAudit", "query", query)
	if query.Cursor != "" {
		return audit.Page{}, domain.ErrInvalidCursor
	}
	return audit.Page{Records: []audit.Record{{ID: "e1", At: theTime, TenantID: theTenant, Actor: "root", Action: query.Action, Detail: map[string]any{audit.DetailReason: "<late>", audit.DetailPurged: 2}}}}, nil
}
