package adminclient_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/onenode"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/adminclient"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// These tests are about what an administrator does with a real server, which holds every
// request and every answer to the OpenAPI document. The tests of what the client does when
// the server fails are in the package itself.

const command = onenode.Command

func startServer(t *testing.T, change ...func(*config.Config)) (*onenode.Server, *adminclient.Client) {
	t.Helper()
	s := onenode.New(t, change...)
	c, err := adminclient.New(adminclient.Config{HTTPBaseURL: "http://" + s.Address, Token: onenode.Token, Insecure: true, HTTPTransport: s.Net.HTTP()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return s, c
}

// must returns the result of a call that has to succeed.
func must[T any](v T, err error) func(t *testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

// all returns the items of a list.
func all[T any](t *testing.T, items iter.Seq2[T, error]) []T {
	t.Helper()
	var found []T
	for item, err := range items {
		if err != nil {
			t.Fatal(err)
		}
		found = append(found, item)
	}
	return found
}

// expectNames fails the test unless the items of a list have these names, in this order.
func expectNames[T any](t *testing.T, items iter.Seq2[T, error], name func(T) string, want ...string) {
	t.Helper()
	var got []string
	for _, item := range all(t, items) {
		got = append(got, name(item))
	}
	if !slices.Equal(got, want) {
		t.Errorf("the list has %q, want %q", got, want)
	}
}

// fail has a worker fail a task for good.
func fail(t *testing.T, s *onenode.Server, id string) {
	t.Helper()
	var task domain.Task
	if status := s.Call(http.MethodPost, "/tasks/claim", fmt.Sprintf(`{"commands":[%q]}`, command), &task); status != http.StatusOK || task.ID != id {
		t.Fatalf("claimed %q with %d, want %q", task.ID, status, id)
	}
	if status := s.Call(http.MethodPost, "/tasks/"+id+"/result", `{"status":"FAILED","error":"no paper"}`, nil); status != http.StatusOK {
		t.Fatalf("fail %s: %d", id, status)
	}
}

func TestTopics(t *testing.T) {
	_, c := startServer(t)
	ctx := t.Context()
	policy := adminclient.TopicPolicy{
		PriorityTiers: []int{0, 3, 5}, MaxAttempts: 4, Retry: &adminclient.RetryPolicy{Policy: "exponential", BaseSeconds: 2, MaxSeconds: 60}, DeadLetterTopicRef: "orders-dlq",
		RetentionSeconds: 3600, DLQRetentionSeconds: 7200, MaxConsumers: 20, MaxDispatchPerSecond: 2.5, DispatchBurst: 5, MaxInFlightPerKey: 2,
	}
	topic := must(c.PutTopic(ctx, "orders", policy))(t)
	if topic.Name != "orders" || topic.TenantID != "dev-tenant" || topic.Version != 1 || !reflect.DeepEqual(topic.Policy, policy) || time.Since(topic.CreatedAt) > time.Minute {
		t.Errorf("the topic is %+v", topic)
	}
	if again := must(c.PutTopic(ctx, "orders", policy))(t); !reflect.DeepEqual(again, topic) {
		t.Errorf("the same policy again makes %+v of %+v", again, topic)
	}
	// What a policy leaves out goes back to its default.
	if changed := must(c.PutTopic(ctx, "orders", adminclient.TopicPolicy{PriorityTiers: []int{0}, MaxAttempts: 1}))(t); changed.Version != 2 || changed.Policy.MaxConsumers != 0 || changed.Policy.Retry != nil {
		t.Errorf("the topic is %+v", changed)
	}
	if got := must(c.GetTopic(ctx, "orders"))(t); got.Version != 2 {
		t.Errorf("the topic is %+v", got)
	}
	if _, err := c.PutTopic(ctx, "orders", adminclient.TopicPolicy{MaxAttempts: 1}); domain.CodeOf(err) != domain.ErrValidationFailed.Code {
		t.Errorf("a topic without priorities: %v", err)
	}
	for _, name := range []string{"returns", "invoices"} {
		must(c.PutTopic(ctx, name, policy))(t)
	}
	if page := must(c.ListTopics(ctx, adminclient.TopicQuery{Limit: 2}))(t); len(page.Topics) != 2 || page.NextCursor == "" || !reflect.DeepEqual(page.Topics[0].Policy, policy) {
		t.Errorf("a page of 2 topics is %+v", page)
	}
	expectNames(t, c.Topics(ctx, adminclient.TopicQuery{Limit: 2}), func(topic *adminclient.Topic) string { return topic.Name }, "invoices", "orders", "returns")
	for range 2 {
		if err := c.DeleteTopic(ctx, "orders"); err != nil {
			t.Error(err)
		}
	}
	if _, err := c.GetTopic(ctx, "orders"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("a topic that was deleted: %v", err)
	}
}

func TestSubscriptions(t *testing.T) {
	s, c := startServer(t)
	ctx := t.Context()
	policy := adminclient.TopicPolicy{PriorityTiers: []int{0}, MaxAttempts: 3}
	must(c.PutTopic(ctx, "orders", policy))(t)
	spec := adminclient.SubscriptionSpec{
		TopicPolicy: adminclient.TopicPolicy{PriorityTiers: []int{0, 5}, MaxAttempts: 5, DeadLetterTopicRef: "orders", MaxConsumers: 2, MaxDispatchPerSecond: 2.5, DispatchBurst: 5},
		Filter:      &adminclient.SubscriptionFilter{Metadata: map[string]string{"region": "eu"}},
	}
	eu := must(c.PutSubscription(ctx, "orders", "eu", spec))(t)
	if eu.Topic != "orders" || eu.Name != "eu" || eu.Command != "orders:eu" || eu.TenantID != "dev-tenant" || eu.Version != 1 ||
		!reflect.DeepEqual(eu.Policy, spec.TopicPolicy) || !reflect.DeepEqual(eu.Filter, spec.Filter) || time.Since(eu.CreatedAt) > time.Minute {
		t.Errorf("the subscription is %+v", eu)
	}
	if again := must(c.GetSubscription(ctx, "orders", "eu"))(t); !reflect.DeepEqual(again, eu) {
		t.Errorf("the subscription is %+v, and was %+v", again, eu)
	}
	for _, name := range []string{"search", "billing"} {
		if got := must(c.PutSubscription(ctx, "orders", name, adminclient.SubscriptionSpec{TopicPolicy: policy}))(t); got.Filter != nil {
			t.Errorf("the subscription is %+v", got)
		}
	}
	if page := must(c.ListSubscriptions(ctx, "orders", adminclient.SubscriptionQuery{Limit: 2}))(t); len(page.Subscriptions) != 2 || page.NextCursor == "" || !reflect.DeepEqual(page.Subscriptions[1], eu) {
		t.Errorf("a page of 2 subscriptions is %+v", page)
	}
	expectNames(t, c.Subscriptions(ctx, "orders", adminclient.SubscriptionQuery{Limit: 2}), func(sub *adminclient.Subscription) string { return sub.Name }, "billing", "eu", "search")

	_, unknown := c.GetSubscription(ctx, "orders", "audit")
	_, ofNone := c.ListSubscriptions(ctx, "returns", adminclient.SubscriptionQuery{})
	_, wrong := c.PutSubscription(ctx, "orders", "audit", adminclient.SubscriptionSpec{TopicPolicy: adminclient.TopicPolicy{PriorityTiers: []int{0}, MaxAttempts: 1, AbsoluteExpiry: true}})
	for what, tc := range map[string]struct{ got, want error }{
		"a subscription that is not there": {unknown, domain.ErrNotFound},
		"the list of no topic":             {ofNone, domain.ErrNotFound},
		"a policy that no one can have":    {wrong, domain.ErrValidationFailed},
		"a topic with subscriptions":       {c.DeleteTopic(ctx, "orders"), domain.ErrTopicInUse},
	} {
		if !errors.Is(tc.got, tc.want) {
			t.Errorf("%s: %v, want %v", what, tc.got, tc.want)
		}
	}

	// A subscription whose tasks nobody has claimed goes only together with them.
	if status := s.Call(http.MethodPost, "/topics/orders/publish", `{"payload":{"total":12}}`, nil); status != http.StatusAccepted {
		t.Fatalf("publish: %d", status)
	}
	if err := c.DeleteSubscription(ctx, "orders", "billing"); !errors.Is(err, domain.ErrSubscriptionInUse) {
		t.Errorf("a subscription with a task: %v", err)
	}
	for range 2 { // the second time there is nothing left to do
		if err := errors.Join(c.PurgeSubscription(ctx, "orders", "billing"), c.DeleteSubscription(ctx, "orders", "eu")); err != nil {
			t.Error(err)
		}
	}
	expectNames(t, c.Subscriptions(ctx, "orders", adminclient.SubscriptionQuery{}), func(sub *adminclient.Subscription) string { return sub.Name }, "search")
	if queue := must(c.QueueStats(ctx, "orders:search"))(t); queue.Ready != 1 {
		t.Errorf("the queue of another subscription is %+v", queue)
	}
}

func TestSchedules(t *testing.T) {
	s, c := startServer(t)
	ctx := t.Context()
	spec := adminclient.ScheduleSpec{
		Cron: "0 3 * * *", Timezone: "America/Sao_Paulo", Command: "SYNC", Payload: json.RawMessage(`{"n":9007199254740993,"t":"é"}`), Priority: 2, MaxAttempts: 3,
		Webhook: "https://example.com/hook", JitterSeconds: 30, CatchUp: &adminclient.CatchUp{Policy: "all", Max: 24}, Overlap: "skip",
	}
	stored := must(c.PutSchedule(ctx, "nightly", spec))(t)
	if stored.Name != "nightly" || stored.Version != 1 || !reflect.DeepEqual(stored.Spec, spec) || stored.NextRunAt == nil || stored.LastRunAt != nil {
		t.Errorf("the schedule is %+v", stored)
	}
	for _, name := range []string{"weekly", "daily"} {
		must(c.PutSchedule(ctx, name, adminclient.ScheduleSpec{Cron: "@hourly", Command: "SYNC"}))(t)
	}
	if page := must(c.ListSchedules(ctx, adminclient.ScheduleQuery{Limit: 2}))(t); len(page.Schedules) != 2 || page.NextCursor == "" {
		t.Errorf("a page of 2 schedules is %+v", page)
	}
	for _, q := range []adminclient.ScheduleQuery{{}, {Limit: 2}} {
		expectNames(t, c.Schedules(ctx, q), func(schedule *adminclient.Schedule) string { return schedule.Name }, "daily", "nightly", "weekly")
	}

	task := must(c.RunSchedule(ctx, "nightly"))(t)
	if stored := s.Task(task.ID); stored.Command != "SYNC" || stored.Priority != 2 || stored.MaxAttempts != 3 || stored.Payload != string(spec.Payload) {
		t.Errorf("the task is %+v", stored)
	}
	runs := must(c.GetSchedule(ctx, "nightly"))(t).RecentRuns
	if len(runs) != 1 || runs[0].Outcome != "manual" || runs[0].TaskID != task.ID || runs[0].Slot != nil || runs[0].FiredAt == nil {
		t.Errorf("the runs are %+v", runs)
	}

	if err := c.DeleteSchedule(ctx, "nightly"); err != nil {
		t.Error(err)
	}
	if _, err := c.RunSchedule(ctx, "nightly"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("a run of a schedule that was deleted: %v", err)
	}
}

func TestQueues(t *testing.T) {
	s, c := startServer(t)
	ctx := t.Context()
	for i := range 5 {
		s.Create(fmt.Sprintf("t-%d", i), fmt.Sprintf(`,"metadata":{"owner":"o%d","of":"five"}`, i%2))
	}
	s.Create("later", `,"delaySeconds":3600`)
	if stats := must(c.QueueStats(ctx, command))(t); stats.Ready != 5 || stats.Delayed != 1 || stats.Paused {
		t.Errorf("the queue is %+v", stats)
	}

	for _, reason := range []string{"no paper", "another reason"} {
		if pause := must(c.PauseQueue(ctx, command, reason))(t); !pause.Paused || pause.PausedBy != "producer-dev" || pause.PauseReason != "no paper" || pause.PausedAt == nil {
			t.Errorf("the pause is %+v", pause)
		}
	}
	if stats := must(c.QueueStats(ctx, command))(t); !stats.Paused || stats.PauseReason != "no paper" {
		t.Errorf("the queue is %+v", stats)
	}
	if pause := must(c.ResumeQueue(ctx, command, ""))(t); pause.Paused || pause.PausedAt != nil {
		t.Errorf("the pause is %+v", pause)
	}

	ids := func(q adminclient.TaskQuery) (found []string) {
		for _, task := range all(t, c.Tasks(ctx, command, q)) {
			found = append(found, task.ID)
		}
		return found
	}
	if got, want := ids(adminclient.TaskQuery{State: domain.QueueStateReady, Limit: 2}), []string{"t-0", "t-1", "t-2", "t-3", "t-4"}; !slices.Equal(got, want) {
		t.Errorf("ready: %q, want %q", got, want)
	}
	if got, want := ids(adminclient.TaskQuery{State: domain.QueueStateReady, Metadata: map[string]string{"owner": "o1", "of": "five"}, Limit: 1}), []string{"t-1", "t-3"}; !slices.Equal(got, want) {
		t.Errorf("ready, with metadata: %q, want %q", got, want)
	}
	if got, want := ids(adminclient.TaskQuery{State: domain.QueueStateDelayed}), []string{"later"}; !slices.Equal(got, want) {
		t.Errorf("delayed: %q, want %q", got, want)
	}
	if _, err := c.ListTasks(ctx, command, adminclient.TaskQuery{Metadata: map[string]string{"of": "five"}}); !errors.Is(err, domain.ErrInvalidRequest) {
		t.Errorf("a list without a state: %v", err)
	}

	for _, want := range []domain.QueuePurge{{Purged: 3, Remaining: true}, {Purged: 2}, {}} {
		if got := must(c.PurgeQueue(ctx, command, domain.QueueStateReady, 3))(t); *got != want {
			t.Errorf("a purge of 3 tasks did %+v, want %+v", *got, want)
		}
	}
	if _, err := c.PurgeQueue(ctx, command, domain.QueueStateInProgress, 0); !errors.Is(err, domain.ErrInvalidRequest) {
		t.Errorf("a purge of the tasks in progress: %v", err)
	}
}

func TestAllQueues(t *testing.T) {
	s, c := startServer(t)
	s.Allow("format") // only a server of v0.8.0 needs it
	ctx := t.Context()
	s.Create("a", "")
	must(c.PauseQueue(ctx, "MAIL", "no paper"))(t)
	must(c.PauseQueue(ctx, "PRINT", ""))(t)
	page := must(c.ListQueues(ctx, adminclient.QueueQuery{Limit: 2}))(t)
	if len(page.Queues) != 2 || page.NextCursor == "" {
		t.Fatalf("a page of 2 queues is %+v", page)
	}
	if queue := page.Queues[0]; queue.Ready != 1 || queue.Paused || queue.TenantID != "" {
		t.Errorf("the queue with the task is %+v", queue)
	}
	if queue := page.Queues[1]; queue.Ready != 0 || !queue.Paused || queue.PauseReason != "no paper" {
		t.Errorf("the paused queue is %+v", queue)
	}
	expectNames(t, c.Queues(ctx, adminclient.QueueQuery{Limit: 2}), func(queue *domain.QueueStats) string { return string(queue.Command) }, "generate_master", "mail", "print")
	if _, err := c.ListQueues(ctx, adminclient.QueueQuery{AllTenants: true}); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("the queues of every tenant without the scope: %v", err)
	}
}

func TestTasks(t *testing.T) {
	s, c := startServer(t)
	ctx := t.Context()
	for _, id := range []string{"a", "b", "c"} {
		s.Create(id, "")
		fail(t, s, id)
	}
	if task := must(c.GetTask(ctx, "a"))(t); task.ID != "a" || task.Status != domain.StatusFailed || task.Error != "no paper" {
		t.Errorf("the task is %+v", task)
	}
	if _, err := c.GetTask(ctx, "none"); !errors.Is(err, domain.ErrTaskNotFound) {
		t.Errorf("a task that is not there: %v", err)
	}

	if task := must(c.RequeueTask(ctx, "a"))(t); task.Status != domain.StatusPending || task.Attempts != 0 || task.Error != "" {
		t.Errorf("the task is %+v", task)
	}
	if _, err := c.RequeueTask(ctx, "a"); !errors.Is(err, domain.ErrTaskNotInDLQ) {
		t.Errorf("a task that is ready: %v", err)
	}
	for _, want := range []domain.DLQRequeue{{Requeued: 1, Remaining: true}, {Requeued: 1}, {}} {
		if got := must(c.RequeueDeadLetters(ctx, command, 1))(t); *got != want {
			t.Errorf("a requeue of one task did %+v, want %+v", *got, want)
		}
	}

	for range 2 { // the second one changes nothing
		if task := must(c.CancelTask(ctx, "b", "nobody wants it"))(t); task.Status != domain.StatusCancelled || task.Error != "nobody wants it" {
			t.Errorf("the task is %+v", task)
		}
	}
	if err := c.DeleteTask(ctx, "b"); err != nil {
		t.Error(err)
	}
	if err := c.DeleteTask(ctx, "b"); !errors.Is(err, domain.ErrTaskNotFound) {
		t.Errorf("a task that was deleted: %v", err)
	}
	if err := c.DeleteTask(ctx, "not/a/name"); !errors.Is(err, domain.ErrInvalidRequest) {
		t.Errorf("a name that is none: %v", err)
	}
}

func TestCleanup(t *testing.T) {
	s, c := startServer(t)
	ctx := t.Context()
	must(c.PutTopic(ctx, "short", adminclient.TopicPolicy{PriorityTiers: []int{0}, MaxAttempts: 1, RetentionSeconds: 1}))(t)
	if status := s.Call(http.MethodPost, "/tasks", `{"command":"short","taskId":"s","payload":{}}`, nil); status != http.StatusAccepted {
		t.Fatalf("create: %d", status)
	}
	must(c.CancelTask(ctx, "s", ""))(t)
	if deleted, err := c.CleanupTasks(ctx, time.Now().Add(-time.Hour), 0); err != nil || deleted != 0 {
		t.Errorf("tasks that were due an hour ago: %d, %v", deleted, err)
	}
	if _, err := c.CleanupTasks(ctx, time.Now().Add(time.Hour), 0); !errors.Is(err, domain.ErrInvalidRequest) {
		t.Errorf("tasks that are due in an hour: %v", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		deleted := must(c.CleanupTasks(ctx, time.Time{}, 10))(t)
		if _, err := c.GetTask(ctx, "s"); errors.Is(err, domain.ErrTaskNotFound) {
			break // the server can have been faster
		} else if deleted > 0 {
			t.Fatalf("%d tasks were deleted, and the only one is there: %v", deleted, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestCallbacks(t *testing.T) {
	var up atomic.Bool
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !up.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(receiver.Close)
	s, c := startServer(t, func(cfg *config.Config) {
		cfg.ResultWebhookMaxAttempts = 1
		cfg.Webhooks.AllowedHosts = []string{"127.0.0.1"}
	})
	ctx := t.Context()
	for _, id := range []string{"a", "b", "c"} {
		s.Create(id, fmt.Sprintf(`,"webhook":%q`, receiver.URL))
		must(c.CancelTask(ctx, id, ""))(t)
	}
	var failed []*adminclient.Callback
	wait.Until(t, wait.DefaultTimeout, "the server to give the callbacks up", func() bool {
		failed = all(t, c.Callbacks(ctx, adminclient.CallbackQuery{State: "failed", Limit: 2}))
		return len(failed) == 3
	})
	for _, callback := range failed {
		if callback.Type != "task.cancelled" || callback.State != "failed" || callback.Command != command || callback.Webhook != receiver.URL ||
			callback.Attempts != 1 || callback.LastError == "" || callback.LastAttemptAt == nil || callback.NextAttemptAt != nil || time.Since(callback.OccurredAt) > time.Minute {
			t.Errorf("the callback is %+v", callback)
		}
	}
	if page := must(c.ListCallbacks(ctx, adminclient.CallbackQuery{State: "failed", Limit: 2}))(t); len(page.Callbacks) != 2 || page.NextCursor == "" {
		t.Errorf("a page of 2 callbacks is %+v", page)
	}

	up.Store(true)
	if err := c.RedeliverCallback(ctx, failed[0].ID); err != nil {
		t.Fatal(err)
	}
	wait.Until(t, wait.DefaultTimeout, "the callback to arrive", func() bool {
		return errors.Is(c.RedeliverCallback(ctx, failed[0].ID), domain.ErrNotFound)
	})
	expectNames(t, c.Callbacks(ctx, adminclient.CallbackQuery{State: "failed"}), func(callback *adminclient.Callback) string { return callback.TaskID }, failed[1].TaskID, failed[2].TaskID)
	expectNames(t, c.Callbacks(ctx, adminclient.CallbackQuery{State: "pending"}), func(callback *adminclient.Callback) string { return callback.TaskID })
	if _, err := c.ListCallbacks(ctx, adminclient.CallbackQuery{}); !errors.Is(err, domain.ErrInvalidRequest) {
		t.Errorf("a list without a state: %v", err)
	}
}

func TestAudit(t *testing.T) {
	_, c := startServer(t)
	ctx := t.Context()
	began := time.Now().Add(-time.Second)
	policy := adminclient.TopicPolicy{PriorityTiers: []int{0}, MaxAttempts: 1}
	must(c.PutTopic(ctx, "orders", policy))(t)
	must(c.PauseQueue(ctx, "MAIL", "no paper"))(t)
	must(c.PurgeQueue(ctx, "MAIL", domain.QueueStateReady, 7))(t)
	must(c.ResumeQueue(ctx, "MAIL", "the paper is here"))(t)
	var refused *domain.Error
	if _, err := c.PutTopic(ctx, "orders", adminclient.TopicPolicy{}); !errors.As(err, &refused) {
		t.Fatalf("a topic without a policy: %v", err)
	}

	actions := func(q adminclient.AuditQuery) (found []string) {
		for _, record := range all(t, c.Audit(ctx, q)) {
			if record.Actor != "producer-dev" || record.TenantID != "dev-tenant" || record.RequestID == "" || record.At.Before(began) {
				t.Errorf("the record is %+v", record)
			}
			found = append(found, record.Action+" "+record.Target+" "+record.Outcome+record.Code)
		}
		return found
	}
	want := []string{
		"topic.upsert orders refusedvalidation_failed", "queue.resume MAIL succeeded", "queue.pause MAIL succeeded", "topic.upsert orders succeeded",
	}
	if got := actions(adminclient.AuditQuery{Limit: 1}); !slices.Equal(got, want) {
		t.Errorf("the records are\n%q, want\n%q", got, want)
	}
	if got := actions(adminclient.AuditQuery{Since: began, Until: time.Now().Add(time.Hour), Action: "queue.pause", Actor: "producer-dev", Target: "mail"}); !slices.Equal(got, want[2:3]) {
		t.Errorf("the pauses are %q, want %q", got, want[2:3])
	}
	for action, reason := range map[string]string{"queue.pause": "no paper", "queue.resume": "the paper is here"} {
		if records := must(c.ListAudit(ctx, adminclient.AuditQuery{Action: action}))(t).Records; len(records) != 1 || records[0].Detail["reason"] != reason {
			t.Errorf("the records of %s are %+v, want the reason %q", action, records, reason)
		}
	}
	if got := actions(adminclient.AuditQuery{Until: began}); len(got) != 0 {
		t.Errorf("before the first one: %q", got)
	}
	if _, err := c.ListAudit(ctx, adminclient.AuditQuery{AllTenants: true}); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("the records of every tenant without the scope: %v", err)
	}
	// Numbers in the detail stay as they are.
	records := must(c.ListAudit(ctx, adminclient.AuditQuery{Action: "topic.upsert"}))(t).Records
	if len(records) != 2 || records[1].VersionBefore != 0 || records[1].VersionAfter != 1 {
		t.Fatalf("the records are %+v", records)
	}
	if records[0].RequestID != refused.RequestID || records[0].Code != refused.Code {
		t.Errorf("the refusal %+v is on record as %+v", refused, records[0])
	}
}

func TestTheServerItself(t *testing.T) {
	_, c := startServer(t)
	ctx := t.Context()
	version := must(c.Version(ctx))(t)
	if version.Version == "" || version.GoVersion == "" || version.ClusterVersion < version.MinClusterVersion || version.ClusterVersion > version.MaxClusterVersion || version.WorkerStreamAddr == "" {
		t.Errorf("the version is %+v", version)
	}
	if status := must(c.RaftStatus(ctx))(t); status.Enabled || len(status.Shards) != 0 {
		t.Errorf("a server without Raft says %+v", status)
	}
}
