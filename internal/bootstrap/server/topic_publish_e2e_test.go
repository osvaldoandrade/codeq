package server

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
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/testutil/hold"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Publishing to a topic (ADR 0025) through the whole server.

const (
	keyMessageID    = "messageId"
	keySubscription = "subscription"
	fanSearch       = "search"
	fanAuditQueue   = fanTopic + ":" + fanAudit
	fanSearchQueue  = fanTopic + ":" + fanSearch
)

func publishPath(topic string) string { return "/v1/codeq/topics/" + topic + "/publish" }

// message is the body of a publish. A float64 would change its numbers.
func message(fields map[string]any) map[string]any {
	body := map[string]any{keyPayload: json.RawMessage(exactNumbers)}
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
func (s *wakeupServer) publish(t *testing.T, fields map[string]any, names ...string) string {
	t.Helper()
	r := s.want(t, http.StatusAccepted, "", http.MethodPost, publishPath(fanTopic), message(fields))
	id, _ := r.body[keyMessageID].(string)
	if named := fields[keyMessageID]; id == "" || named != nil && named != id || r.raw != published(id, names...) {
		t.Fatalf("publish of %v: %s, want %s", fields, r.raw, published(id, names...))
	}
	return id
}

// addSubscription stores one more subscription of fanTopic, or another version of
// one.
func (s *wakeupServer) addSubscription(t *testing.T, status int, name string, policy map[string]any) {
	t.Helper()
	s.want(t, status, "", http.MethodPut, subscriptionPath(fanTopic, name), limitedPolicy(policy))
}

// Every subscription gets a task of its own, and what happens to one of them
// changes nothing for the others. This is the acceptance criterion of issue #791.
func TestSubscriptionsWorkIndependently(t *testing.T) {
	for name, shards := range storeSizes {
		t.Run(name, func(t *testing.T) {
			const unpaid = "unpaid"
			s := startWakeupServer(t, shards)
			counters := func() [2]float64 {
				return [2]float64{s.metric(t, `codeq_topic_published_total{topic="orders"}`), s.metric(t, `codeq_topic_fanout_tasks_total{topic="orders"}`)}
			}
			before := counters()
			s.subscribe(t, nil)
			s.limitQueue(t, unpaid, map[string]any{keyMaxAttempts: 3})
			s.addSubscription(t, http.StatusCreated, fanBilling, map[string]any{keyMaxAttempts: 1, "deadLetterTopicRef": unpaid})
			s.addSubscription(t, http.StatusCreated, fanAudit, map[string]any{keyMaxAttempts: 2})
			s.addSubscription(t, http.StatusCreated, fanSearch, nil)

			waiting := s.longPoll(t, 20, fanSearchQueue)
			s.publish(t, map[string]any{keyMessageID: "order-1", keyMetadata: map[string]string{"region": "eu"}}, fanBilling, fanAudit, fanSearch)
			if after := counters(); after != [2]float64{before[0] + 1, before[1] + 3} {
				t.Fatalf("the counters went from %v to %v", before, after)
			}
			requireDelivered(t, waiting, "order-1:search")

			claimed := s.want(t, http.StatusOK, "", http.MethodPost, pathClaim, map[string]any{keyCommands: []string{fanQueue}, fwdLease: 60})
			for field, value := range map[string]any{
				keyID: "order-1:billing", keyCommand: fanQueue, keyPayload: exactNumbers, keyMetadata: map[string]any{"region": "eu"},
				keyMaxAttempts: 1.0, keyMessageID: "order-1", keySubscription: fanBilling,
			} {
				if !reflect.DeepEqual(claimed.body[field], value) {
					t.Errorf("%s of the claimed copy is %v, want %v", field, claimed.body[field], value)
				}
			}

			// Billing fails for good, audit fails and is tried again, search works.
			s.settle(t, "order-1:billing", "nack", map[string]any{fwdDelay: 0})
			if id := s.take(t, fanAuditQueue); id != "order-1:audit" {
				t.Fatalf("claimed %q for audit", id)
			}
			s.settle(t, "order-1:audit", "nack", map[string]any{fwdDelay: 0})
			s.expectTasks(t, fanQueue, map[string]int{keyDLQ: 1}, "billing had one attempt")
			s.expectTasks(t, fanAuditQueue, map[string]int{keyReady: 1}, "audit has another attempt")
			s.expectTasks(t, fanSearchQueue, map[string]int{keyInProgress: 1}, "search still works")
			s.complete(t, "order-1:search")
			if id := s.take(t, fanAuditQueue); id != "order-1:audit" {
				t.Fatalf("claimed %q for audit, want its copy again", id)
			}
			s.settle(t, "order-1:audit", "nack", map[string]any{fwdDelay: 0})
			s.expectTasks(t, fanAuditQueue, map[string]int{keyDLQ: 1}, "audit had two attempts")
			s.expectTasks(t, fanSearchQueue, map[string]int{}, "search is done")

			// The dead letter of billing is copied to the topic that its subscription
			// names. The one that audit names does not exist.
			s.expectTasks(t, unpaid, map[string]int{keyReady: 1}, "after the dead letter of billing")
			routed := s.want(t, http.StatusOK, "", http.MethodPost, pathClaim, map[string]any{keyCommands: []string{unpaid}})
			origin, _ := routed.body["deadLetter"].(map[string]any)
			if routed.body[keyPayload] != exactNumbers || origin["sourceCommand"] != fanQueue || origin["taskId"] != "order-1:billing" {
				t.Fatalf("the routed dead letter: %s", routed.raw)
			}

			requeued := s.want(t, http.StatusOK, "", http.MethodPost, queuePath(fanAuditQueue)+"/dlq/requeue", nil)
			if requeued.body["requeued"] != 1.0 {
				t.Fatalf("requeue: %s", requeued.raw)
			}
			s.expectTasks(t, fanAuditQueue, map[string]int{keyReady: 1}, "audit once more")
			s.expectTasks(t, fanQueue, map[string]int{keyDLQ: 1}, "billing was not requeued")
		})
	}
}

// The webhook of a message hears of each of its tasks, and which subscription the task
// was for.
func TestTheWebhookOfAMessage(t *testing.T) {
	s := startWakeupServerAt(t, t.TempDir(), 2, tellsReceivers(noLimit))
	hook := newEventReceiver(t, http.StatusNoContent)
	s.subscribe(t, nil, fanBilling, fanAudit)
	id := s.publish(t, map[string]any{keyWebhook: hook.url}, fanBilling, fanAudit)
	s.complete(t, s.take(t, fanQueue))
	s.settle(t, s.take(t, fanAuditQueue), "nack", map[string]any{keyReason: "no such order", "retryable": false})
	for name, ended := range map[string]callback.Type{fanBilling: callback.TaskCompleted, fanAudit: callback.TaskFailed} {
		event := hook.wait(t, id+":"+name, 1)[0].body
		expectFields(t, "the event for "+name, event, map[string]any{"type": string(ended)})
		task, _ := event["task"].(map[string]any)
		expectFields(t, "the task for "+name, task, map[string]any{keyID: id + ":" + name, keyCommand: fanTopic + ":" + name})
	}
}

// A repeat under the ID of a message changes nothing and gets the first answer,
// whatever became of the copies and of the subscriptions in between.
func TestRepeatedPublish(t *testing.T) {
	s := startWakeupServer(t, 1)
	s.subscribe(t, nil, fanBilling, fanAudit)
	order := map[string]any{keyMessageID: "order-1", keyMetadata: map[string]string{"region": "eu"}}
	for range 2 {
		s.publish(t, order, fanBilling, fanAudit)
	}
	s.expectTasks(t, fanQueue, map[string]int{keyReady: 1}, "after two publishes")

	s.complete(t, s.take(t, fanQueue))
	s.publish(t, order, fanBilling, fanAudit)
	s.want(t, http.StatusNoContent, "", http.MethodDelete, pathAdminTask("order-1:billing"), nil) // as its retention does
	s.addSubscription(t, http.StatusCreated, fanSearch, nil)
	s.addSubscription(t, http.StatusOK, fanAudit, map[string]any{keyFilter: map[string]any{keyMetadata: map[string]string{"region": "us"}}})
	s.publish(t, order, fanBilling, fanAudit)
	s.expectTasks(t, fanQueue, map[string]int{}, "billing is done with the message")
	s.expectTasks(t, fanSearchQueue, map[string]int{}, "search came after the message")
	s.expectTasks(t, fanAuditQueue, map[string]int{keyReady: 1}, "audit has the message already")

	// Another message, although a float64 would take the two for one.
	next := map[string]any{keyPayload: json.RawMessage(strings.Replace(exactNumbers, "740993", "740992", 1)), keyMetadata: order[keyMetadata], keyMessageID: "order-1"}
	if other := s.want(t, http.StatusConflict, codeTaskID, http.MethodPost, publishPath(fanTopic), next); other.body[keyMessageID] != "order-1" {
		t.Fatalf("another message with the ID: %s", other.raw)
	}

	first, second := s.publish(t, nil, fanBilling, fanSearch), s.publish(t, nil, fanBilling, fanSearch)
	if _, err := uuid.Parse(first); err != nil || first == second {
		t.Fatalf("messages without an ID got %q and %q", first, second)
	}
	s.expectTasks(t, fanQueue, map[string]int{keyReady: 2}, "two messages without an ID")
}

// A subscription gets what is published while it exists, and of that what its
// filter accepts.
func TestWhoGetsAMessage(t *testing.T) {
	for name, shards := range storeSizes {
		t.Run(name, func(t *testing.T) {
			s := startWakeupServer(t, shards)
			s.subscribe(t, nil)
			s.publish(t, map[string]any{keyMessageID: "too-early"})
			s.addSubscription(t, http.StatusCreated, fanBilling, nil)
			s.expectTasks(t, fanQueue, map[string]int{}, "a new subscription")
			s.addSubscription(t, http.StatusCreated, fanAudit, map[string]any{keyFilter: map[string]any{keyMetadata: map[string]string{"region": "eu", "kind": "paid"}}})
			for _, tc := range []struct {
				metadata map[string]string
				names    []string
			}{
				{nil, []string{fanBilling}},
				{map[string]string{"region": "eu"}, []string{fanBilling}},
				{map[string]string{"region": "eu", "kind": "open"}, []string{fanBilling}},
				{map[string]string{"region": "eu", "kind": "paid", "by": "ada"}, []string{fanBilling, fanAudit}},
			} {
				s.publish(t, map[string]any{keyMetadata: tc.metadata}, tc.names...)
			}
			s.publish(t, map[string]any{fwdDelay: 3600}, fanBilling)
			s.expectTasks(t, fanQueue, map[string]int{keyReady: 4, keyDelayed: 1}, "every message goes to billing")
			s.expectTasks(t, fanAuditQueue, map[string]int{keyReady: 1}, "one message has what audit asks for")

			s.want(t, http.StatusNoContent, "", http.MethodDelete, subscriptionPath(fanTopic, fanBilling)+confirmDelete+"&purge=true", nil)
			s.publish(t, nil)
			s.expectTasks(t, fanQueue, map[string]int{}, "nothing for a subscription that is gone")
		})
	}
}

// A message goes to all of its subscriptions or to none of them, and the publisher
// is told the ID to repeat it under.
func TestRefusedPublishReachesNobody(t *testing.T) {
	for name, shards := range storeSizes {
		t.Run(name, func(t *testing.T) {
			s := startWakeupServerAt(t, t.TempDir(), shards, func(cfg *config.Config) { cfg.Limits.MaxQueuedPerQueue = 2 })
			s.subscribe(t, nil, fanBilling, fanAudit)
			for name, tc := range map[string]struct {
				topic  string
				fields map[string]any
				status int
				code   string
			}{
				"an unknown topic":              {topic: "invoices", status: http.StatusNotFound, code: "not_found"},
				"the queue of a subscription":   {topic: fanQueue, status: http.StatusNotFound, code: "not_found"},
				"an ID with a space":            {fields: map[string]any{keyMessageID: "order 1"}, status: http.StatusBadRequest, code: "invalid_request"},
				"a priority that is no tier":    {fields: map[string]any{"priority": 3}, status: http.StatusBadRequest, code: "invalid_request"},
				"a webhook that is no web page": {fields: map[string]any{keyWebhook: "ftp://example.com"}, status: http.StatusBadRequest, code: "invalid_request"},
				"a delay over the limit":        {fields: map[string]any{fwdDelay: overflowSeconds}, status: http.StatusBadRequest, code: "invalid_request"},
			} {
				topic := tc.topic
				if topic == "" {
					topic = fanTopic
				}
				r := s.want(t, tc.status, tc.code, http.MethodPost, publishPath(topic), message(tc.fields))
				if text, _ := r.body["message"].(string); text == "" {
					t.Errorf("%s: %s", name, r.raw)
				}
			}
			for _, queue := range []string{fanQueue, fanAuditQueue} {
				s.expectTasks(t, queue, map[string]int{}, "after refused messages")
			}

			first := map[string]any{keyMessageID: "order-1"}
			s.publish(t, first, fanBilling, fanAudit)
			s.fill(t, fanQueue, 1)
			second := map[string]any{keyMessageID: "order-2"}
			for range 2 {
				refused := s.want(t, http.StatusTooManyRequests, "queue_full", http.MethodPost, publishPath(fanTopic), message(second))
				if text, _ := refused.body["message"].(string); refused.body[keyMessageID] != "order-2" || !strings.Contains(text, fanQueue) {
					t.Fatalf("a full queue: %s", refused.raw)
				}
			}
			s.expectTasks(t, fanAuditQueue, map[string]int{keyReady: 1}, "billing was full")
			s.publish(t, first, fanBilling, fanAudit) // needs no room
			s.take(t, fanQueue)
			s.publish(t, second, fanBilling, fanAudit)
			s.expectTasks(t, fanQueue, map[string]int{keyReady: 2, keyInProgress: 1}, "a place was free")
		})
	}
}

// A message can come over the producer stream as well. It knows the same messages as
// HTTP, so a repeat can take the other way, and a worker stream says which message a
// task belongs to.
func TestPublishOnTheStream(t *testing.T) {
	addr, stream := withProducerStream(t)
	s := startWakeupServerAt(t, t.TempDir(), 1, stream)
	s.subscribe(t, nil, fanBilling, fanAudit)
	wait.Listening(t, addr)
	send, err := publisherAt(t.Context(), t, addr, fwdToken)
	if err != nil {
		t.Fatal(err)
	}

	// The stream stores a payload as it comes, and HTTP without the spaces.
	spaced := []byte(strings.ReplaceAll(exactNumbers, ",", ", "))
	publish := func(id string) {
		t.Helper()
		ack, err := send(&producerv1.Publish{Seq: 7, Topic: fanTopic, MessageId: id, Payload: spaced})
		if err != nil || !ack.GetOk() || ack.GetSeq() != 7 || ack.GetMessageId() != id || ack.GetTaskCount() != 2 {
			t.Fatalf("publish of %s on the stream: %v, %v", id, ack, err)
		}
	}
	publish("streamed")
	s.publish(t, map[string]any{keyMessageID: "streamed"}, fanBilling, fanAudit)
	s.publish(t, map[string]any{keyMessageID: "posted"}, fanBilling, fanAudit)
	publish("posted")
	for _, queue := range []string{fanQueue, fanAuditQueue} {
		s.expectTasks(t, queue, map[string]int{keyReady: 2}, "two messages, each published twice")
	}
	for topic, code := range map[string]string{fanTopic: codeTaskID, "a-topic-that-is-not-there": domain.ErrNotFound.Code} {
		other, err := send(&producerv1.Publish{Topic: topic, MessageId: "posted", Payload: []byte(`{}`)})
		if err != nil || other.GetOk() || other.GetRefusal().GetCode() != code || other.GetMessageId() != "posted" {
			t.Fatalf("another message with the ID, to %s: %v, %v; want %s", topic, other, err, code)
		}
	}

	conn, err := grpc.NewClient(s.streamAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	worker, err := workerv1.NewWorkerStreamClient(conn).Stream(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	answerTo(t, worker, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: fwdToken}}})
	task := answerTo(t, worker, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{
		Ready: &workerv1.Ready{Commands: []string{fanAuditQueue}, LeaseSeconds: 60},
	}}).GetTask().GetTask()
	if task.GetId() != "streamed:audit" || task.GetMessageId() != "streamed" || task.GetSubscription() != fanAudit || string(task.GetPayload()) != string(spaced) {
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
	s := startWakeupServer(t, 1)
	s.subscribe(t, nil)
	round := func(n int) (answers []map[string]any) {
		t.Helper()
		for _, fields := range []map[string]any{
			{},
			{fwdTaskID: fmt.Sprintf("named-%d", n)},
			{keyIdempotency: fmt.Sprintf("key-%d", n)},
			{keyDedupe: fmt.Sprintf("dedupe-%d", n), fwdDelay: 3600},
			{keyMetadata: map[string]string{"region": "eu"}, "priority": 0, keyMaxAttempts: 2},
		} {
			body := message(fields)
			body[keyCommand] = fanTopic
			created := s.want(t, http.StatusAccepted, "", http.MethodPost, pathTasks, body)
			stored := s.want(t, http.StatusOK, "", http.MethodGet, pathTasks+"/"+created.body[keyID].(string), nil)
			answers = append(answers, created.body, stored.body)
		}
		batch := s.want(t, http.StatusOK, "", http.MethodPost, pathTasksBatch, map[string]any{keyTasks: []any{map[string]any{keyCommand: fanTopic, keyPayload: 1}}})
		item, _ := batch.body[keyResults].([]any)[0].(map[string]any)
		task, _ := item[keyTask].(map[string]any)
		answers = append(answers, task)
		for _, answer := range answers {
			for _, field := range []string{keyID, keyDedupe, "createdAt", "updatedAt"} {
				delete(answer, field)
			}
		}
		return answers
	}
	without := round(1)
	for _, name := range []string{fanBilling, fanAudit} {
		s.addSubscription(t, http.StatusCreated, name, nil)
	}
	with := round(2)
	if !reflect.DeepEqual(with, without) {
		t.Fatalf("creates with subscriptions:\n%v\nwithout:\n%v", with, without)
	}
	plain := map[string]any{
		keyCommand: fanTopic, keyPayload: exactNumbers, keyStatus: "PENDING", keyMaxAttempts: 5.0,
		"lastKnownLocation": "PENDING_LIST", keyTenantID: "dev-tenant",
	}
	if !reflect.DeepEqual(with[0], plain) {
		raw, _ := json.Marshal(with[0])
		t.Fatalf("a plain create answers %s", raw)
	}
	s.expectTasks(t, fanTopic, map[string]int{keyReady: 10, keyDelayed: 2}, "twice six creates")
	for _, queue := range []string{fanQueue, fanAuditQueue} {
		s.expectTasks(t, queue, map[string]int{}, "nothing was published")
	}
}

// A message survives the leader that stored it, and the next one knows it: a
// repeat, through any node, stores nothing twice.
func TestPublishAcrossALeaderChange(t *testing.T) {
	parallelCluster(t)
	c := startForwardCluster(t, fwdOptions{shards: 1, httpPeers: true, base: staticForwardConfig})
	c.waitClusterVersion(clusterversion.Build().Max)
	leader := c.waitLeaderOfAll(wakeupTimeout)
	c.subscribe(leader, fanBilling, fanAudit)
	order := map[string]any{keyMessageID: "order-1"}
	for _, node := range []int{c.others(leader)[0], leader, c.others(leader)[1]} {
		c.publish(node, order, fanBilling, fanAudit)
	}
	unnamed := c.publish(c.others(leader)[0], nil, fanBilling, fanAudit)
	copied := c.call(leader, http.MethodGet, pathTasks+"/"+unnamed+":"+fanAudit, fwdToken, nil, nil)
	if copied.body[keyPayload] != exactNumbers {
		t.Fatalf("a follower that named the message changed its payload: %s", copied.raw)
	}

	c.nodes[leader].stop()
	next := c.waitLeaderOfAll(wakeupTimeout)
	follower := c.others(next)[0]
	for _, node := range []int{follower, next} {
		c.publish(node, order, fanBilling, fanAudit)
		c.publish(node, map[string]any{keyMessageID: unnamed}, fanBilling, fanAudit)
	}
	for _, name := range []string{fanBilling, fanAudit} {
		c.expectCopies(follower, name, "order-1", unnamed)
	}
}

// The answer of the leader is lost while it stores a message that has no ID yet. The
// follower tells the publisher the ID that the leader got, so a repeat finds the
// copies.
func TestPublishWhoseAnswerIsLost(t *testing.T) {
	apply := map[string]*hold.Gate{topicNodeOne: {}, topicNodeTwo: {}, topicNodeThree: {}}
	raftBeforeApply = func(id string, _ uint64) { apply[id].Wait() }
	t.Cleanup(func() { raftBeforeApply = nil })
	c := startForwardCluster(t, fwdOptions{shards: 1, httpPeers: true, base: staticForwardConfig, raft: func(cfg *config.RaftConfig) {
		cfg.ApplyTimeoutSeconds = int(wakeupTimeout.Seconds()) // the leader waits for its gate
	}})
	t.Cleanup(func() {
		for _, gate := range apply {
			gate.Open()
		}
	})
	c.waitClusterVersion(clusterversion.Build().Max)
	leader := c.waitLeaderOfAll(wakeupTimeout)
	c.subscribe(leader, fanBilling, fanAudit)
	c.publish(leader, nil, fanBilling, fanAudit) // the leader has applied what came before
	for _, name := range []string{fanBilling, fanAudit} {
		c.call(leader, http.MethodPost, queuePath(fanTopic+":"+name)+"/"+purgeAction+"?state=ready", fwdToken, nil, nil)
	}

	held := apply[c.nodes[leader].id]
	held.Close()
	answer := make(chan fwdResp, 1)
	go func() {
		answer <- c.call(c.others(leader)[0], http.MethodPost, publishPath(fanTopic), fwdToken, message(nil), nil)
	}()
	wait.Until(t, wakeupTimeout, "the leader to have the message in its log", func() bool { return held.Waiting() == 1 })
	c.nodes[leader].server.CloseClientConnections()
	lost := <-answer
	c.expect(lost, http.StatusBadGateway, fwdInterrupted, "publish whose answer is lost")
	id, _ := lost.body[keyMessageID].(string)
	if _, err := uuid.Parse(id); err != nil {
		t.Fatalf("the publisher does not know what to repeat: %s", lost.raw)
	}
	held.Open()
	c.publish(c.others(leader)[1], map[string]any{keyMessageID: id}, fanBilling, fanAudit)
	for _, name := range []string{fanBilling, fanAudit} {
		c.expectCopies(leader, name, id)
	}
}

// subscribe creates the topic fanTopic with these subscriptions through a node.
func (c *fwdCluster) subscribe(node int, names ...string) {
	c.t.Helper()
	c.expect(c.call(node, http.MethodPut, topicPath(fanTopic), fwdToken, limitedPolicy(nil), nil), http.StatusCreated, "", "topic")
	for _, name := range names {
		c.expect(c.call(node, http.MethodPut, subscriptionPath(fanTopic, name), fwdToken, limitedPolicy(nil), nil), http.StatusCreated, "", "subscription "+name)
	}
}

// publish gives a message to fanTopic through a node and returns its ID. It has to
// reach these subscriptions and no other.
func (c *fwdCluster) publish(node int, fields map[string]any, names ...string) string {
	c.t.Helper()
	r := c.call(node, http.MethodPost, publishPath(fanTopic), fwdToken, message(fields), nil)
	c.expect(r, http.StatusAccepted, "", "publish on "+c.nodes[node].id)
	id, _ := r.body[keyMessageID].(string)
	if r.raw != published(id, names...) {
		c.t.Fatalf("publish of %v on %s: %s, want %s", fields, c.nodes[node].id, r.raw, published(id, names...))
	}
	return id
}

// expectCopies claims everything the queue of a subscription has, which must be one
// copy of each of these messages.
func (c *fwdCluster) expectCopies(node int, subscription string, messages ...string) {
	c.t.Helper()
	var got, want []string
	for _, id := range messages {
		want = append(want, id+":"+subscription)
	}
	for id := c.take(node, fanTopic+":"+subscription); id != ""; id = c.take(node, fanTopic+":"+subscription) {
		got = append(got, id)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		c.t.Fatalf("the subscription %s has %q, want %q", subscription, got, want)
	}
}
