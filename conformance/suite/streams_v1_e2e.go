package suite

import (
	"context"
	"testing"

	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"google.golang.org/grpc"
)

// AnswerTo sends ev and returns the next event of the stream.
func AnswerTo[C, S any](t *testing.T, stream grpc.BidiStreamingClient[C, S], ev *C) *S {
	t.Helper()
	if err := stream.Send(ev); err != nil {
		t.Fatalf("send %v: %v", ev, err)
	}
	return HeardOn(t, stream)
}

func HeardOn[C, S any](t *testing.T, stream grpc.BidiStreamingClient[C, S]) *S {
	t.Helper()
	event, err := stream.Recv()
	if err != nil {
		t.Fatalf("receive: %v", err)
	}
	return event
}

func (s *Suite) WorkerV1(ctx context.Context, token string) workerv1.WorkerStream_StreamClient {
	s.T.Helper()
	stream, err := workerv1.NewWorkerStreamClient(s.WorkerStreams()).Stream(ctx)
	if err != nil {
		s.T.Fatal(err)
	}
	if ack := AnswerTo(s.T, stream, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: token}}}); ack.GetHelloAck() == nil {
		s.T.Fatalf("Hello is answered with %v", ack)
	}
	return stream
}

func (s *Suite) ProducerV1(ctx context.Context, token string) producerv1.ProducerStream_StreamClient {
	s.T.Helper()
	stream, err := producerv1.NewProducerStreamClient(s.ProducerStreams()).Stream(ctx)
	if err != nil {
		s.T.Fatal(err)
	}
	if ack := AnswerTo(s.T, stream, &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Hello{Hello: &producerv1.Hello{Token: token}}}); ack.GetHelloAck() == nil {
		s.T.Fatalf("Hello is answered with %v", ack)
	}
	return stream
}
