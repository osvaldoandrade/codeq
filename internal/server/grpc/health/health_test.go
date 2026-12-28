package health_test

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthgrpc "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/osvaldoandrade/codeq/internal/server/grpc/health"
)

// The health of a listener as a client asks for it, over a connection in memory and in
// fake time.

const (
	service = "codeq.test.v1.Stream"
	oldName = "test.Stream" // of the same service
	second  = time.Second

	serving    = healthgrpc.HealthCheckResponse_SERVING
	notServing = healthgrpc.HealthCheckResponse_NOT_SERVING
	unknown    = healthgrpc.HealthCheckResponse_SERVICE_UNKNOWN
)

// listener is a server with one service under two names, and a client of it.
type listener struct {
	healthgrpc.HealthClient
	t      *testing.T
	srv    *grpc.Server
	health *health.Server
	ready  atomic.Bool
	leads  atomic.Bool
	asked  atomic.Int64
}

func with(t *testing.T, test func(l *listener)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		l := &listener{t: t, srv: grpc.NewServer()}
		l.ready.Store(true)
		l.leads.Store(true)
		for _, name := range []string{service, oldName} {
			l.srv.RegisterService(&grpc.ServiceDesc{ServiceName: name, HandlerType: (*any)(nil)}, nil)
		}
		l.health = health.Register(l.srv, func(ctx context.Context) bool {
			l.asked.Add(1)
			return l.ready.Load() && ctx.Err() == nil
		}, l.leads.Load)
		memory := bufconn.Listen(1 << 20)
		go func() { _ = l.srv.Serve(memory) }()
		defer l.srv.Stop()
		conn, err := grpc.NewClient("passthrough:///memory", grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return memory.DialContext(ctx) }))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		l.HealthClient = healthgrpc.NewHealthClient(conn)
		test(l)
	})
}

// is checks what the server says of each of the services now.
func (l *listener) is(want healthgrpc.HealthCheckResponse_ServingStatus, services ...string) {
	l.t.Helper()
	for _, name := range services {
		got, err := l.Check(l.t.Context(), &healthgrpc.HealthCheckRequest{Service: name})
		if err != nil || got.GetStatus() != want {
			l.t.Errorf("the health of %q is %v (%v), want %v", name, got.GetStatus(), err, want)
		}
	}
}

// watch opens a Watch that ends after a day. Without an end, a server that is silent
// where it should speak would hang the test: a Watch ticks, so fake time never stops.
func (l *listener) watch(name string) healthgrpc.Health_WatchClient {
	l.t.Helper()
	ctx, cancel := context.WithTimeout(l.t.Context(), 24*time.Hour)
	l.t.Cleanup(cancel)
	stream, err := l.Watch(ctx, &healthgrpc.HealthCheckRequest{Service: name})
	if err != nil {
		l.t.Fatal(err)
	}
	return stream
}

// told checks the next answer on a Watch, and how long it took.
func (l *listener) told(stream healthgrpc.Health_WatchClient, want healthgrpc.HealthCheckResponse_ServingStatus, within time.Duration) {
	l.t.Helper()
	began := time.Now()
	got, err := stream.Recv()
	if err != nil || got.GetStatus() != want || time.Since(began) > within {
		l.t.Errorf("told %v (%v) after %s, want %v within %s", got.GetStatus(), err, time.Since(began), want, within)
	}
}

// TestAServiceIsServingWhereAStreamCanWork: on a node that is ready and leads a shard.
// The server as a whole, which has the empty name, is serving on a follower too.
func TestAServiceIsServingWhereAStreamCanWork(t *testing.T) {
	with(t, func(l *listener) {
		l.is(serving, "", service, oldName)
		l.leads.Store(false) // no need to wait: this is asked every time
		l.is(serving, "")
		l.is(notServing, service, oldName)
		l.ready.Store(false)
		time.Sleep(second)
		l.is(notServing, "", service, oldName)
		l.leads.Store(true)
		l.is(notServing, "", service, oldName)
		l.ready.Store(true)
		time.Sleep(second)
		l.is(serving, "", service, oldName)

		_, err := l.Check(l.t.Context(), &healthgrpc.HealthCheckRequest{Service: "codeq.test.v1.Other"})
		if status.Code(err) != codes.NotFound {
			l.t.Errorf("a service that is not there: %v, want NOT_FOUND", err)
		}
	})
}

// TestAWatchTellsEveryChange, and nothing in between.
func TestAWatchTellsEveryChange(t *testing.T) {
	with(t, func(l *listener) {
		whole, one, other := l.watch(""), l.watch(service), l.watch("codeq.test.v1.Other")
		l.told(whole, serving, 0)
		l.told(one, serving, 0)
		l.told(other, unknown, 0)
		time.Sleep(time.Hour)
		l.ready.Store(false)
		l.told(whole, notServing, second)
		l.told(one, notServing, second)
		time.Sleep(time.Hour)
		l.ready.Store(true)
		l.told(whole, serving, second)
		l.told(one, serving, second)
		time.Sleep(time.Hour)
		l.leads.Store(false)
		l.told(one, notServing, second)
		time.Sleep(time.Hour)
		l.leads.Store(true)
		l.told(one, serving, second)
		l.ready.Store(false)
		l.told(whole, notServing, second) // the leader is no news about the whole
	})
}

// TestManyWatchersCostAsMuchAsOne: anybody who reaches the port can watch.
func TestManyWatchersCostAsMuchAsOne(t *testing.T) {
	with(t, func(l *listener) {
		for range 50 {
			l.told(l.watch(""), serving, 0)
			time.Sleep(second / 50)
		}
		time.Sleep(second / 100) // the ten seconds begin between two of their ticks
		l.asked.Store(0)
		time.Sleep(10 * second)
		if asked := l.asked.Load(); asked < 9 || asked > 10 {
			l.t.Errorf("50 watchers had the node checked %d times in 10 seconds, want 10", asked)
		}
	})
}

// TestACallThatEndsDoesNotSpoilTheAnswer: the others get what the node says, and not
// that one of them has gone.
func TestACallThatEndsDoesNotSpoilTheAnswer(t *testing.T) {
	with(t, func(l *listener) {
		gone, leave := context.WithCancel(l.t.Context())
		leave()
		if _, err := l.health.Check(gone, &healthgrpc.HealthCheckRequest{}); err != nil {
			l.t.Fatal(err)
		}
		l.is(serving, "")
	})
}

// TestANodeThatLeavesSaysSoAtOnce: it stops soon, and a load balancer has to send its
// clients elsewhere before that.
func TestANodeThatLeavesSaysSoAtOnce(t *testing.T) {
	with(t, func(l *listener) {
		watched := map[string]healthgrpc.Health_WatchClient{"": l.watch(""), service: l.watch(service)}
		for _, stream := range watched {
			l.told(stream, serving, 0)
		}
		l.health.Leave()
		for _, stream := range watched {
			l.told(stream, notServing, 0)
		}
		l.asked.Store(0)
		time.Sleep(time.Hour)
		l.is(notServing, "", service, oldName)
		if asked := l.asked.Load(); asked != 0 {
			l.t.Errorf("the node was checked %d times, and nothing depends on it any more", asked)
		}
		l.health.Stop()
		for name, stream := range watched {
			if got, err := stream.Recv(); status.Code(err) != codes.Unavailable {
				l.t.Errorf("the Watch of %q goes on with %v, %v; want its end with UNAVAILABLE", name, got, err)
			}
		}
	})
	(*health.Server)(nil).Leave() // a listener that was never opened
}

// TestAServerThatStopsWaitsForNoWatch: a Watch would never end by itself. The last that
// it says is that the server is not serving.
func TestAServerThatStopsWaitsForNoWatch(t *testing.T) {
	with(t, func(l *listener) {
		stream := l.watch("")
		l.told(stream, serving, 0)
		began := time.Now()
		var stopped sync.WaitGroup
		stopped.Go(func() {
			l.health.Stop()
			l.health.Stop() // once more does nothing
			l.srv.GracefulStop()
		})
		l.told(stream, notServing, 0)
		if _, err := stream.Recv(); status.Code(err) != codes.Unavailable {
			l.t.Errorf("the Watch ended with %v, want UNAVAILABLE", err)
		}
		stopped.Wait()
		if took := time.Since(began); took > second {
			l.t.Errorf("the server stopped after %s", took)
		}
	})
	(*health.Server)(nil).Stop() // a listener that was never opened
}
