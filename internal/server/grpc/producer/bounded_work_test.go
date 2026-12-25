package producer

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc"

	"github.com/osvaldoandrade/codeq/internal/core/fanout"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/crew"
	"github.com/osvaldoandrade/codeq/internal/testutil/goroutines"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/producerclient"
)

// A stream works on crew.PerStream messages at a time. These tests have more than
// that on the way.

// quickCreator creates every task at once, and publishes every message as quickly.
// With a gate it holds each of them until the gate is open.
type quickCreator struct {
	gate           chan struct{}
	creating, most atomic.Int64
}

func (c *quickCreator) CreateTask(ctx context.Context, _ domain.Command, _ string, _ int, _ string, _ int, _, _, _ string, _ time.Time, _ int, _ string) (*domain.Task, error) {
	now := c.creating.Add(1)
	defer c.creating.Add(-1)
	for most := c.most.Load(); now > most && !c.most.CompareAndSwap(most, now); most = c.most.Load() {
	}
	if c.gate != nil {
		select {
		case <-c.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &domain.Task{ID: "t"}, nil
}

func (c *quickCreator) Publish(ctx context.Context, _ fanout.Message, runAt time.Time, _ int) (fanout.Published, error) {
	_, err := c.CreateTask(ctx, "", "", 0, "", 0, "", "", "", runAt, 0, "")
	return fanout.Published{MessageID: "m"}, err
}

// liveStream is the server's end of a producer stream that the test drives.
type liveStream struct {
	grpc.ServerStream
	ctx  context.Context
	in   chan *producerv1.ProducerEvent // closed when the producer closes its side
	sent chan *producerv1.ServerEvent
}

func (s *liveStream) Context() context.Context { return s.ctx }

func (s *liveStream) Send(ev *producerv1.ServerEvent) error {
	select {
	case s.sent <- ev:
		return nil
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

func (s *liveStream) Recv() (*producerv1.ProducerEvent, error) {
	select {
	case ev, open := <-s.in:
		if !open {
			return nil, io.EOF
		}
		return ev, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

func boundedServer(creator *quickCreator) *Server {
	claims := &auth.Claims{Subject: "p", EventTypes: []string{"*"}, Raw: map[string]any{"tenantId": "tenant-a"}}
	srv := New(oneByOne{creator}, tokenValidator{"tok": claims}, nil)
	srv.Messages = creator
	return srv
}

// openLiveStream runs Stream for an authenticated producer, in the bubble of t,
// and sends ev so many times. Then the producer closes its side. ended receives
// what Stream returned.
func openLiveStream(t *testing.T, creator *quickCreator, ev *producerv1.ProducerEvent, times int) (stream *liveStream, hangUp context.CancelFunc, ended <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	stream = &liveStream{ctx: ctx, in: make(chan *producerv1.ProducerEvent), sent: make(chan *producerv1.ServerEvent)}
	done := make(chan error, 1)
	go func() { done <- boundedServer(creator).Stream(stream) }()
	stream.in <- &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Hello{Hello: &producerv1.Hello{Token: "tok"}}}
	if first := <-stream.sent; first.GetHelloAck() == nil {
		t.Fatalf("Hello is answered with %v", first)
	}
	go func() {
		for range times {
			select {
			case stream.in <- ev:
			case <-ctx.Done():
				return
			}
		}
		close(stream.in)
	}()
	return stream, cancel, done
}

// TestTheServerReadsAsFarAsTheProducerReadsItsAnswers: when nobody takes the
// acks, the server stops reading, and the stream has no more goroutines than it
// may have. Every message has its ack once the producer reads again, and only then
// does the stream end, although the producer has closed its side long ago.
func TestTheServerReadsAsFarAsTheProducerReadsItsAnswers(t *testing.T) {
	const messages = 4 * crew.PerStream
	for name, tc := range map[string]struct {
		message  *producerv1.ProducerEvent
		answered func(*producerv1.ServerEvent) bool
	}{
		"creates":          {create(1, "render"), func(ev *producerv1.ServerEvent) bool { return ev.GetCreateAck().GetOk() }},
		"batches of tasks": {batch("render", "render"), func(ev *producerv1.ServerEvent) bool { return len(ev.GetCreateAckBatch().GetAcks()) == 2 }},
		"publishes":        {publish(1, "render"), func(ev *producerv1.ServerEvent) bool { return ev.GetPublishAck().GetOk() }},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				before := goroutines.Count()
				stream, _, ended := openLiveStream(t, &quickCreator{}, tc.message, messages)
				synctest.Wait()
				// The count is that of the whole process, so it has some room.
				if more := goroutines.Count() - before; more > crew.PerStream+50 {
					t.Fatalf("%d goroutines for a stream that nobody reads, want about %d", more, crew.PerStream)
				}
				for i := range messages {
					if ev := <-stream.sent; !tc.answered(ev) {
						t.Fatalf("answer %d is %v", i, ev)
					}
				}
				if err := <-ended; err != nil {
					t.Fatalf("Stream returned %v", err)
				}
			})
		})
	}
}

// TestAProducerThatGoesAwayLeavesNothingBehind: the stream ends while all its
// goroutines are busy and a create waits for one of them. A goroutine that is left
// fails the test at the end of its bubble.
func TestAProducerThatGoesAwayLeavesNothingBehind(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		creator := &quickCreator{gate: make(chan struct{})}
		_, hangUp, ended := openLiveStream(t, creator, create(1, "render"), 4*crew.PerStream)
		synctest.Wait()
		if creating := creator.creating.Load(); creating != crew.PerStream {
			t.Errorf("%d creates in work, want %d", creating, crew.PerStream)
		}
		hangUp()
		if err := <-ended; !errors.Is(err, context.Canceled) {
			t.Fatalf("Stream returned %v", err)
		}
	})
}

// TestAProducerClientWithMoreCreatesThanTheServerTakes: our client reads while it
// sends, so it never has to wait for a server that waits for it. It has three
// times as many creates on the way as the server works on.
func TestAProducerClientWithMoreCreatesThanTheServerTakes(t *testing.T) {
	const callers, each = 3 * crew.PerStream, 5
	creator := &quickCreator{gate: make(chan struct{})}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	grpcServer := grpc.NewServer()
	boundedServer(creator).Register(grpcServer)
	go func() { _ = grpcServer.Serve(listener) }()
	t.Cleanup(grpcServer.Stop)
	client, err := producerclient.New(producerclient.Config{Addr: listener.Addr().String(), Token: "tok"})
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 6*wait.DefaultTimeout)
	defer cancel()
	session, err := client.Connect(ctx)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer session.Close()

	var acked atomic.Int64
	var producers sync.WaitGroup
	for range callers {
		producers.Go(func() {
			for range each {
				if _, err := session.Produce(ctx, producerclient.CreateRequest{Command: "render", Payload: []byte(`1`)}); err == nil {
					acked.Add(1)
				}
			}
		})
	}
	wait.Until(t, wait.DefaultTimeout, "as many creates in work as the server takes", func() bool { return creator.creating.Load() == crew.PerStream })
	close(creator.gate)
	producers.Wait()
	if got := acked.Load(); got != callers*each {
		t.Errorf("%d creates have an ack, want all %d", got, callers*each)
	}
	if most := creator.most.Load(); most != crew.PerStream {
		t.Errorf("the server worked on %d creates at a time, want %d", most, crew.PerStream)
	}
}
