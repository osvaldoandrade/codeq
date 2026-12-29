package producer

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osvaldoandrade/codeq/internal/server/grpc/drain"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
)

// openDrainable opens a stream on a node whose streams a notice ends.
func openDrainable(t *testing.T, creator *quickCreator) (stream *liveStream, notice *drain.Notice, ended <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	stream = &liveStream{ctx: ctx, in: make(chan *producerv1.ProducerEvent), sent: make(chan *producerv1.ServerEvent)}
	srv, done := boundedServer(creator), make(chan error, 1)
	srv.Notice = drain.NewNotice()
	go func() { done <- srv.Stream(stream) }()
	stream.in <- &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Hello{Hello: &producerv1.Hello{Token: "tok"}}}
	if first := <-stream.sent; first.GetHelloAck() == nil {
		t.Fatalf("Hello is answered with %v", first)
	}
	return stream, srv.Notice, done
}

// A create or a publish gets its ack before and after Drain, until the producer closes
// the stream. The server waits for the ones that it has when the notice comes.
func TestAProducerGetsItsAcksAfterDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		creator := &quickCreator{gate: make(chan struct{})}
		stream, notice, ended := openDrainable(t, creator)
		stream.in <- create(1, "render")
		stream.in <- publish(2, "orders")
		synctest.Wait() // the store has both
		notice.Give(time.Now().Add(15 * time.Second))
		if d := (<-stream.sent).GetDrain(); d.GetGraceSeconds() != 15 {
			t.Fatalf("the producer got %v, want Drain with 15 s", d)
		}
		stream.in <- create(3, "render")
		stream.in <- publish(4, "orders")
		time.Sleep(5 * time.Second)
		close(creator.gate)
		for range 4 {
			if ev := <-stream.sent; !ev.GetCreateAck().GetOk() && !ev.GetPublishAck().GetOk() {
				t.Errorf("a create or a publish got %v", ev)
			}
		}
		close(stream.in)
		if err := <-ended; err != nil {
			t.Errorf("the stream ended with %v, the producer has closed it", err)
		}
	})
}

// The server ends the stream of a producer that does not know Drain, and answers what it
// has taken before.
func TestTheServerEndsTheStreamOfASilentProducer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream, notice, ended := openDrainable(t, &quickCreator{})
		began := time.Now()
		notice.Give(began.Add(15 * time.Second))
		if (<-stream.sent).GetDrain() == nil {
			t.Fatal("no Drain")
		}
		stream.in <- create(1, "render")
		if ack := (<-stream.sent).GetCreateAck(); !ack.GetOk() {
			t.Errorf("a create got %v", ack)
		}
		if err := <-ended; !errors.Is(err, drain.ErrEnded) {
			t.Errorf("the stream ended with %v", err)
		}
		if took := time.Since(began); took < time.Second || took > 2*time.Second {
			t.Errorf("the stream ended after %s, want a second after the last create", took)
		}
	})
}
