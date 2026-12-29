package server

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
)

// The stream half of the tenant-isolation conformance suite: every message a
// client can send on the worker and the producer stream has a case, in
// streamCases, that sends it as tenant B against tenant A's objects.

// clientMessages lists what a client can send to the gRPC services of file.
// An RPC whose request is an envelope with an "event" oneof gives one name
// per member, "<stream>.<member>". Any other RPC gives its own name, so a
// new RPC needs a case as a new message does.
func clientMessages(stream string, file protoreflect.FileDescriptor) []string {
	var names []string
	services := file.Services()
	for i := range services.Len() {
		methods := services.Get(i).Methods()
		for j := range methods.Len() {
			method := methods.Get(j)
			events := method.Input().Oneofs().ByName("event")
			if events == nil {
				names = append(names, stream+"."+string(method.Name()))
				continue
			}
			for k := range events.Fields().Len() {
				names = append(names, stream+"."+string(events.Fields().Get(k).Name()))
			}
		}
	}
	return names
}

// uncoveredStreamMessages returns the client messages of both streams that
// cases has no entry for, and the entries that name no message.
func uncoveredStreamMessages(cases map[string]func(*isolationWorld)) []string {
	messages := append(clientMessages("worker", workerv1.File_codeq_worker_v1_worker_proto), clientMessages("producer", producerv1.File_codeq_producer_v1_producer_proto)...)
	var problems []string
	for _, message := range messages {
		if _, ok := cases[message]; !ok {
			problems = append(problems, message)
		}
	}
	for key := range cases {
		if !slices.Contains(messages, key) {
			problems = append(problems, key+" (not a message of either stream)")
		}
	}
	slices.Sort(problems)
	return problems
}

// streamCases is the stream table of ADR 0018 rule 8: one entry per message
// a client can send.
func streamCases() map[string]func(*isolationWorld) {
	return map[string]func(*isolationWorld){
		"worker.hello":        (*isolationWorld).workerHelloCase,
		"worker.ready":        (*isolationWorld).workerReadyCase,
		"worker.heartbeat":    (*isolationWorld).workerHeartbeatCase,
		"worker.progress":     (*isolationWorld).workerProgressCase,
		"worker.nack":         (*isolationWorld).workerNackCase,
		"worker.defer":        (*isolationWorld).workerDeferCase,
		"worker.abandon":      (*isolationWorld).workerAbandonCase,
		"worker.result":       (*isolationWorld).workerResultCase,
		"worker.result_batch": (*isolationWorld).workerResultBatchCase,

		"producer.hello":        (*isolationWorld).producerHelloCase,
		"producer.create":       (*isolationWorld).producerCreateCase,
		"producer.create_batch": (*isolationWorld).producerCreateBatchCase,
		"producer.publish":      (*isolationWorld).producerPublishCase,
		"producer.cancel":       (*isolationWorld).producerCancelCase,
	}
}

// ------------------------------------------------------------ worker stream

// workerSession is a worker stream of tenant B that presents tenant A's
// worker ID. Events arrive on a channel so a case can wait for the one it
// expects without blocking forever on a stream that stays silent.
type workerSession struct {
	w      *isolationWorld
	stream workerv1.WorkerStream_StreamClient
	events chan *workerv1.ServerEvent
	hello  *workerv1.HelloAck
}

func (w *isolationWorld) workerSession() *workerSession {
	w.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	w.t.Cleanup(cancel)
	stream, err := workerv1.NewWorkerStreamClient(w.workerStreams()).Stream(ctx)
	if err != nil {
		w.t.Fatalf("worker stream: %v", err)
	}
	s := &workerSession{w: w, stream: stream, events: make(chan *workerv1.ServerEvent, 16)}
	s.send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: w.workerB, WorkerId: confWorkerID}}})
	go func() {
		defer close(s.events)
		for {
			ev, err := stream.Recv()
			if err != nil {
				return
			}
			select {
			case s.events <- ev:
			case <-ctx.Done():
				return
			}
		}
	}()
	s.hello = s.next("the hello ack").GetHelloAck()
	if s.hello == nil {
		w.t.Fatal("the worker stream did not answer Hello with HelloAck")
	}
	return s
}

func (s *workerSession) send(ev *workerv1.WorkerEvent) {
	s.w.t.Helper()
	if err := s.stream.Send(ev); err != nil {
		s.w.t.Fatalf("send on the worker stream: %v", err)
	}
}

// next waits for the next event of the stream.
func (s *workerSession) next(what string) *workerv1.ServerEvent {
	s.w.t.Helper()
	select {
	case ev, ok := <-s.events:
		if !ok {
			s.w.t.Fatalf("the worker stream ended while waiting for %s", what)
		}
		return ev
	case <-time.After(wait.DefaultTimeout):
		s.w.t.Fatalf("timed out after %s waiting for %s", wait.DefaultTimeout, what)
		return nil
	}
}

// expectAcksAsMissing sends one lease-holder message per task ID, the first
// of which does not exist, and requires for every task of tenant A the ack
// the missing task got: refused, with the same message.
func (w *isolationWorld) expectAcksAsMissing(message string, exchange func(s *workerSession, taskID string) (ok bool, errorMessage string)) {
	w.t.Helper()
	session := w.workerSession()
	ids, names := w.taskIDs()
	missingOK, missingMessage := exchange(session, ids[0])
	if missingOK || missingMessage == "" {
		w.t.Fatalf("%s for a task that does not exist: ok=%v message=%q; want a refusal", message, missingOK, missingMessage)
	}
	for i := 1; i < len(ids); i++ {
		if ok, got := exchange(session, ids[i]); ok || got != missingMessage {
			w.t.Errorf("%s for tenant A's %s task: ok=%v message=%q; want the ack of a task that does not exist: %q", message, names[i], ok, got, missingMessage)
		}
	}
}

// workerHelloCase: the worker ID in Hello is a label. A session that
// presents tenant A's worker ID is still a session of tenant B.
func (w *isolationWorld) workerHelloCase() {
	session := w.workerSession()
	if session.hello.GetTenantId() != isoTenantB || session.hello.GetWorkerId() != confWorkerID {
		w.t.Fatalf("HelloAck %v; want worker %s inside tenant B", session.hello, confWorkerID)
	}
}

// workerReadyCase: asked for the commands tenant A has ready tasks in, ahead
// of one of its own, the session is assigned its own task, once as a single
// assignment and once as a batch.
func (w *isolationWorld) workerReadyCase() {
	commands := append(slices.Clone(confCommands), confOwn)
	session := w.workerSession()

	own := w.ownTask(confOwn)
	session.send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{Commands: commands, LeaseSeconds: 60}}})
	assigned := session.next("the task assignment").GetTask().GetTask()
	if assigned.GetId() != own || assigned.GetTenantId() != isoTenantB {
		w.t.Fatalf("Ready was answered with %v; want tenant B's own task %s", assigned, own)
	}
	w.releaseOwn(own)

	own = w.ownTask(confOwn)
	session.send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{Commands: commands, LeaseSeconds: 60, Count: 5}}})
	batch := session.next("the task batch").GetTaskBatch().GetTasks()
	if len(batch) != 1 || batch[0].GetId() != own || batch[0].GetTenantId() != isoTenantB {
		w.t.Fatalf("Ready for five tasks was answered with %v; want only tenant B's own task %s", batch, own)
	}
	w.releaseOwn(own)
}

// releaseOwn gives back and deletes a task of tenant B that its session
// holds under confWorkerID.
func (w *isolationWorld) releaseOwn(id string) {
	w.t.Helper()
	r := w.call(http.MethodPost, pathTasks+"/"+id+"/abandon", w.workerB, nil)
	w.expect(r, http.StatusOK, "", "abandon tenant B's task")
	w.forget(id)
}

// said is a refusal in one line, or "" when there is none.
func said(why *workerv1.Refusal) string {
	if why == nil {
		return ""
	}
	return why.GetCode() + ": " + why.GetMessage()
}

func (w *isolationWorld) workerHeartbeatCase() {
	w.expectAcksAsMissing("Heartbeat", func(s *workerSession, id string) (bool, string) {
		s.send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Heartbeat{Heartbeat: &workerv1.Heartbeat{TaskId: id, ExtendSeconds: 7200}}})
		ack := s.next("the heartbeat ack").GetHeartbeatAck()
		return ack.GetOk(), said(ack.GetRefusal())
	})
}

func (w *isolationWorld) workerProgressCase() {
	w.expectAcksAsMissing("Progress", func(s *workerSession, id string) (bool, string) {
		s.send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Progress{Progress: &workerv1.Progress{TaskId: id, Value: []byte(`"by tenant B"`)}}})
		ack := s.next("the progress ack").GetProgressAck()
		return ack.GetOk(), said(ack.GetRefusal())
	})
}

func (w *isolationWorld) workerNackCase() {
	w.expectAcksAsMissing("Nack", func(s *workerSession, id string) (bool, string) {
		s.send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Nack{Nack: &workerv1.Nack{TaskId: id, Reason: "by tenant B"}}})
		ack := s.next("the nack ack").GetNackAck()
		return ack.GetOk() || ack.GetStatus() != "", said(ack.GetRefusal())
	})
}

func (w *isolationWorld) workerDeferCase() {
	w.expectAcksAsMissing("Defer", func(s *workerSession, id string) (bool, string) {
		s.send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Defer{Defer: &workerv1.Defer{TaskId: id, Reason: "by tenant B"}}})
		ack := s.next("the defer ack").GetDeferAck()
		return ack.GetOk() || ack.GetStatus() != "", said(ack.GetRefusal())
	})
}

func (w *isolationWorld) workerAbandonCase() {
	w.expectAcksAsMissing("Abandon", func(s *workerSession, id string) (bool, string) {
		s.send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Abandon{Abandon: &workerv1.Abandon{TaskId: id}}})
		ack := s.next("the abandon ack").GetAbandonAck()
		return ack.GetOk(), said(ack.GetRefusal())
	})
}

func resultBy(taskID string) *workerv1.Result {
	return &workerv1.Result{TaskId: taskID, Status: statusCompleted, ResultJson: []byte(`{"by":"tenant-b"}`)}
}

func (w *isolationWorld) workerResultCase() {
	w.expectAcksAsMissing("Result", func(s *workerSession, id string) (bool, string) {
		s.send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Result{Result: resultBy(id)}})
		ack := s.next("the result ack").GetResultAck()
		return ack.GetOk(), said(ack.GetRefusal())
	})
}

// workerResultBatchCase: one batch that names a task that does not exist and
// every task of tenant A; each of those gets the ack of the missing one.
func (w *isolationWorld) workerResultBatchCase() {
	session := w.workerSession()
	ids, names := w.taskIDs()
	results := make([]*workerv1.Result, len(ids))
	for i, id := range ids {
		results[i] = resultBy(id)
	}
	session.send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_ResultBatch{ResultBatch: &workerv1.ResultBatch{Results: results}}})
	acks := session.next("the result batch ack").GetResultAckBatch().GetAcks()
	if len(acks) != len(ids) || acks[0].GetOk() || said(acks[0].GetRefusal()) == "" {
		w.t.Fatalf("result batch acks: %v", acks)
	}
	for i := 1; i < len(acks); i++ {
		if acks[i].GetOk() || said(acks[i].GetRefusal()) != said(acks[0].GetRefusal()) || acks[i].GetTaskId() != ids[i] {
			w.t.Errorf("result batch ack for tenant A's %s task: %v; want the ack of a task that does not exist: %v", names[i], acks[i], acks[0])
		}
	}
}

// ---------------------------------------------------------- producer stream

// producerSession opens a producer stream of tenant B and returns it after
// its Hello was acknowledged.
func (w *isolationWorld) producerSession() (producerv1.ProducerStream_StreamClient, *producerv1.HelloAck) {
	w.t.Helper()
	return w.producerSessionOf(w.producerB)
}

func (w *isolationWorld) producerSessionOf(token string) (producerv1.ProducerStream_StreamClient, *producerv1.HelloAck) {
	w.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait.DefaultTimeout)
	w.t.Cleanup(cancel)
	stream, err := producerv1.NewProducerStreamClient(w.producerStreams()).Stream(ctx)
	if err != nil {
		w.t.Fatalf("producer stream: %v", err)
	}
	if err := stream.Send(&producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Hello{Hello: &producerv1.Hello{Token: token}}}); err != nil {
		w.t.Fatalf("producer hello: %v", err)
	}
	ev, err := stream.Recv()
	if err != nil || ev.GetHelloAck() == nil {
		w.t.Fatalf("producer hello ack: %v %v", ev, err)
	}
	return stream, ev.GetHelloAck()
}

func (w *isolationWorld) producerHelloCase() {
	if _, hello := w.producerSession(); hello.GetTenantId() != isoTenantB {
		w.t.Fatalf("HelloAck %v; want a session of tenant B", hello)
	}
}

// reusedCreates are creates by tenant B that reuse, in order, the
// idempotency key tenant A used over HTTP, the one it used on the stream,
// its deduplication key, its task ID, and the first and the third next to its
// concurrency key.
func reusedCreates() []*producerv1.CreateTask {
	payload := []byte(`{"owner":"tenant-b"}`)
	return []*producerv1.CreateTask{
		{Seq: 1, Command: confReady, Payload: payload, IdempotencyKey: confKey},
		{Seq: 2, Command: confReady, Payload: payload, IdempotencyKey: confStreamKey},
		{Seq: 3, Command: confDelayed, Payload: payload, DelaySeconds: 3600, DeduplicationKey: confDedupe},
		{Seq: 4, Command: confDead, Payload: payload, TaskId: confTaskID},
		{Seq: 5, Command: confKeyed, Payload: payload, ConcurrencyKey: confConcurrency, IdempotencyKey: confKey},
		{Seq: 6, Command: confKeyed, Payload: payload, ConcurrencyKey: confConcurrency, DeduplicationKey: confDedupe},
	}
}

// expectReusedAcks checks the acks of reusedCreates, by seq: the keys of
// tenant A gave tenant B tasks of its own, which are then deleted, and the
// task ID gave the conflict that is the documented exception to rule 3 of
// ADR 0018.
func (w *isolationWorld) expectReusedAcks(acks map[uint64]*producerv1.CreateAck) {
	w.t.Helper()
	foreign := map[uint64]string{1: w.tasks[taskReady], 2: w.tasks[taskStreamed], 3: w.tasks[taskDelayed], 5: w.tasks[taskKeyed], 6: w.tasks[taskParked]}
	for seq := range foreign {
		ack := acks[seq]
		if !ack.GetOk() || ack.GetTaskId() == "" || ack.GetTaskId() == foreign[seq] {
			w.t.Fatalf("stream create %d with a key of tenant A: %v; want a new task", seq, ack)
		}
		own := w.call(http.MethodGet, pathTasks+"/"+ack.GetTaskId(), w.adminB, nil)
		w.expect(own, http.StatusOK, "", "tenant B reads the task it created")
		w.expectOwn(own.body, foreign[seq], "stream create with a key of tenant A")
		w.forget(ack.GetTaskId())
	}
	if named := acks[4]; named.GetOk() || named.GetTaskId() != "" || named.GetRefusal().GetCode() != codeTaskID {
		w.t.Fatalf("stream create with tenant A's task ID: %v; want %s and no task", named, codeTaskID)
	}
}

func (w *isolationWorld) producerCreateCase() {
	stream, _ := w.producerSession()
	acks := map[uint64]*producerv1.CreateAck{}
	for _, create := range reusedCreates() {
		if err := stream.Send(&producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Create{Create: create}}); err != nil {
			w.t.Fatalf("send create: %v", err)
		}
		ev, err := stream.Recv()
		if err != nil || ev.GetCreateAck() == nil {
			w.t.Fatalf("create ack: %v %v", ev, err)
		}
		acks[ev.GetCreateAck().GetSeq()] = ev.GetCreateAck()
	}
	w.expectReusedAcks(acks)
}

func (w *isolationWorld) producerCreateBatchCase() {
	stream, _ := w.producerSession()
	batch := &producerv1.CreateTaskBatch{Tasks: reusedCreates()}
	if err := stream.Send(&producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_CreateBatch{CreateBatch: batch}}); err != nil {
		w.t.Fatalf("send create batch: %v", err)
	}
	ev, err := stream.Recv()
	if err != nil || ev.GetCreateAckBatch() == nil {
		w.t.Fatalf("create batch ack: %v %v", ev, err)
	}
	acks := map[uint64]*producerv1.CreateAck{}
	for _, ack := range ev.GetCreateAckBatch().GetAcks() {
		acks[ack.GetSeq()] = ack
	}
	w.expectReusedAcks(acks)
}

// producerCancelCase: a cancel by a producer of tenant B, and one by its
// administrator, get for every task of tenant A the ack of a task that does not
// exist.
func (w *isolationWorld) producerCancelCase() {
	ids, names := w.taskIDs()
	for who, token := range map[string]string{"a producer": w.producerB, "an administrator": w.adminB} {
		stream, _ := w.producerSessionOf(token)
		answers := make([]*producerv1.CancelAck, len(ids))
		for i, id := range ids {
			cancel := &producerv1.CancelTask{Seq: uint64(i), TaskId: id, Reason: "by tenant B"}
			if err := stream.Send(&producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Cancel{Cancel: cancel}}); err != nil {
				w.t.Fatalf("send cancel: %v", err)
			}
			ev, err := stream.Recv()
			if err != nil || ev.GetCancelAck().GetSeq() != uint64(i) {
				w.t.Fatalf("cancel ack: %v %v", ev, err)
			}
			answers[i] = ev.GetCancelAck()
		}
		missing := answers[0]
		if missing.GetOk() || missing.GetRefusal().GetCode() == "" {
			w.t.Fatalf("%s cancels a task that does not exist: %v; want a refusal", who, missing)
		}
		for i := 1; i < len(answers); i++ {
			want := &producerv1.CancelAck{Seq: uint64(i), TaskId: ids[i], Refusal: missing.GetRefusal()}
			if !proto.Equal(answers[i], want) {
				w.t.Errorf("%s of tenant B cancels tenant A's %s task: %v; want the ack of a task that does not exist: %v", who, names[i], answers[i], missing)
			}
		}
	}
}

// producerPublishCase is publishCase on the stream: a topic of tenant A is not there,
// and neither a subscription nor a message of tenant A is known to a topic of
// tenant B with its name.
func (w *isolationWorld) producerPublishCase() {
	stream, _ := w.producerSession()
	publish := func(topic, id string) *producerv1.PublishAck {
		w.t.Helper()
		answer := answerTo(w.t, stream, &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Publish{
			Publish: &producerv1.Publish{Seq: 1, Topic: topic, MessageId: id, Payload: []byte(`{"owner":"tenant-b"}`)},
		}})
		if answer.GetPublishAck() == nil {
			w.t.Fatalf("a publish to %s is answered with %v", topic, answer)
		}
		return answer.GetPublishAck()
	}
	const unused = "conf-nobody"
	missing, foreign := publish(unused, confMessageID).GetRefusal(), publish(confTopic, confMessageID).GetRefusal()
	if missing == nil || foreign.GetCode() != missing.GetCode() || strings.ReplaceAll(foreign.GetMessage(), confTopic, unused) != missing.GetMessage() {
		w.t.Fatalf("publish to tenant A's topic: %v; want the refusal for a topic that does not exist: %v", foreign, missing)
	}
	w.withTopicOfB(func() {
		if alone := publish(confTopic, confMessageID); !alone.GetOk() || alone.GetTaskCount() != 0 {
			w.t.Fatalf("publish while only tenant A has a subscription: %v", alone)
		}
		own := subscriptionPath(confTopic, confSubscription)
		w.expect(w.call(http.MethodPut, own, w.adminB, topicBody(7)), http.StatusCreated, "", "subscription of tenant B")
		if taken := publish(confTopic, strings.TrimSuffix(confCopyID, ":"+confSubscription)); taken.GetOk() || taken.GetTaskCount() != 0 || taken.GetRefusal().GetCode() != codeTaskID {
			w.t.Fatalf("publish with tenant A's message ID: %v; want %s", taken, codeTaskID)
		}
		w.expect(w.call(http.MethodDelete, own+"?deletionPolicy=Delete", w.adminB, nil), http.StatusNoContent, "", "delete tenant B's subscription")
	})
}
