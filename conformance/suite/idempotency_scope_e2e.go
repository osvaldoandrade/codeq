package suite

import (
	"context"
	"time"

	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
)

// StreamCreateTask opens a producer stream with token, sends create and
// returns its ack.
func (s *Suite) StreamCreateTask(token string, create *producerv1.CreateTask) *producerv1.CreateAck {
	s.T.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := producerv1.NewProducerStreamClient(s.ProducerStreams()).Stream(ctx)
	if err != nil {
		s.T.Fatalf("producer stream: %v", err)
	}
	_ = stream.Send(&producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Hello{Hello: &producerv1.Hello{Token: token}}})
	if _, err := stream.Recv(); err != nil {
		s.T.Fatalf("producer hello: %v", err)
	}
	_ = stream.Send(&producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Create{Create: create}})
	ev, err := stream.Recv()
	if err != nil || ev.GetCreateAck() == nil {
		s.T.Fatalf("producer create ack: %v %v", ev, err)
	}
	return ev.GetCreateAck()
}
