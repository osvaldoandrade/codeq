package topics

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

const (
	keySubscription = "subscription"
	fanSearch       = "search"
	fanSearchQueue  = "orders:" + fanSearch
)

// message is the body of a publish. A float64 would change its numbers.
func message(fields map[string]any) map[string]any {
	body := map[string]any{"payload": json.RawMessage("{\"id\":9007199254740993,\"order\":1234567890123456789,\"price\":1.10,\"ratio\":0.1234567890123456789}")}
	maps.Copy(body, fields)
	return body
}

// published is the answer to a publish of the message id to these subscriptions.
func published(id string, names ...string) string {
	tasks := make([]string, len(names))
	for i, name := range slices.Sorted(slices.Values(names)) {
		tasks[i] = fmt.Sprintf(`{"subscription":%q,"id":%q}`, name, id+":"+name)
	}
	return fmt.Sprintf(`{"messageId":%q,"tasks":[%s]}`, id, strings.Join(tasks, ","))
}

// publish gives a message to fanTopic, which has to reach these subscriptions and
// no other, and returns its ID.
func publish(s *suite.Server, t *testing.T, fields map[string]any, names ...string) string {
	t.Helper()
	r := want(s, t, http.StatusAccepted, "", http.MethodPost, suite.PublishPath("orders"), message(fields))
	id, _ := r.Body["messageId"].(string)
	if named := fields["messageId"]; id == "" || named != nil && named != id || r.Raw != published(id, names...) {
		t.Fatalf("publish of %v: %s, want %s", fields, r.Raw, published(id, names...))
	}
	return id
}

// addSubscription stores one more subscription of fanTopic, or another version of
// one.
func addSubscription(s *suite.Server, t *testing.T, status int, name string, policy map[string]any) {
	t.Helper()
	want(s, t, status, "", http.MethodPut, suite.SubscriptionPath("orders", name), suite.LimitedPolicy(policy))
}

// Every subscription gets a task of its own, and what happens to one of them
// changes nothing for the others. This is the acceptance criterion of issue #791.
func TestSubscriptionsWorkIndependently(t *testing.T) {
	t.Parallel()
	for name, shards := range suite.StoreSizes {
		t.Run(name, func(t *testing.T) {
			const unpaid = "unpaid"
			s := suite.Start(t, shards)
			counters := func() [2]float64 {
				return [2]float64{s.Metric(t, `codeq_topic_published_total{topic="orders"}`), s.Metric(t, `codeq_topic_fanout_tasks_total{topic="orders"}`)}
			}
			before := counters()
			subscribe(s, t, nil)
			s.LimitQueue(t, unpaid, map[string]any{"maxAttempts": 3})
			addSubscription(s, t, http.StatusCreated, "billing", map[string]any{"maxAttempts": 1, "deadLetterTopicRef": unpaid})
			addSubscription(s, t, http.StatusCreated, "audit", map[string]any{"maxAttempts": 2})
			addSubscription(s, t, http.StatusCreated, fanSearch, nil)

			waiting := s.LongPoll(t, 20, fanSearchQueue)
			publish(s, t, map[string]any{"messageId": "order-1", "metadata": map[string]string{"region": "eu"}}, "billing", "audit", fanSearch)
			if after := counters(); after != [2]float64{before[0] + 1, before[1] + 3} {
				t.Fatalf("the counters went from %v to %v", before, after)
			}
			suite.RequireDelivered(t, waiting, "order-1:search")

			claimed := want(s, t, http.StatusOK, "", http.MethodPost, "/v1/codeq/tasks/claim", map[string]any{"commands": []string{"orders:billing"}, "leaseSeconds": 60})
			for field, value := range map[string]any{
				"id": "order-1:billing", "command": "orders:billing", "payload": "{\"id\":9007199254740993,\"order\":1234567890123456789,\"price\":1.10,\"ratio\":0.1234567890123456789}", "metadata": map[string]any{"region": "eu"},
				"maxAttempts": 1.0, "messageId": "order-1", keySubscription: "billing",
			} {
				if !reflect.DeepEqual(claimed.Body[field], value) {
					t.Errorf("%s of the claimed copy is %v, want %v", field, claimed.Body[field], value)
				}
			}

			// Billing fails for good, audit fails and is tried again, search works.
			s.Settle(t, "order-1:billing", "nack", map[string]any{"delaySeconds": 0})
			if id := s.Take(t, "orders:audit"); id != "order-1:audit" {
				t.Fatalf("claimed %q for audit", id)
			}
			s.Settle(t, "order-1:audit", "nack", map[string]any{"delaySeconds": 0})
			expectTasks(s, t, "orders:billing", map[string]int{keyDLQ: 1}, "billing had one attempt")
			expectTasks(s, t, "orders:audit", map[string]int{"ready": 1}, "audit has another attempt")
			expectTasks(s, t, fanSearchQueue, map[string]int{"inProgress": 1}, "search still works")
			s.Complete(t, "order-1:search")
			if id := s.Take(t, "orders:audit"); id != "order-1:audit" {
				t.Fatalf("claimed %q for audit, want its copy again", id)
			}
			s.Settle(t, "order-1:audit", "nack", map[string]any{"delaySeconds": 0})
			expectTasks(s, t, "orders:audit", map[string]int{keyDLQ: 1}, "audit had two attempts")
			expectTasks(s, t, fanSearchQueue, map[string]int{}, "search is done")

			// The dead letter of billing is copied to the topic that its subscription
			// names. The one that audit names does not exist.
			expectTasks(s, t, unpaid, map[string]int{"ready": 1}, "after the dead letter of billing")
			routed := want(s, t, http.StatusOK, "", http.MethodPost, "/v1/codeq/tasks/claim", map[string]any{"commands": []string{unpaid}})
			origin, _ := routed.Body["deadLetter"].(map[string]any)
			if routed.Body["payload"] != "{\"id\":9007199254740993,\"order\":1234567890123456789,\"price\":1.10,\"ratio\":0.1234567890123456789}" || origin["sourceCommand"] != "orders:billing" || origin["taskId"] != "order-1:billing" {
				t.Fatalf("the routed dead letter: %s", routed.Raw)
			}

			requeued := want(s, t, http.StatusOK, "", http.MethodPost, suite.QueuePath("orders:audit")+"/dlq/requeue", nil)
			if requeued.Body["requeued"] != 1.0 {
				t.Fatalf("requeue: %s", requeued.Raw)
			}
			expectTasks(s, t, "orders:audit", map[string]int{"ready": 1}, "audit once more")
			expectTasks(s, t, "orders:billing", map[string]int{keyDLQ: 1}, "billing was not requeued")
		})
	}
}

// The webhook of a message hears of each of its tasks, and which subscription the task
// was for.
func TestTheWebhookOfAMessage(t *testing.T) {
	t.Parallel()
	s := suite.StartAt(t, t.TempDir(), 2, suite.TellsReceivers(suite.NoLimit))
	hook := suite.NewEventReceiver(t, http.StatusNoContent)
	subscribe(s, t, nil, "billing", "audit")
	id := publish(s, t, map[string]any{"webhook": hook.Url}, "billing", "audit")
	s.Complete(t, s.Take(t, "orders:billing"))
	s.Settle(t, s.Take(t, "orders:audit"), "nack", map[string]any{"reason": "no such order", "retryable": false})
	for name, ended := range map[string]string{"billing": "task.completed", "audit": "task.failed"} {
		event := hook.Wait(t, id+":"+name, 1)[0].Body
		suite.ExpectFields(t, "the event for "+name, event, map[string]any{"type": string(ended)})
		task, _ := event["task"].(map[string]any)
		suite.ExpectFields(t, "the task for "+name, task, map[string]any{"id": id + ":" + name, "command": "orders:" + name})
	}
}

// A repeat under the ID of a message changes nothing and gets the first answer,
// whatever became of the copies and of the subscriptions in between.
func TestRepeatedPublish(t *testing.T) {
	t.Parallel()
	s := suite.Start(t, 1)
	subscribe(s, t, nil, "billing", "audit")
	order := map[string]any{"messageId": "order-1", "metadata": map[string]string{"region": "eu"}}
	for range 2 {
		publish(s, t, order, "billing", "audit")
	}
	expectTasks(s, t, "orders:billing", map[string]int{"ready": 1}, "after two publishes")

	s.Complete(t, s.Take(t, "orders:billing"))
	publish(s, t, order, "billing", "audit")
	want(s, t, http.StatusNoContent, "", http.MethodDelete, suite.PathAdminTask("order-1:billing"), nil) // as its retention does
	addSubscription(s, t, http.StatusCreated, fanSearch, nil)
	addSubscription(s, t, http.StatusOK, "audit", map[string]any{keyFilter: map[string]any{"metadata": map[string]string{"region": "us"}}})
	publish(s, t, order, "billing", "audit")
	expectTasks(s, t, "orders:billing", map[string]int{}, "billing is done with the message")
	expectTasks(s, t, fanSearchQueue, map[string]int{}, "search came after the message")
	expectTasks(s, t, "orders:audit", map[string]int{"ready": 1}, "audit has the message already")

	// Another message, although a float64 would take the two for one.
	next := map[string]any{"payload": json.RawMessage(strings.Replace("{\"id\":9007199254740993,\"order\":1234567890123456789,\"price\":1.10,\"ratio\":0.1234567890123456789}", "740993", "740992", 1)), "metadata": order["metadata"], "messageId": "order-1"}
	if other := want(s, t, http.StatusConflict, "task_id_conflict", http.MethodPost, suite.PublishPath("orders"), next); other.Body["messageId"] != "order-1" {
		t.Fatalf("another message with the ID: %s", other.Raw)
	}

	first, second := publish(s, t, nil, "billing", fanSearch), publish(s, t, nil, "billing", fanSearch)
	if _, err := uuid.Parse(first); err != nil || first == second {
		t.Fatalf("messages without an ID got %q and %q", first, second)
	}
	expectTasks(s, t, "orders:billing", map[string]int{"ready": 2}, "two messages without an ID")
}

// A subscription gets what is published while it exists, and of that what its
// filter accepts.
func TestWhoGetsAMessage(t *testing.T) {
	t.Parallel()
	for name, shards := range suite.StoreSizes {
		t.Run(name, func(t *testing.T) {
			s := suite.Start(t, shards)
			subscribe(s, t, nil)
			publish(s, t, map[string]any{"messageId": "too-early"})
			addSubscription(s, t, http.StatusCreated, "billing", nil)
			expectTasks(s, t, "orders:billing", map[string]int{}, "a new subscription")
			addSubscription(s, t, http.StatusCreated, "audit", map[string]any{keyFilter: map[string]any{"metadata": map[string]string{"region": "eu", "kind": "paid"}}})
			for _, tc := range []struct {
				metadata map[string]string
				names    []string
			}{
				{nil, []string{"billing"}},
				{map[string]string{"region": "eu"}, []string{"billing"}},
				{map[string]string{"region": "eu", "kind": "open"}, []string{"billing"}},
				{map[string]string{"region": "eu", "kind": "paid", "by": "ada"}, []string{"billing", "audit"}},
			} {
				publish(s, t, map[string]any{"metadata": tc.metadata}, tc.names...)
			}
			publish(s, t, map[string]any{"delaySeconds": 3600}, "billing")
			expectTasks(s, t, "orders:billing", map[string]int{"ready": 4, "delayed": 1}, "every message goes to billing")
			expectTasks(s, t, "orders:audit", map[string]int{"ready": 1}, "one message has what audit asks for")

			want(s, t, http.StatusNoContent, "", http.MethodDelete, suite.SubscriptionPath("orders", "billing")+confirmDelete+"&purge=true", nil)
			publish(s, t, nil)
			expectTasks(s, t, "orders:billing", map[string]int{}, "nothing for a subscription that is gone")
		})
	}
}

// A message goes to all of its subscriptions or to none of them, and the publisher
// is told the ID to repeat it under.
func TestRefusedPublishReachesNobody(t *testing.T) {
	t.Parallel()
	for name, shards := range suite.StoreSizes {
		t.Run(name, func(t *testing.T) {
			s := suite.StartAt(t, t.TempDir(), shards, func(cfg *node.Settings) { cfg.Limits.MaxQueuedPerQueue = 2 })
			subscribe(s, t, nil, "billing", "audit")
			for name, tc := range map[string]struct {
				topic  string
				fields map[string]any
				status int
				code   string
			}{
				"an unknown topic":              {topic: "invoices", status: http.StatusNotFound, code: "not_found"},
				"the queue of a subscription":   {topic: "orders:billing", status: http.StatusNotFound, code: "not_found"},
				"an ID with a space":            {fields: map[string]any{"messageId": "order 1"}, status: http.StatusBadRequest, code: "invalid_request"},
				"a priority that is no tier":    {fields: map[string]any{"priority": 3}, status: http.StatusBadRequest, code: "invalid_request"},
				"a webhook that is no web page": {fields: map[string]any{"webhook": "ftp://example.com"}, status: http.StatusBadRequest, code: "invalid_request"},
				"a delay over the limit":        {fields: map[string]any{"delaySeconds": suite.OverflowSeconds}, status: http.StatusBadRequest, code: "invalid_request"},
			} {
				topic := tc.topic
				if topic == "" {
					topic = "orders"
				}
				r := want(s, t, tc.status, tc.code, http.MethodPost, suite.PublishPath(topic), message(tc.fields))
				if text, _ := r.Body["message"].(string); text == "" {
					t.Errorf("%s: %s", name, r.Raw)
				}
			}
			for _, queue := range []string{"orders:billing", "orders:audit"} {
				expectTasks(s, t, queue, map[string]int{}, "after refused messages")
			}

			first := map[string]any{"messageId": "order-1"}
			publish(s, t, first, "billing", "audit")
			s.Fill(t, "orders:billing", 1)
			second := map[string]any{"messageId": "order-2"}
			for range 2 {
				refused := want(s, t, http.StatusTooManyRequests, "queue_full", http.MethodPost, suite.PublishPath("orders"), message(second))
				if text, _ := refused.Body["message"].(string); refused.Body["messageId"] != "order-2" || !strings.Contains(text, "orders:billing") {
					t.Fatalf("a full queue: %s", refused.Raw)
				}
			}
			expectTasks(s, t, "orders:audit", map[string]int{"ready": 1}, "billing was full")
			publish(s, t, first, "billing", "audit") // needs no room
			s.Take(t, "orders:billing")
			publish(s, t, second, "billing", "audit")
			expectTasks(s, t, "orders:billing", map[string]int{"ready": 2, "inProgress": 1}, "a place was free")
		})
	}
}

// A message can come over the producer stream as well. It knows the same messages as
// HTTP, so a repeat can take the other way, and a worker stream says which message a
// task belongs to.
func TestPublishOnTheStream(t *testing.T) {
	t.Parallel()
	addr, stream := suite.WithProducerStream(t)
	s := suite.StartAt(t, t.TempDir(), 1, stream)
	subscribe(s, t, nil, "billing", "audit")
	wait.Listening(t, addr)
	send, err := publisherAt(t.Context(), t, addr, "dev-token")
	if err != nil {
		t.Fatal(err)
	}

	// The stream stores a payload as it comes, and HTTP without the spaces.
	spaced := []byte(strings.ReplaceAll("{\"id\":9007199254740993,\"order\":1234567890123456789,\"price\":1.10,\"ratio\":0.1234567890123456789}", ",", ", "))
	publishStreamed := func(id string) {
		t.Helper()
		ack, err := send(&producerv1.Publish{Seq: 7, Topic: "orders", MessageId: id, Payload: spaced})
		if err != nil || !ack.GetOk() || ack.GetSeq() != 7 || ack.GetMessageId() != id || ack.GetTaskCount() != 2 {
			t.Fatalf("publish of %s on the stream: %v, %v", id, ack, err)
		}
	}
	publishStreamed("streamed")
	publish(s, t, map[string]any{"messageId": "streamed"}, "billing", "audit")
	publish(s, t, map[string]any{"messageId": "posted"}, "billing", "audit")
	publishStreamed("posted")
	for _, queue := range []string{"orders:billing", "orders:audit"} {
		expectTasks(s, t, queue, map[string]int{"ready": 2}, "two messages, each published twice")
	}
	for topic, code := range map[string]string{"orders": "task_id_conflict", "a-topic-that-is-not-there": domain.ErrNotFound.Code} {
		other, err := send(&producerv1.Publish{Topic: topic, MessageId: "posted", Payload: []byte(`{}`)})
		if err != nil || other.GetOk() || other.GetRefusal().GetCode() != code || other.GetMessageId() != "posted" {
			t.Fatalf("another message with the ID, to %s: %v, %v; want %s", topic, other, err, code)
		}
	}

	conn, err := grpc.NewClient(s.StreamAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	worker, err := workerv1.NewWorkerStreamClient(conn).Stream(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	suite.AnswerTo(t, worker, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: "dev-token"}}})
	task := suite.AnswerTo(t, worker, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{
		Ready: &workerv1.Ready{Commands: []string{"orders:audit"}, LeaseSeconds: 60},
	}}).GetTask().GetTask()
	if task.GetId() != "streamed:audit" || task.GetMessageId() != "streamed" || task.GetSubscription() != "audit" || string(task.GetPayload()) != string(spaced) {
		t.Fatalf("a worker of audit gets %v", task)
	}
}

// publisherAt opens a producer stream at addr. The function it returns sends one
// publish and gives back its ack, or the error that ended the stream.
func publisherAt(ctx context.Context, t *testing.T, addr, token string) (func(*producerv1.Publish) (*producerv1.PublishAck, error), error) {
	t.Helper()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { _ = conn.Close() })
	stream, err := producerv1.NewProducerStreamClient(conn).Stream(ctx)
	if err != nil {
		return nil, err
	}
	exchange := func(ev *producerv1.ProducerEvent) (*producerv1.ServerEvent, error) {
		if err := stream.Send(ev); err != nil {
			return nil, err
		}
		return stream.Recv()
	}
	if _, err := exchange(&producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Hello{Hello: &producerv1.Hello{Token: token}}}); err != nil {
		return nil, err
	}
	return func(req *producerv1.Publish) (*producerv1.PublishAck, error) {
		ev, err := exchange(&producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Publish{Publish: req}})
		return ev.GetPublishAck(), err
	}, nil
}

// A create goes to the queue it names. Subscriptions of the topic with that name
// change neither its answer nor what is stored.
func TestCreateIgnoresSubscriptions(t *testing.T) {
	t.Parallel()
	s := suite.Start(t, 1)
	subscribe(s, t, nil)
	round := func(n int) (answers []map[string]any) {
		t.Helper()
		for _, fields := range []map[string]any{
			{},
			{"taskId": fmt.Sprintf("named-%d", n)},
			{"idempotencyKey": fmt.Sprintf("key-%d", n)},
			{"deduplicationKey": fmt.Sprintf("dedupe-%d", n), "delaySeconds": 3600},
			{"metadata": map[string]string{"region": "eu"}, "priority": 0, "maxAttempts": 2},
		} {
			body := message(fields)
			body["command"] = "orders"
			created := want(s, t, http.StatusAccepted, "", http.MethodPost, "/v1/codeq/tasks", body)
			stored := want(s, t, http.StatusOK, "", http.MethodGet, "/v1/codeq/tasks/"+created.Body["id"].(string), nil)
			answers = append(answers, created.Body, stored.Body)
		}
		batch := want(s, t, http.StatusOK, "", http.MethodPost, "/v1/codeq/tasks/batch", map[string]any{"tasks": []any{map[string]any{"command": "orders", "payload": 1}}})
		item, _ := batch.Body["results"].([]any)[0].(map[string]any)
		task, _ := item["task"].(map[string]any)
		answers = append(answers, task)
		for _, answer := range answers {
			for _, field := range []string{"id", "deduplicationKey", "createdAt", "updatedAt"} {
				delete(answer, field)
			}
		}
		return answers
	}
	without := round(1)
	for _, name := range []string{"billing", "audit"} {
		addSubscription(s, t, http.StatusCreated, name, nil)
	}
	with := round(2)
	if !reflect.DeepEqual(with, without) {
		t.Fatalf("creates with subscriptions:\n%v\nwithout:\n%v", with, without)
	}
	plain := map[string]any{
		"command": "orders", "payload": "{\"id\":9007199254740993,\"order\":1234567890123456789,\"price\":1.10,\"ratio\":0.1234567890123456789}", "status": "PENDING", "maxAttempts": 5.0,
		"lastKnownLocation": "PENDING_LIST", "tenantId": "dev-tenant",
	}
	if !reflect.DeepEqual(with[0], plain) {
		raw, _ := json.Marshal(with[0])
		t.Fatalf("a plain create answers %s", raw)
	}
	expectTasks(s, t, "orders", map[string]int{"ready": 10, "delayed": 2}, "twice six creates")
	for _, queue := range []string{"orders:billing", "orders:audit"} {
		expectTasks(s, t, queue, map[string]int{}, "nothing was published")
	}
}

// A message survives the leader that stored it, and the next one knows it: a
// repeat, through any node, stores nothing twice.
func TestPublishAcrossALeaderChange(t *testing.T) {
	node.Parallel(t)
	c := suite.StartTrio(t, suite.TrioOptions{Shards: 1, HTTPPeers: true, Base: suite.OneToken})
	c.WaitFormed()
	leader := c.WaitLeaderOfAll(suite.WakeupTimeout)
	subscribeOn(c, leader, "billing", "audit")
	order := map[string]any{"messageId": "order-1"}
	for _, node := range []int{c.Others(leader)[0], leader, c.Others(leader)[1]} {
		publishOn(c, node, order, "billing", "audit")
	}
	unnamed := publishOn(c, c.Others(leader)[0], nil, "billing", "audit")
	copied := c.Call(leader, http.MethodGet, "/v1/codeq/tasks/"+unnamed+":audit", "dev-token", nil, nil)
	if copied.Body["payload"] != "{\"id\":9007199254740993,\"order\":1234567890123456789,\"price\":1.10,\"ratio\":0.1234567890123456789}" {
		t.Fatalf("a follower that named the message changed its payload: %s", copied.Raw)
	}

	c.Nodes[leader].Close()
	next := c.WaitLeaderOfAll(suite.WakeupTimeout)
	follower := c.Others(next)[0]
	for _, node := range []int{follower, next} {
		publishOn(c, node, order, "billing", "audit")
		publishOn(c, node, map[string]any{"messageId": unnamed}, "billing", "audit")
	}
	for _, name := range []string{"billing", "audit"} {
		expectCopiesOn(c, follower, name, "order-1", unnamed)
	}
}

// subscribe creates the topic fanTopic with these subscriptions through a node.
func subscribeOn(c *suite.Trio, node int, names ...string) {
	c.T.Helper()
	c.Expect(c.Call(node, http.MethodPut, suite.TopicPath("orders"), "dev-token", suite.LimitedPolicy(nil), nil), http.StatusCreated, "", "topic")
	for _, name := range names {
		c.Expect(c.Call(node, http.MethodPut, suite.SubscriptionPath("orders", name), "dev-token", suite.LimitedPolicy(nil), nil), http.StatusCreated, "", "subscription "+name)
	}
}

// publish gives a message to fanTopic through a node and returns its ID. It has to
// reach these subscriptions and no other.
func publishOn(c *suite.Trio, node int, fields map[string]any, names ...string) string {
	c.T.Helper()
	r := c.Call(node, http.MethodPost, suite.PublishPath("orders"), "dev-token", message(fields), nil)
	c.Expect(r, http.StatusAccepted, "", "publish on "+c.Nodes[node].ID)
	id, _ := r.Body["messageId"].(string)
	if r.Raw != published(id, names...) {
		c.T.Fatalf("publish of %v on %s: %s, want %s", fields, c.Nodes[node].ID, r.Raw, published(id, names...))
	}
	return id
}

// expectCopies claims everything the queue of a subscription has, which must be one
// copy of each of these messages.
func expectCopiesOn(c *suite.Trio, node int, subscription string, messages ...string) {
	c.T.Helper()
	var got, want []string
	for _, id := range messages {
		want = append(want, id+":"+subscription)
	}
	for id := c.Take(node, "orders:"+subscription); id != ""; id = c.Take(node, "orders:"+subscription) {
		got = append(got, id)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		c.T.Fatalf("the subscription %s has %q, want %q", subscription, got, want)
	}
}
