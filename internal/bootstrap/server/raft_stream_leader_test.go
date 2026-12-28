package server

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthgrpc "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// streamsOfCluster opens the streams of v1 on the nodes of a cluster.
type streamsOfCluster struct {
	*fwdCluster
	ctx context.Context
}

func (s streamsOfCluster) dial(addr string) *grpc.ClientConn {
	s.t.Helper()
	// Without passthrough gRPC asks the DNS server of the network about localhost.
	conn, err := grpc.NewClient("passthrough:///"+addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		s.t.Fatalf("dial %s: %v", addr, err)
	}
	s.t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// worker opens a worker stream at addr and returns the answer to its Hello.
func (s streamsOfCluster) worker(addr string) (workerv1.WorkerStream_StreamClient, *workerv1.ServerEvent) {
	s.t.Helper()
	stream, err := workerv1.NewWorkerStreamClient(s.dial(addr)).Stream(s.ctx)
	if err != nil {
		s.t.Fatalf("open a worker stream at %s: %v", addr, err)
	}
	return stream, answerTo(s.t, stream, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{
		Hello: &workerv1.Hello{Token: fwdToken, WorkerId: "worker-that-moves"},
	}})
}

func (s streamsOfCluster) producer(addr string) (producerv1.ProducerStream_StreamClient, *producerv1.ServerEvent) {
	s.t.Helper()
	stream, err := producerv1.NewProducerStreamClient(s.dial(addr)).Stream(s.ctx)
	if err != nil {
		s.t.Fatalf("open a producer stream at %s: %v", addr, err)
	}
	return stream, answerTo(s.t, stream, &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Hello{
		Hello: &producerv1.Hello{Token: fwdToken},
	}})
}

// sentTo returns the address in an event that sends a client to the leader. The stream
// has to end with it.
func (s streamsOfCluster) sentTo(code, leader string, end error) string {
	s.t.Helper()
	if code != domain.ErrNotLeader.Code || status.Code(end) != codes.Unavailable {
		s.t.Fatalf("the stream says %q and ends with %v, want %s and UNAVAILABLE", code, end, domain.ErrNotLeader.Code)
	}
	return leader
}

func (s streamsOfCluster) workerSentTo(stream workerv1.WorkerStream_StreamClient, ev *workerv1.ServerEvent) string {
	s.t.Helper()
	_, end := stream.Recv()
	return s.sentTo(ev.GetError().GetRefusal().GetCode(), ev.GetError().GetLeaderAddr(), end)
}

func (s streamsOfCluster) producerSentTo(stream producerv1.ProducerStream_StreamClient, ev *producerv1.ServerEvent) string {
	s.t.Helper()
	_, end := stream.Recv()
	return s.sentTo(ev.GetError().GetRefusal().GetCode(), ev.GetError().GetLeaderAddr(), end)
}

// follow goes from node to node as they send it on, and returns where it was served.
// While the cluster elects a leader a node may know no address, or one of before.
func (s streamsOfCluster) follow(addr string, visit func(addr string) (next string, served bool)) string {
	s.t.Helper()
	wait.Until(s.t, 30*time.Second, "a node that serves the stream", func() bool {
		next, served := visit(addr)
		if next != "" {
			addr = next
		}
		return served
	})
	return addr
}

// expectHealth waits until the ports of every node say to a load balancer that streams
// can work on the leader and on no other node, and to a probe that each node is ready.
func (s streamsOfCluster) expectHealth(leader int) {
	s.t.Helper()
	for i, node := range s.nodes {
		want := notServing
		if i == leader {
			want = serving
		}
		plain := insecure.NewCredentials()
		for _, port := range []streamPort{
			workerPort(s.ctx, s.t, node.app.Config.WorkerStreamAddr, plain),
			producerPort(s.ctx, s.t, node.app.Config.ProducerStreamAddr, plain),
		} {
			for service, want := range map[string]healthgrpc.HealthCheckResponse_ServingStatus{"": serving, port.v1: want, port.old: want} {
				wait.Until(s.t, 20*time.Second, fmt.Sprintf("the health of %q on %s to be %v", service, node.id, want), func() bool {
					got, err := port.health(service)
					return err == nil && got == want
				})
			}
		}
	}
}

// TestStreamsFindTheLeader: a client knows one address, of a node that does not lead. It
// is sent to the leader. When the leadership moves, the streams that are open there end
// and name the next leader, and the client goes on with the lease that it had.
func TestStreamsFindTheLeader(t *testing.T) {
	links := raftLinks{}
	c := startForwardCluster(t, fwdOptions{
		shards: 1, httpPeers: true,
		base: func(t *testing.T) *config.Config {
			t.Helper()
			cfg := staticForwardConfig(t)
			cfg.WorkerStreamAddr, cfg.ProducerStreamAddr = freeAddr(t), freeAddr(t)
			// Workers reach the node by another name. Producers are sent to the host
			// at which the nodes reach each other.
			cfg.WorkerStreamAdvertiseAddr = "localhost" + portOf(t, cfg.WorkerStreamAddr)
			return cfg
		},
		raft: func(cfg *config.RaftConfig) { links.join(t, cfg) },
	})
	ctx, stop := context.WithTimeout(t.Context(), 2*time.Minute)
	defer stop()
	s := streamsOfCluster{c, ctx}
	first := c.waitLeaderOfAll(20 * time.Second)
	second := c.others(first)[0]
	workersAt := func(node int) string { return c.nodes[node].app.Config.WorkerStreamAdvertiseAddr }
	producersAt := func(node int) string { return c.nodes[node].app.Config.ProducerStreamAddr }

	s.expectHealth(first)
	balancer := workerPort(ctx, t, c.nodes[second].app.Config.WorkerStreamAddr, insecure.NewCredentials())
	watch := balancer.watch(balancer.v1)
	balancer.told(watch, notServing)

	version := c.call(first, http.MethodGet, "/version", "", nil, nil).body
	if version["workerStreamAddr"] != workersAt(first) || version["producerStreamAddr"] != portOf(t, producersAt(first)) {
		t.Errorf("the leader reports %v, want its streams at %s and at the port of %s", version, workersAt(first), producersAt(first))
	}
	for _, node := range c.others(first) {
		if to := s.workerSentTo(s.worker(workersAt(node))); to != workersAt(first) {
			t.Errorf("%s sends workers to %q, want %q", c.nodes[node].id, to, workersAt(first))
		}
		if to := s.producerSentTo(s.producer(producersAt(node))); to != producersAt(first) {
			t.Errorf("%s sends producers to %q, want %q", c.nodes[node].id, to, producersAt(first))
		}
	}

	worker, welcome := s.worker(workersAt(first))
	producer, admitted := s.producer(producersAt(first))
	if welcome.GetHelloAck() == nil || admitted.GetHelloAck() == nil {
		t.Fatalf("the leader answers a worker with %v and a producer with %v", welcome, admitted)
	}
	create := &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Create{Create: &producerv1.CreateTask{Seq: 1, Command: fwdCommand}}}
	ready := &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{Commands: []string{fwdCommand}, LeaseSeconds: 600}}}
	held := answerTo(t, producer, create).GetCreateAck().GetTaskId()
	if got := answerTo(t, worker, ready).GetTask().GetTask().GetId(); held == "" || got != held {
		t.Fatalf("the worker got %q, and the producer had created %q", got, held)
	}
	if err := worker.Send(ready); err != nil { // it waits when the node loses the leadership
		t.Fatal(err)
	}

	links.lead(c, second)
	balancer.told(watch, serving)
	last := heardOn(t, worker)
	if why := last.GetReadyRefused().GetRefusal(); why != nil {
		// The Ready that waited has seen the end of the leadership first.
		if why.GetCode() != domain.ErrLeaderUnavailable.Code {
			t.Errorf("the open Ready is refused with %v", why)
		}
		last = heardOn(t, worker)
	}
	served := s.follow(s.workerSentTo(worker, last), func(addr string) (string, bool) {
		stream, ev := s.worker(addr)
		if ev.GetHelloAck() != nil {
			worker = stream
			return "", true
		}
		return s.workerSentTo(stream, ev), false
	})
	if served != workersAt(second) {
		t.Errorf("the worker is served at %s, want %s", served, workersAt(second))
	}
	served = s.follow(s.producerSentTo(producer, heardOn(t, producer)), func(addr string) (string, bool) {
		stream, ev := s.producer(addr)
		if ev.GetHelloAck() != nil {
			producer = stream
			return "", true
		}
		return s.producerSentTo(stream, ev), false
	})
	if served != producersAt(second) {
		t.Errorf("the producer is served at %s, want %s", served, producersAt(second))
	}
	done := answerTo(t, worker, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Result{
		Result: &workerv1.Result{TaskId: held, Status: statusCompleted, ResultJson: []byte(`{}`)},
	}}).GetResultAck()
	if !done.GetOk() {
		t.Errorf("the result of the task from before is answered with %v", done)
	}
	next := answerTo(t, producer, create).GetCreateAck().GetTaskId()
	if got := answerTo(t, worker, ready).GetTask().GetTask().GetId(); next == "" || got != next {
		t.Errorf("the worker got %q, and the producer had created %q", got, next)
	}
	s.expectHealth(second)
}

// portOf returns the port of an address as ":port".
func portOf(t *testing.T, addr string) string {
	t.Helper()
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	return ":" + port
}
