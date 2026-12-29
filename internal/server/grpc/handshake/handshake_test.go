package handshake_test

import (
	"context"
	"log/slog"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/osvaldoandrade/codeq/internal/server/grpc/handshake"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/producer"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/worker"
	"github.com/osvaldoandrade/codeq/internal/testutil/goroutines"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/api/producerpb"
	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
	"github.com/osvaldoandrade/codeq/pkg/auth"
)

type anyToken struct{}

func (anyToken) Validate(string) (*auth.Claims, error) {
	return &auth.Claims{Subject: "someone", EventTypes: []string{"*"}, Scopes: []string{"codeq:claim"}, Raw: map[string]any{"tenantId": "tenant"}}, nil
}

// client is a connection to one of the stream servers, inside a bubble. The
// connection is in memory, so everything on it happens in the time of the bubble.
type client struct {
	t      *testing.T
	conn   *grpc.ClientConn
	method string
	hello  proto.Message
}

func (c client) open(ctx context.Context) grpc.ClientStream {
	c.t.Helper()
	stream, err := c.conn.NewStream(ctx, &grpc.StreamDesc{ClientStreams: true, ServerStreams: true}, c.method)
	if err != nil {
		c.t.Fatalf("open a stream: %v", err)
	}
	return stream
}

// withEachServer runs test against the worker and the producer stream, under the
// names of v1 and under the old ones.
func withEachServer(t *testing.T, test func(c client)) {
	t.Helper()
	quiet := slog.New(slog.DiscardHandler)
	for name, side := range map[string]struct {
		server interface{ Register(grpc.ServiceRegistrar) }
		client client
	}{
		"worker": {
			worker.New(nil, nil, anyToken{}, quiet, 60),
			client{method: workerv1.WorkerStream_Stream_FullMethodName, hello: &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: "t"}}}},
		},
		"worker, by its old name": {
			worker.New(nil, nil, anyToken{}, quiet, 60),
			client{method: workerpb.WorkerStream_Stream_FullMethodName, hello: &workerpb.WorkerEvent{Event: &workerpb.WorkerEvent_Hello{Hello: &workerpb.Hello{Token: "t"}}}},
		},
		"producer": {
			producer.New(nil, anyToken{}, quiet),
			client{method: producerv1.ProducerStream_Stream_FullMethodName, hello: &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Hello{Hello: &producerv1.Hello{Token: "t"}}}},
		},
		"producer, by its old name": {
			producer.New(nil, anyToken{}, quiet),
			client{method: producerpb.ProducerStream_Stream_FullMethodName, hello: &producerpb.ProducerEvent{Event: &producerpb.ProducerEvent_Hello{Hello: &producerpb.Hello{Token: "t"}}}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				listener := bufconn.Listen(1 << 20)
				server := grpc.NewServer()
				side.server.Register(server)
				go func() { _ = server.Serve(listener) }()
				defer server.Stop()
				conn, err := grpc.NewClient("passthrough:///memory", grpc.WithTransportCredentials(insecure.NewCredentials()),
					grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				conn.Connect()
				synctest.Wait()
				side.client.t, side.client.conn = t, conn
				test(side.client)
			})
		})
	}
}

// TestAStreamThatSaysNothingEnds: it gets its status in time, and nothing is left
// of it on the server while the connection stays.
func TestAStreamThatSaysNothingEnds(t *testing.T) {
	const streams = 500
	withEachServer(t, func(c client) {
		before, began := goroutines.Count(), time.Now()
		silent := make([]grpc.ClientStream, streams)
		for i := range silent {
			silent[i] = c.open(c.t.Context())
		}
		synctest.Wait()
		if open := goroutines.Count() - before; open < streams {
			c.t.Fatalf("%d goroutines for %d streams; the servers have not got them", open, streams)
		}
		for i, stream := range silent {
			// The code of a refusal would say that it is no use to try again.
			end := status.Convert(stream.RecvMsg(&emptypb.Empty{}))
			if end.Code() != codes.DeadlineExceeded || len(end.Details()) != 0 {
				c.t.Fatalf("stream %d ends with %v and the details %v, want DEADLINE_EXCEEDED and none", i, end, end.Details())
			}
		}
		if took := time.Since(began); took != handshake.Timeout {
			c.t.Errorf("the streams ended after %s, want %s", took, handshake.Timeout)
		}
		synctest.Wait()
		// The count is that of the whole process, so it has some room.
		if left := goroutines.Count() - before; left > 50 {
			c.t.Errorf("%d goroutines are left of %d streams that have ended", left, streams)
		}
	})
}

// TestAStreamWithItsFirstMessageStays: the limit is for the first message alone.
func TestAStreamWithItsFirstMessageStays(t *testing.T) {
	withEachServer(t, func(c client) {
		stream := c.open(c.t.Context())
		time.Sleep(handshake.Timeout - time.Millisecond)
		// The second Hello is refused with an event, which shows that the stream is
		// still served.
		for _, message := range []string{"the first message", "a message after a day"} {
			if err := stream.SendMsg(c.hello); err != nil {
				c.t.Fatalf("%s: %v", message, err)
			}
			if err := stream.RecvMsg(&emptypb.Empty{}); err != nil {
				c.t.Fatalf("the answer to %s: %v", message, err)
			}
			time.Sleep(24 * time.Hour)
		}
	})
}

// TestAFirstMessageInTheLastMoment: it comes while the server gives up. The stream
// is accepted or refused, and either way it ends when the client is gone.
func TestAFirstMessageInTheLastMoment(t *testing.T) {
	withEachServer(t, func(c client) {
		ctx, hangUp := context.WithCancel(c.t.Context())
		var clients sync.WaitGroup
		for range 200 {
			stream := c.open(ctx)
			clients.Go(func() {
				time.Sleep(handshake.Timeout)
				_ = stream.SendMsg(c.hello) // io.EOF when the stream has ended
				if err := stream.RecvMsg(&emptypb.Empty{}); err != nil && status.Code(err) != codes.DeadlineExceeded {
					c.t.Errorf("a first message at the last moment is answered with %v", err)
				}
			})
		}
		clients.Wait()
		hangUp()
	})
}
