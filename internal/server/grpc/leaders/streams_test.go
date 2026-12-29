package leaders_test

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"

	"github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/peerversion"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/drain"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/leaders"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/producer"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/worker"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/api/producerpb"
	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// These tests have the servers of both streams on a node of a cluster whose leader the
// test names.

const (
	thisNode    = "node-1"
	anotherNode = "node-2"
	goodToken   = "a token"
)

// shard is the one Raft group of the node.
type shard struct{ leader atomic.Value }

func (s *shard) IsLeader() bool { return s.leader.Load() == thisNode }

func (s *shard) LeaderInfo() (id, addr string) {
	id, _ = s.leader.Load().(string)
	return id, ""
}

type oneToken struct{}

func (oneToken) Validate(token string) (*auth.Claims, error) {
	if token != goodToken {
		return nil, auth.ErrInvalidToken
	}
	return &auth.Claims{
		Subject: "someone", EventTypes: []string{"*"}, Scopes: []string{auth.ScopeClaim, auth.ScopeHeartbeat},
		Raw: map[string]any{"tenantId": "tenant"},
	}, nil
}

// work holds every message until the test lets it go on, and has no task for a Ready.
type work struct {
	worker.Scheduler
	begun atomic.Int64
	gate  chan struct{}
}

func (w *work) Heartbeat(context.Context, string, string, string, int) (task.Extended, error) {
	w.begun.Add(1)
	<-w.gate
	return task.Extended{}, nil
}

func (w *work) AwaitTask(_, wait context.Context, _ string, _ []domain.Command, _ int, _ string) (*domain.Task, error) {
	<-wait.Done()
	return nil, nil
}

type creates struct {
	producer.Scheduler
	*work
}

func (c creates) CreateTask(context.Context, domain.Command, string, int, string, int, string, string, string, time.Time, int, string) (*domain.Task, error) {
	c.begun.Add(1)
	<-c.gate
	return &domain.Task{ID: "t"}, nil
}

// side is one kind of stream under one name, with a client of it.
type side struct {
	t      *testing.T
	shard  *shard
	work   *work
	notice *drain.Notice
	conn   *grpc.ClientConn
	method string
	hello  func(token string) proto.Message
	// messages are for a server that is at work. ack names the answer to the last.
	messages []proto.Message
	ack      string
	event    func() proto.Message
	// addr is where the leader takes these streams.
	addr string
	old  bool
}

// heard is an event of a server, in terms that all packages share.
type heard struct {
	event  string
	code   string
	leader string
	wait   time.Duration
}

var toTheLeader = heard{event: "error", code: "not_leader", wait: time.Second}

type refusal interface {
	GetCode() string
}

func (s side) open() grpc.ClientStream {
	s.t.Helper()
	stream, err := s.conn.NewStream(s.t.Context(), &grpc.StreamDesc{ClientStreams: true, ServerStreams: true}, s.method)
	if err != nil {
		s.t.Fatalf("open a stream: %v", err)
	}
	return stream
}

func (s side) send(stream grpc.ClientStream, messages ...proto.Message) {
	s.t.Helper()
	for _, message := range messages {
		if err := stream.SendMsg(message); err != nil {
			s.t.Fatalf("send %v: %v", message, err)
		}
	}
}

// hear returns the next event of a stream, or how it has ended.
func (s side) hear(stream grpc.ClientStream) (heard, error) {
	s.t.Helper()
	ev := s.event()
	if err := stream.RecvMsg(ev); err != nil {
		return heard{}, err
	}
	message := ev.ProtoReflect()
	field := message.WhichOneof(message.Descriptor().Oneofs().ByName("event"))
	if field == nil {
		s.t.Fatalf("an empty event: %v", ev)
	}
	got, body := heard{event: string(field.Name())}, message.Get(field).Message()
	if leader := body.Descriptor().Fields().ByName("leader_addr"); leader != nil {
		got.leader = body.Get(leader).String()
	}
	switch why := body.Interface().(type) {
	case *workerv1.ServerError:
		got.code, got.wait = why.GetRefusal().GetCode(), why.GetRefusal().GetRetryAfter().AsDuration()
	case *producerv1.ServerError:
		got.code, got.wait = why.GetRefusal().GetCode(), why.GetRefusal().GetRetryAfter().AsDuration()
	}
	return got, nil
}

func (s side) expect(stream grpc.ClientStream, want heard) {
	s.t.Helper()
	if got, err := s.hear(stream); err != nil || got != want {
		s.t.Fatalf("the stream says %+v, %v; want %+v", got, err, want)
	}
}

// expectEnd reads the end of a stream that has sent its client to another node.
func (s side) expectEnd(stream grpc.ClientStream) {
	s.t.Helper()
	got, err := s.hear(stream)
	st := status.Convert(err)
	if st.Code() != codes.Unavailable {
		s.t.Fatalf("the stream goes on with %+v, %v; want its end with UNAVAILABLE", got, err)
	}
	if !slices.ContainsFunc(st.Details(), func(detail any) bool {
		why, ok := detail.(refusal)
		return ok && why.GetCode() == toTheLeader.code
	}) {
		s.t.Errorf("the status %v does not say why", st)
	}
}

// onEverySide runs test for both streams under both names. shard starts with leader.
func onEverySide(t *testing.T, leader string, test func(s side)) {
	t.Helper()
	heartbeat := &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Heartbeat{Heartbeat: &workerv1.Heartbeat{TaskId: "t"}}}
	ready := &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{Commands: []string{"render"}}}}
	create := &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Create{Create: &producerv1.CreateTask{Command: "render"}}}
	workers := side{
		method: workerv1.WorkerStream_Stream_FullMethodName, addr: anotherNode + ":9091",
		messages: []proto.Message{ready, heartbeat}, ack: "heartbeat_ack",
		hello: func(token string) proto.Message {
			return &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: token}}}
		},
		event: func() proto.Message { return &workerv1.ServerEvent{} },
	}
	producers := side{
		method: producerv1.ProducerStream_Stream_FullMethodName, addr: anotherNode + ":9092",
		messages: []proto.Message{create}, ack: "create_ack",
		hello: func(token string) proto.Message {
			return &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Hello{Hello: &producerv1.Hello{Token: token}}}
		},
		event: func() proto.Message { return &producerv1.ServerEvent{} },
	}
	// What a client sends has the same bytes under both names.
	oldWorkers, oldProducers := workers, producers
	oldWorkers.method, oldWorkers.old = workerpb.WorkerStream_Stream_FullMethodName, true
	oldWorkers.event = func() proto.Message { return &workerpb.ServerEvent{} }
	oldProducers.method, oldProducers.old = producerpb.ProducerStream_Stream_FullMethodName, true
	oldProducers.event = func() proto.Message { return &producerpb.ServerEvent{} }

	for name, s := range map[string]side{
		"worker": workers, "worker, by its old name": oldWorkers, "producer": producers, "producer, by its old name": oldProducers,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s.t, s.shard, s.work, s.notice = t, &shard{}, &work{gate: make(chan struct{})}, drain.NewNotice()
				s.shard.leader.Store(leader)
				s.serve(test)
			})
		})
	}
}

// serve runs test while a node serves both streams.
func (s side) serve(test func(s side)) {
	quiet := slog.New(slog.DiscardHandler)
	watch := leaders.NewWatch([]leaders.Group{s.shard}, func(_ context.Context, node string) (peerversion.Streams, error) {
		return peerversion.Streams{Worker: node + ":9091", Producer: node + ":9092"}, nil
	}, quiet)
	ctx, stop := context.WithCancel(s.t.Context())
	var running sync.WaitGroup
	defer running.Wait()
	defer stop()
	running.Go(func() { watch.Run(ctx) })

	workers := worker.New(s.work, nil, oneToken{}, quiet, 60)
	workers.Leaders, workers.Notice = watch.Workers(), s.notice
	producers := producer.New(creates{work: s.work}, oneToken{}, quiet)
	producers.Leaders, producers.Notice = watch.Producers(), s.notice
	listener, server := bufconn.Listen(1<<20), grpc.NewServer()
	workers.Register(server)
	producers.Register(server)
	running.Go(func() { _ = server.Serve(listener) })
	defer server.Stop()

	conn, err := grpc.NewClient("passthrough:///memory", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	if err != nil {
		s.t.Fatal(err)
	}
	defer conn.Close()
	s.conn = conn
	test(s)
}

// TestANodeThatLeadsNothingSendsItsClientsToTheLeader: at once, so that a worker does
// not wait there for tasks that never come. An old client would not understand it.
func TestANodeThatLeadsNothingSendsItsClientsToTheLeader(t *testing.T) {
	for _, leader := range []string{anotherNode, ""} {
		onEverySide(t, leader, func(s side) {
			close(s.work.gate)
			stream, began := s.open(), time.Now()
			s.send(stream, s.hello(goodToken))
			if s.old {
				s.expect(stream, heard{event: "hello_ack"})
				s.send(stream, s.messages...)
				s.expect(stream, heard{event: s.ack})
				return
			}
			want := toTheLeader
			if leader != "" {
				want.leader = s.addr
			}
			s.expect(stream, want)
			s.expectEnd(stream)
			if took := time.Since(began); took != 0 {
				s.t.Errorf("the client was told after %s", took)
			}
		})
	}
}

// TestOnlyAClientWithATokenLearnsWhereTheLeaderIs: the address says something about the
// inside of the cluster.
func TestOnlyAClientWithATokenLearnsWhereTheLeaderIs(t *testing.T) {
	onEverySide(t, anotherNode, func(s side) {
		stream := s.open()
		s.send(stream, s.hello("another token"))
		if got, err := s.hear(stream); status.Code(err) != codes.Unauthenticated {
			s.t.Errorf("a client without a valid token gets %+v, %v", got, err)
		}
	})
}

// TestAStreamWhoseNodeLosesItsLastShard: what the server has begun is answered. What
// comes after that is not begun, and the client does it again on the leader. An old
// stream goes on.
func TestAStreamWhoseNodeLosesItsLastShard(t *testing.T) {
	onEverySide(t, thisNode, func(s side) {
		stream := s.open()
		s.send(stream, s.hello(goodToken))
		s.expect(stream, heard{event: "hello_ack"})
		s.send(stream, s.messages...)
		synctest.Wait()
		s.shard.leader.Store(anotherNode)
		time.Sleep(time.Second)
		s.send(stream, s.messages...)
		synctest.Wait()

		want := int64(1)
		if s.old {
			want = 2
		}
		if begun := s.work.begun.Load(); begun != want {
			s.t.Errorf("the server has begun %d messages, want %d", begun, want)
		}
		close(s.work.gate)
		for range want {
			s.expect(stream, heard{event: s.ack})
		}
		if s.old {
			time.Sleep(time.Hour)
			s.send(stream, s.messages...)
			s.expect(stream, heard{event: s.ack})
			return
		}
		to := toTheLeader
		to.leader = s.addr
		s.expect(stream, to)
		s.expectEnd(stream)
	})
}

// TestAStreamOutlivesTheElectionThatItsNodeWins: with no more to be seen than some
// refused messages.
func TestAStreamOutlivesTheElectionThatItsNodeWins(t *testing.T) {
	onEverySide(t, thisNode, func(s side) {
		close(s.work.gate)
		stream := s.open()
		s.send(stream, s.hello(goodToken))
		s.expect(stream, heard{event: "hello_ack"})
		s.shard.leader.Store("")
		time.Sleep(2 * time.Second)
		s.shard.leader.Store(thisNode)
		time.Sleep(time.Hour)
		s.send(stream, s.messages...)
		s.expect(stream, heard{event: s.ack})
	})
}

// TestAStreamOfANodeThatStops: the node leads until its streams have ended, so the
// client reports on this one. When another node leads before that, a client of v1 is
// told where to go, and one of an old stream goes on until it is silent.
func TestAStreamOfANodeThatStops(t *testing.T) {
	onEverySide(t, thisNode, func(s side) {
		close(s.work.gate)
		stream := s.open()
		s.send(stream, s.hello(goodToken))
		s.expect(stream, heard{event: "hello_ack"})
		s.notice.Give(time.Now().Add(time.Minute))
		s.expect(stream, heard{event: "drain"})
		s.send(stream, s.messages...)
		s.expect(stream, heard{event: s.ack})
		s.shard.leader.Store(anotherNode)
		if s.old {
			if got, err := s.hear(stream); !errors.Is(err, drain.ErrEnded) {
				s.t.Errorf("an old client that has nothing to say gets %+v, %v; want %v", got, err, drain.ErrEnded)
			}
			return
		}
		want := toTheLeader
		want.leader = s.addr
		s.expect(stream, want)
		s.expectEnd(stream)
	})
}

// TestADrainNamesTheNodeThatLeadsAlready: the client need not look for it.
func TestADrainNamesTheNodeThatLeadsAlready(t *testing.T) {
	onEverySide(t, thisNode, func(s side) {
		stream := s.open()
		s.send(stream, s.hello(goodToken))
		s.expect(stream, heard{event: "hello_ack"})
		s.shard.leader.Store(anotherNode)
		s.notice.Give(time.Now().Add(time.Minute))
		want := heard{event: "drain"}
		if !s.old {
			want.leader = s.addr
		}
		s.expect(stream, want)
	})
}

// TestAClientThatLeavesWhileItIsSentAway: the server has nobody to tell, and the stream
// ends all the same.
func TestAClientThatLeavesWhileItIsSentAway(t *testing.T) {
	onEverySide(t, thisNode, func(s side) {
		ctx, leave := context.WithCancel(s.t.Context())
		stream, err := s.conn.NewStream(ctx, &grpc.StreamDesc{ClientStreams: true, ServerStreams: true}, s.method)
		if err != nil {
			s.t.Fatal(err)
		}
		s.send(stream, s.hello(goodToken))
		s.expect(stream, heard{event: "hello_ack"})
		s.send(stream, s.messages...)
		synctest.Wait()
		s.shard.leader.Store(anotherNode)
		time.Sleep(time.Second)
		leave()
		// The server has to know that the client has left before its work goes on. Until
		// then it answers what it has begun and says where to go, as it does for a client
		// that is there, and gRPC gives the client what has arrived before it says that
		// the stream was cancelled.
		synctest.Wait()
		close(s.work.gate)
		if got, err := s.hear(stream); !errors.Is(status.FromContextError(context.Canceled).Err(), err) && status.Code(err) != codes.Canceled {
			s.t.Errorf("the client hears %+v, %v", got, err)
		}
		synctest.Wait()
		if open, _ := s.notice.Streams(); open != 0 {
			s.t.Errorf("%d streams go on at the server without their client", open)
		}
	})
}
