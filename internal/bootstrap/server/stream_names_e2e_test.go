package server

import (
	"context"
	"maps"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/api/producerpb"
	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
)

// v0.9.0 serves each stream under two names: the one of its package v1, and the
// one it had before (package oldnames). Most tests of the streams open them with
// the old packages, as a client of before v0.9.0 does. This one has clients of
// both packages at one server.

// workerTalk is a worker stream. A test says once what it sends, in the messages
// of v1, and an old client sends the same with the types of its own package.
type workerTalk interface {
	Send(ev *workerv1.WorkerEvent) error
	Recv() (*workerv1.ServerEvent, error)
}

type producerTalk interface {
	Send(ev *producerv1.ProducerEvent) error
	Recv() (*producerv1.ServerEvent, error)
}

type oldWorkerTalk struct {
	stream workerpb.WorkerStream_StreamClient
}

func (o oldWorkerTalk) Send(ev *workerv1.WorkerEvent) error {
	out := &workerpb.WorkerEvent{}
	if err := recode(ev, out); err != nil {
		return err
	}
	return o.stream.Send(out)
}

func (o oldWorkerTalk) Recv() (*workerv1.ServerEvent, error) {
	ev, err := o.stream.Recv()
	if err != nil {
		return nil, err
	}
	out := &workerv1.ServerEvent{}
	return out, recode(ev, out)
}

type oldProducerTalk struct {
	stream producerpb.ProducerStream_StreamClient
}

func (o oldProducerTalk) Send(ev *producerv1.ProducerEvent) error {
	out := &producerpb.ProducerEvent{}
	if err := recode(ev, out); err != nil {
		return err
	}
	return o.stream.Send(out)
}

func (o oldProducerTalk) Recv() (*producerv1.ServerEvent, error) {
	ev, err := o.stream.Recv()
	if err != nil {
		return nil, err
	}
	out := &producerv1.ServerEvent{}
	return out, recode(ev, out)
}

// recode writes a message of one package as the message of the other.
func recode(from, to proto.Message) error {
	raw, err := proto.Marshal(from)
	if err != nil {
		return err
	}
	return proto.Unmarshal(raw, to)
}

// openWorker opens a worker stream under its old or its new name.
func (s *bindingSuite) openWorker(ctx context.Context, old bool) workerTalk {
	s.t.Helper()
	var talk workerTalk
	var err error
	if old {
		var stream workerpb.WorkerStream_StreamClient
		stream, err = workerpb.NewWorkerStreamClient(s.workerStreams()).Stream(ctx)
		talk = oldWorkerTalk{stream}
	} else {
		talk, err = workerv1.NewWorkerStreamClient(s.workerStreams()).Stream(ctx)
	}
	if err != nil {
		s.t.Fatalf("open the worker stream: %v", err)
	}
	return talk
}

// openProducer opens a producer stream under its old or its new name.
func (s *bindingSuite) openProducer(ctx context.Context, old bool) producerTalk {
	s.t.Helper()
	var talk producerTalk
	var err error
	if old {
		var stream producerpb.ProducerStream_StreamClient
		stream, err = producerpb.NewProducerStreamClient(s.producerStreams()).Stream(ctx)
		talk = oldProducerTalk{stream}
	} else {
		talk, err = producerv1.NewProducerStreamClient(s.producerStreams()).Stream(ctx)
	}
	if err != nil {
		s.t.Fatalf("open the producer stream: %v", err)
	}
	return talk
}

func (s *bindingSuite) askWorker(talk workerTalk, ev *workerv1.WorkerEvent) *workerv1.ServerEvent {
	s.t.Helper()
	if err := talk.Send(ev); err != nil {
		s.t.Fatalf("send on the worker stream: %v", err)
	}
	return s.hearWorker(talk)
}

func (s *bindingSuite) hearWorker(talk workerTalk) *workerv1.ServerEvent {
	s.t.Helper()
	ev, err := talk.Recv()
	if err != nil {
		s.t.Fatalf("the worker stream ended: %v", err)
	}
	return ev
}

func (s *bindingSuite) askProducer(talk producerTalk, ev *producerv1.ProducerEvent) *producerv1.ServerEvent {
	s.t.Helper()
	if err := talk.Send(ev); err != nil {
		s.t.Fatalf("send on the producer stream: %v", err)
	}
	answer, err := talk.Recv()
	if err != nil {
		s.t.Fatalf("the producer stream ended: %v", err)
	}
	return answer
}

func TestAStreamHasItsOldNameAndItsNewOne(t *testing.T) {
	s := newBindingSuite(t)
	names := map[bool]string{false: "v1", true: "old"}
	for _, oldProducer := range []bool{false, true} {
		for _, oldWorker := range []bool{false, true} {
			t.Run(names[oldProducer]+" producer and "+names[oldWorker]+" worker", func(t *testing.T) {
				s.t = t
				s.oneTaskOverStreams(oldProducer, oldWorker)
			})
		}
	}
}

// oneTaskOverStreams takes a task through its life on a producer stream and a
// worker stream of the given names, with a request to cancel it on the way.
func (s *bindingSuite) oneTaskOverStreams(oldProducer, oldWorker bool) {
	const command = "both-names"
	labels := map[string]string{"owner": "billing"}
	ctx, cancel := context.WithTimeout(context.Background(), wait.DefaultTimeout)
	defer cancel()

	producer := s.openProducer(ctx, oldProducer)
	hello := s.askProducer(producer, &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Hello{Hello: &producerv1.Hello{Token: staticProducerTok}}})
	if hello.GetHelloAck().GetTenantId() != suiteTenant {
		s.t.Fatalf("the producer stream answers Hello with %v", hello)
	}
	created := s.askProducer(producer, &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Create{Create: &producerv1.CreateTask{
		Seq: 7, Command: command, Payload: []byte(`{"n":1}`), MaxDeferrals: 3, Metadata: labels,
	}}}).GetCreateAck()
	if !created.GetOk() || created.GetSeq() != 7 || created.GetTaskId() == "" {
		s.t.Fatalf("the create is answered with %v", created)
	}

	worker := s.openWorker(ctx, oldWorker)
	welcome := s.askWorker(worker, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: staticWorkerTok, WorkerId: "both-names-worker"}}})
	if welcome.GetHelloAck().GetTenantId() != suiteTenant || welcome.GetHelloAck().GetWorkerId() != "both-names-worker" {
		s.t.Fatalf("the worker stream answers Hello with %v", welcome)
	}
	task := s.askWorker(worker, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{Commands: []string{command}}}}).GetTask().GetTask()
	if task.GetId() != created.GetTaskId() || string(task.GetPayload()) != `{"n":1}` || task.GetMaxDeferrals() != 3 || !maps.Equal(task.GetMetadata(), labels) {
		s.t.Fatalf("the worker got %v, want the task %s as it was created", task, created.GetTaskId())
	}

	s.withdraw(task.GetId(), withdrawn)
	if notice := s.hearWorker(worker).GetTaskCancel(); notice.GetTaskId() != task.GetId() || notice.GetReason() != withdrawn {
		s.t.Fatalf("the worker heard %v of the cancel request", notice)
	}
	ended := s.askWorker(worker, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Result{Result: &workerv1.Result{TaskId: task.GetId(), Status: statusCancelled}}}).GetResultAck()
	if !ended.GetOk() || ended.GetTaskId() != task.GetId() {
		s.t.Fatalf("the result is answered with %v", ended)
	}
	s.expectTaskStatus(task.GetId(), statusCancelled)
}
