package server

import (
	"context"
	"maps"
	"net/http"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
)

// The streams through the production server.

// answerTo sends ev and returns the next event of the stream.
func answerTo[C, S any](t *testing.T, stream grpc.BidiStreamingClient[C, S], ev *C) *S {
	t.Helper()
	if err := stream.Send(ev); err != nil {
		t.Fatalf("send %v: %v", ev, err)
	}
	return heardOn(t, stream)
}

func heardOn[C, S any](t *testing.T, stream grpc.BidiStreamingClient[C, S]) *S {
	t.Helper()
	event, err := stream.Recv()
	if err != nil {
		t.Fatalf("receive: %v", err)
	}
	return event
}

func (s *bindingSuite) workerV1(ctx context.Context, token string) workerv1.WorkerStream_StreamClient {
	s.t.Helper()
	stream, err := workerv1.NewWorkerStreamClient(s.workerStreams()).Stream(ctx)
	if err != nil {
		s.t.Fatal(err)
	}
	if ack := answerTo(s.t, stream, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: token}}}); ack.GetHelloAck() == nil {
		s.t.Fatalf("Hello is answered with %v", ack)
	}
	return stream
}

func (s *bindingSuite) producerV1(ctx context.Context, token string) producerv1.ProducerStream_StreamClient {
	s.t.Helper()
	stream, err := producerv1.NewProducerStreamClient(s.producerStreams()).Stream(ctx)
	if err != nil {
		s.t.Fatal(err)
	}
	if ack := answerTo(s.t, stream, &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Hello{Hello: &producerv1.Hello{Token: token}}}); ack.GetHelloAck() == nil {
		s.t.Fatalf("Hello is answered with %v", ack)
	}
	return stream
}

// TestATaskOverTheStreams takes a task through its life on a producer stream and a worker
// stream, with a request to cancel it on the way.
func TestATaskOverTheStreams(t *testing.T) {
	const command, name = "over-streams", "a-worker-with-a-name"
	labels := map[string]string{"owner": "billing"}
	s := newBindingSuite(t)
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()

	producer, err := producerv1.NewProducerStreamClient(s.producerStreams()).Stream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	hello := answerTo(t, producer, &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Hello{Hello: &producerv1.Hello{Token: staticProducerTok}}})
	if hello.GetHelloAck().GetTenantId() != suiteTenant {
		t.Fatalf("the producer stream answers Hello with %v", hello)
	}
	created := answerTo(t, producer, &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Create{Create: &producerv1.CreateTask{
		Seq: 7, Command: command, Payload: []byte(`{"n":1}`), MaxDeferrals: 3, Metadata: labels,
	}}}).GetCreateAck()
	if !created.GetOk() || created.GetSeq() != 7 || created.GetTaskId() == "" {
		t.Fatalf("the create is answered with %v", created)
	}

	worker, err := workerv1.NewWorkerStreamClient(s.workerStreams()).Stream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	welcome := answerTo(t, worker, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: staticWorkerTok, WorkerId: name}}})
	if ack := welcome.GetHelloAck(); ack.GetTenantId() != suiteTenant || ack.GetWorkerId() != name {
		t.Fatalf("the worker stream answers Hello with %v", welcome)
	}
	ready := &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{Commands: []string{command}}}}
	task := answerTo(t, worker, ready).GetTask().GetTask()
	if task.GetId() != created.GetTaskId() || string(task.GetPayload()) != `{"n":1}` || task.GetMaxDeferrals() != 3 || !maps.Equal(task.GetMetadata(), labels) {
		t.Fatalf("the worker got %v, want the task %s as it was created", task, created.GetTaskId())
	}

	s.withdraw(task.GetId(), withdrawn)
	if notice := heardOn(t, worker).GetTaskCancel(); notice.GetTaskId() != task.GetId() || notice.GetReason() != withdrawn {
		t.Fatalf("the worker heard %v of the cancel request", notice)
	}
	ended := answerTo(t, worker, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Result{Result: &workerv1.Result{TaskId: task.GetId(), Status: statusCancelled}}}).GetResultAck()
	if !ended.GetOk() || ended.GetTaskId() != task.GetId() {
		t.Fatalf("the result is answered with %v", ended)
	}
	s.expectTaskStatus(task.GetId(), statusCancelled)
}

// TestTheStreamSaysWhenALeaseEnds: at the time that the task shows over HTTP. The ack of a
// heartbeat has the new end. The lease of a task with a deadline does not pass it, and is
// the one that does not end at a whole second.
func TestTheStreamSaysWhenALeaseEnds(t *testing.T) {
	s := newBindingSuite(t, true)
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	const plain, withDeadline = "lease-end", "lease-end-deadline"
	deadline := s.queueWithDeadlines(withDeadline)
	for command, body := range map[string]map[string]any{plain: {}, withDeadline: {logsExpiryKey: deadline}} {
		s.accountedTask(command, body)
		ready := &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{Commands: []string{command}, LeaseSeconds: 60}}}
		worker := s.workerV1(ctx, staticWorkerTok)
		task := answerTo(t, worker, ready).GetTask().GetTask()
		if got, want := task.GetLeaseUntil().AsTime().Format(time.RFC3339Nano), s.read(task.GetId())["leaseUntil"]; got != want {
			t.Errorf("%s: the lease ends at %v on the stream and at %v over HTTP", command, got, want)
		}
		beat := &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Heartbeat{Heartbeat: &workerv1.Heartbeat{TaskId: task.GetId(), ExtendSeconds: 7200}}}
		extended := answerTo(t, worker, beat).GetHeartbeatAck().GetLeaseUntil().AsTime()
		if got, want := extended.Format(time.RFC3339Nano), s.read(task.GetId())["leaseUntil"]; got != want || !extended.After(task.GetLeaseUntil().AsTime()) {
			t.Errorf("%s: a heartbeat extends the lease from %v to %v on the stream and to %v over HTTP", command, task.GetLeaseUntil().AsTime(), got, want)
		}
	}
}

// TestAProducerCancelsOnItsStream: a task that waits ends at once. For one that a
// worker has, the producer learns that the worker decides, and the worker learns of
// the cancel on its own stream and with the answer to its progress. The trail has
// the cancel of an administrator and not those of the producer.
func TestAProducerCancelsOnItsStream(t *testing.T) {
	const command = "stream-cancel"
	s := newBindingSuite(t)
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	token := s.producerToken(isoTenantA)
	producer, worker := s.producerV1(ctx, token), s.workerV1(ctx, s.workerToken(isoTenantA, "exporter"))
	cancel := func(stream producerv1.ProducerStream_StreamClient, id string) *producerv1.CancelAck {
		t.Helper()
		return answerTo(t, stream, &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Cancel{
			Cancel: &producerv1.CancelTask{Seq: 7, TaskId: id, Reason: withdrawn},
		}}).GetCancelAck()
	}
	report := func(id, value string) *workerv1.ProgressAck {
		t.Helper()
		return answerTo(t, worker, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Progress{
			Progress: &workerv1.Progress{TaskId: id, Value: []byte(value)},
		}}).GetProgressAck()
	}

	waits := s.createTask(token, command)
	if got, want := cancel(producer, waits), (&producerv1.CancelAck{Seq: 7, Ok: true, TaskId: waits, Status: statusCancelled}); !proto.Equal(got, want) {
		t.Fatalf("the cancel of a task that waits is answered with %v, want %v", got, want)
	}

	held := s.createTask(token, command)
	ready := &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{Commands: []string{command}, LeaseSeconds: 60}}}
	if got := answerTo(t, worker, ready).GetTask().GetTask(); got.GetId() != held || got.GetClaimedAt() == nil {
		t.Fatalf("the worker got %v, want %s and when it was claimed", got, held)
	}
	if got, want := report(held, `{ "done": 1 }`), (&workerv1.ProgressAck{TaskId: held, Ok: true}); !proto.Equal(got, want) {
		t.Fatalf("progress is answered with %v, want %v", got, want)
	}
	requested := cancel(producer, held)
	task := s.call(http.MethodGet, pathTasks+"/"+held, token, nil).body
	if progress, _ := task["progress"].(map[string]any); progress["done"] != 1.0 || task[keyCancelReason] != withdrawn {
		t.Errorf("the task is %v, want its progress and the reason of the cancel", task)
	}
	if at := requested.GetCancelRequestedAt().AsTime().Format(time.RFC3339Nano); !requested.GetOk() || requested.GetStatus() != statusInProgress || at != task[keyCancelRequestedAt] {
		t.Errorf("the cancel of a task that a worker has is answered with %v, and the task is %v", requested, task)
	}
	if told := heardOn(t, worker).GetTaskCancel(); told.GetTaskId() != held || told.GetReason() != withdrawn {
		t.Errorf("the worker is told %v", told)
	}
	if got, want := report(held, `2`), (&workerv1.ProgressAck{TaskId: held, Ok: true, CancelRequested: true}); !proto.Equal(got, want) {
		t.Errorf("progress after the cancel is answered with %v, want %v", got, want)
	}

	if got := s.trail(s.adminToken(isoTenantA), ""); len(got) != 0 {
		t.Errorf("a producer that withdraws its tasks left %+v", got)
	}
	third := s.createTask(token, command)
	if got := cancel(s.producerV1(ctx, s.adminToken(isoTenantA)), third); !got.GetOk() {
		t.Errorf("the cancel of an administrator is answered with %v", got)
	}
	got := s.trail(s.adminToken(isoTenantA), "")
	if len(got) != 1 || got[0].Action != audit.TaskCancel || got[0].Target != third || got[0].Outcome != audit.Succeeded || got[0].RequestID != "" {
		t.Errorf("the trail has %+v, want the cancel of %s by the administrator, without a request ID", got, third)
	}
	if r := s.call(http.MethodGet, pathTasks+"/"+third, token, nil); r.body[keyStatus] != statusCancelled {
		t.Errorf("the task that the administrator cancelled is %s", r.raw)
	}
}
