package producerclient

import (
	"context"
	"io"
	"log/slog"
	"strconv"
	"testing"

	"google.golang.org/grpc"

	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
)

// loop is the server's end of a producer stream without a connection and without a server:
// it acknowledges every create. For one caller at a time it allocates nothing itself, so
// what a test counts is what the client allocates.
type loop struct {
	grpc.ClientStream
	ctx    context.Context
	events chan *producerv1.ServerEvent
	closed chan struct{}
	// one and many are the answers, which the next ones overwrite: the caller has read
	// its answer before it sends again.
	one  producerv1.CreateAck
	many []*producerv1.CreateAck
	// answers are the events of the answers, by the number of creates in a message.
	answers map[int]*producerv1.ServerEvent
}

func newLoop() *loop {
	s := &loop{events: make(chan *producerv1.ServerEvent, 16), closed: make(chan struct{}), answers: map[int]*producerv1.ServerEvent{}}
	s.answers[1] = &producerv1.ServerEvent{Event: &producerv1.ServerEvent_CreateAck{CreateAck: &s.one}}
	return s
}

func (s *loop) open(ctx context.Context, _ *grpc.ClientConn) (grpc.BidiStreamingClient[producerv1.ProducerEvent, producerv1.ServerEvent], error) {
	s.ctx = ctx
	return s, nil
}

func (s *loop) Context() context.Context { return s.ctx }

func (s *loop) CloseSend() error {
	close(s.closed)
	return nil
}

func (s *loop) Send(event *producerv1.ProducerEvent) error {
	switch e := event.Event.(type) {
	case *producerv1.ProducerEvent_Hello:
		s.events <- &producerv1.ServerEvent{Event: &producerv1.ServerEvent_HelloAck{HelloAck: &producerv1.HelloAck{MaxMessageBytes: 1 << 20}}}
	case *producerv1.ProducerEvent_Create:
		s.one.Seq, s.one.TaskId, s.one.Ok = e.Create.Seq, e.Create.TaskId, true
		s.events <- s.answers[1]
	case *producerv1.ProducerEvent_CreateBatch:
		tasks := e.CreateBatch.Tasks
		if s.answers[len(tasks)] == nil {
			for range tasks {
				s.many = append(s.many, &producerv1.CreateAck{})
			}
			s.answers[len(tasks)] = &producerv1.ServerEvent{Event: &producerv1.ServerEvent_CreateAckBatch{
				CreateAckBatch: &producerv1.CreateAckBatch{Acks: s.many[len(s.many)-len(tasks):]},
			}}
		}
		answer := s.answers[len(tasks)]
		for i, ack := range answer.GetCreateAckBatch().Acks {
			ack.Seq, ack.TaskId, ack.Ok = tasks[i].Seq, tasks[i].TaskId, true
		}
		s.events <- answer
	}
	return nil
}

func (s *loop) Recv() (*producerv1.ServerEvent, error) {
	select {
	case event := <-s.events:
		return event, nil
	case <-s.closed:
		return nil, io.EOF
	case <-s.ctx.Done():
		return nil, io.EOF
	}
}

// client returns a client of the loop, which is closed at the end of the test.
func (s *loop) client(tb testing.TB) *Client {
	tb.Helper()
	c, err := New(Config{Addr: "codeq.invalid:9092", Token: "secret", Insecure: true, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		tb.Fatal(err)
	}
	c.out.close()
	c.out = newOverStream(c.life.Context(), c.remote, s.open)
	tb.Cleanup(func() { _ = c.Close() })
	return c
}

// A create costs the process of a producer what the client allocates for it, next to the
// connection. These bounds have room for a quarter more than that is, and hold what was
// won against the 20 objects that a create once took, and the 6 of a create that went
// with seven others.
func TestWhatACreateCostsAProducer(t *testing.T) {
	c := newLoop().client(t)
	ctx := t.Context()
	request := CreateRequest{Command: "WORK", Payload: []byte(`{"bench":true}`)}
	produce := func() {
		if _, err := c.Produce(ctx, request); err != nil {
			t.Fatal(err)
		}
	}
	produce()
	one := testing.AllocsPerRun(500, produce)
	t.Logf("a create costs %.1f objects", one)
	if one > 7 {
		t.Errorf("a create costs %.1f objects, want 7 at most", one)
	}

	reqs := make([]CreateRequest, 8)
	for i := range reqs {
		reqs[i] = request
	}
	batch := func() {
		if _, err := c.ProduceBatch(ctx, reqs); err != nil {
			t.Fatal(err)
		}
	}
	batch()
	each := testing.AllocsPerRun(500, batch) / float64(len(reqs))
	t.Logf("a create of 8 at once costs %.1f objects", each)
	if each > 4 {
		t.Errorf("a create of 8 at once costs %.1f objects, want 4 at most", each)
	}
}

// BenchmarkACreate is for profiles: go test -run '^$' -bench ACreate -cpuprofile.
func BenchmarkACreate(b *testing.B) {
	request := CreateRequest{Command: "WORK", Payload: []byte(`{"bench":true}`)}
	for _, creates := range []int{1, 8} {
		b.Run(strconv.Itoa(creates), func(b *testing.B) {
			c := newLoop().client(b)
			ctx := b.Context()
			reqs := make([]CreateRequest, creates)
			for i := range reqs {
				reqs[i] = request
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N / creates {
				var err error
				if creates == 1 {
					_, err = c.Produce(ctx, request)
				} else {
					_, err = c.ProduceBatch(ctx, reqs)
				}
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// taskOf returns the task of a create on the stream.
func taskOf(r *create) *producerv1.CreateTask { return r.task(&producerv1.CreateTask{}) }
