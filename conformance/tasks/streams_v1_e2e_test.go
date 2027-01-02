package tasks

import (
	"context"
	"maps"
	"net/http"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/osvaldoandrade/codeq/conformance/suite"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
)

// TestATaskOverTheStreams takes a task through its life on a producer stream and a worker
// stream, with a request to cancel it on the way.
func TestATaskOverTheStreams(t *testing.T) {
	t.Parallel()
	const command, name = "over-streams", "a-worker-with-a-name"
	labels := map[string]string{"owner": "billing"}
	s := suite.New(t)
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()

	producer, err := producerv1.NewProducerStreamClient(s.ProducerStreams()).Stream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	hello := suite.AnswerTo(t, producer, &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Hello{Hello: &producerv1.Hello{Token: suite.StaticProducer}}})
	if hello.GetHelloAck().GetTenantId() != "local-tenant" {
		t.Fatalf("the producer stream answers Hello with %v", hello)
	}
	created := suite.AnswerTo(t, producer, &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Create{Create: &producerv1.CreateTask{
		Seq: 7, Command: command, Payload: []byte(`{"n":1}`), MaxDeferrals: 3, Metadata: labels,
	}}}).GetCreateAck()
	if !created.GetOk() || created.GetSeq() != 7 || created.GetTaskId() == "" {
		t.Fatalf("the create is answered with %v", created)
	}

	worker, err := workerv1.NewWorkerStreamClient(s.WorkerStreams()).Stream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	welcome := suite.AnswerTo(t, worker, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: suite.StaticWorker, WorkerId: name}}})
	if ack := welcome.GetHelloAck(); ack.GetTenantId() != "local-tenant" || ack.GetWorkerId() != name {
		t.Fatalf("the worker stream answers Hello with %v", welcome)
	}
	ready := &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{Commands: []string{command}}}}
	task := suite.AnswerTo(t, worker, ready).GetTask().GetTask()
	if task.GetId() != created.GetTaskId() || string(task.GetPayload()) != `{"n":1}` || task.GetMaxDeferrals() != 3 || !maps.Equal(task.GetMetadata(), labels) {
		t.Fatalf("the worker got %v, want the task %s as it was created", task, created.GetTaskId())
	}

	s.Withdraw(task.GetId(), "the user closed the export")
	if notice := suite.HeardOn(t, worker).GetTaskCancel(); notice.GetTaskId() != task.GetId() || notice.GetReason() != "the user closed the export" {
		t.Fatalf("the worker heard %v of the cancel request", notice)
	}
	ended := suite.AnswerTo(t, worker, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Result{Result: &workerv1.Result{TaskId: task.GetId(), Status: "CANCELLED"}}}).GetResultAck()
	if !ended.GetOk() || ended.GetTaskId() != task.GetId() {
		t.Fatalf("the result is answered with %v", ended)
	}
	s.ExpectTaskStatus(task.GetId(), "CANCELLED")
}

// TestTheStreamSaysWhenALeaseEnds: at the time that the task shows over HTTP. The ack of a
// heartbeat has the new end. The lease of a task with a deadline does not pass it, and is
// the one that does not end at a whole second.
func TestTheStreamSaysWhenALeaseEnds(t *testing.T) {
	t.Parallel()
	s := suite.New(t, true)
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	const plain, withDeadline = "lease-end", "lease-end-deadline"
	deadline := queueWithDeadlines(s, withDeadline)
	for command, body := range map[string]map[string]any{plain: {}, withDeadline: {"expiresAt": deadline}} {
		accountedTask(s, command, body)
		ready := &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{Commands: []string{command}, LeaseSeconds: 60}}}
		worker := s.WorkerV1(ctx, suite.StaticWorker)
		task := suite.AnswerTo(t, worker, ready).GetTask().GetTask()
		if got, want := task.GetLeaseUntil().AsTime().Format(time.RFC3339Nano), read(s, task.GetId())["leaseUntil"]; got != want {
			t.Errorf("%s: the lease ends at %v on the stream and at %v over HTTP", command, got, want)
		}
		beat := &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Heartbeat{Heartbeat: &workerv1.Heartbeat{TaskId: task.GetId(), ExtendSeconds: 7200}}}
		extended := suite.AnswerTo(t, worker, beat).GetHeartbeatAck().GetLeaseUntil().AsTime()
		if got, want := extended.Format(time.RFC3339Nano), read(s, task.GetId())["leaseUntil"]; got != want || !extended.After(task.GetLeaseUntil().AsTime()) {
			t.Errorf("%s: a heartbeat extends the lease from %v to %v on the stream and to %v over HTTP", command, task.GetLeaseUntil().AsTime(), got, want)
		}
	}
}

// TestAProducerCancelsOnItsStream: a task that waits ends at once. For one that a
// worker has, the producer learns that the worker decides, and the worker learns of
// the cancel on its own stream and with the answer to its progress. The trail has
// the cancel of an administrator and not those of the producer.
func TestAProducerCancelsOnItsStream(t *testing.T) {
	t.Parallel()
	const command = "stream-cancel"
	s := suite.New(t)
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	token := s.ProducerToken("tenant-a")
	producer, worker := s.ProducerV1(ctx, token), s.WorkerV1(ctx, s.WorkerToken("tenant-a", "exporter"))
	cancel := func(stream producerv1.ProducerStream_StreamClient, id string) *producerv1.CancelAck {
		t.Helper()
		return suite.AnswerTo(t, stream, &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Cancel{
			Cancel: &producerv1.CancelTask{Seq: 7, TaskId: id, Reason: "the user closed the export"},
		}}).GetCancelAck()
	}
	report := func(id, value string) *workerv1.ProgressAck {
		t.Helper()
		return suite.AnswerTo(t, worker, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Progress{
			Progress: &workerv1.Progress{TaskId: id, Value: []byte(value)},
		}}).GetProgressAck()
	}

	waits := s.CreateTask(token, command)
	if got, want := cancel(producer, waits), (&producerv1.CancelAck{Seq: 7, Ok: true, TaskId: waits, Status: "CANCELLED"}); !proto.Equal(got, want) {
		t.Fatalf("the cancel of a task that waits is answered with %v, want %v", got, want)
	}

	held := s.CreateTask(token, command)
	ready := &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{Commands: []string{command}, LeaseSeconds: 60}}}
	if got := suite.AnswerTo(t, worker, ready).GetTask().GetTask(); got.GetId() != held || got.GetClaimedAt() == nil {
		t.Fatalf("the worker got %v, want %s and when it was claimed", got, held)
	}
	if got, want := report(held, `{ "done": 1 }`), (&workerv1.ProgressAck{TaskId: held, Ok: true}); !proto.Equal(got, want) {
		t.Fatalf("progress is answered with %v, want %v", got, want)
	}
	requested := cancel(producer, held)
	task := s.Call(http.MethodGet, "/v1/codeq/tasks/"+held, token, nil).Body
	if progress, _ := task["progress"].(map[string]any); progress["done"] != 1.0 || task[keyCancelReason] != "the user closed the export" {
		t.Errorf("the task is %v, want its progress and the reason of the cancel", task)
	}
	if at := requested.GetCancelRequestedAt().AsTime().Format(time.RFC3339Nano); !requested.GetOk() || requested.GetStatus() != "IN_PROGRESS" || at != task[keyCancelRequestedAt] {
		t.Errorf("the cancel of a task that a worker has is answered with %v, and the task is %v", requested, task)
	}
	if told := suite.HeardOn(t, worker).GetTaskCancel(); told.GetTaskId() != held || told.GetReason() != "the user closed the export" {
		t.Errorf("the worker is told %v", told)
	}
	if got, want := report(held, `2`), (&workerv1.ProgressAck{TaskId: held, Ok: true, CancelRequested: true}); !proto.Equal(got, want) {
		t.Errorf("progress after the cancel is answered with %v, want %v", got, want)
	}

	if got := s.Trail(s.AdminToken("tenant-a"), ""); len(got) != 0 {
		t.Errorf("a producer that withdraws its tasks left %+v", got)
	}
	third := s.CreateTask(token, command)
	if got := cancel(s.ProducerV1(ctx, s.AdminToken("tenant-a")), third); !got.GetOk() {
		t.Errorf("the cancel of an administrator is answered with %v", got)
	}
	got := s.Trail(s.AdminToken("tenant-a"), "")
	if len(got) != 1 || got[0].Action != "task.cancel" || got[0].Target != third || got[0].Outcome != "succeeded" || got[0].RequestID != "" {
		t.Errorf("the trail has %+v, want the cancel of %s by the administrator, without a request ID", got, third)
	}
	if r := s.Call(http.MethodGet, "/v1/codeq/tasks/"+third, token, nil); r.Body["status"] != "CANCELLED" {
		t.Errorf("the task that the administrator cancelled is %s", r.Raw)
	}
}
