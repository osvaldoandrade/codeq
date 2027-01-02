package leader

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// streamsOfCluster opens the streams of v1 on the nodes of a cluster.
type streamsOfCluster struct {
	*suite.Trio
	ctx context.Context
}

func (s streamsOfCluster) dial(addr string) *grpc.ClientConn {
	s.T.Helper()
	// Without passthrough gRPC asks the DNS server of the network about localhost.
	conn, err := grpc.NewClient("passthrough:///"+addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		s.T.Fatalf("dial %s: %v", addr, err)
	}
	s.T.Cleanup(func() { _ = conn.Close() })
	return conn
}

// worker opens a worker stream at addr and returns the answer to its Hello.
func (s streamsOfCluster) worker(addr string) (workerv1.WorkerStream_StreamClient, *workerv1.ServerEvent) {
	s.T.Helper()
	stream, err := workerv1.NewWorkerStreamClient(s.dial(addr)).Stream(s.ctx)
	if err != nil {
		s.T.Fatalf("open a worker stream at %s: %v", addr, err)
	}
	return stream, suite.AnswerTo(s.T, stream, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{
		Hello: &workerv1.Hello{Token: "dev-token", WorkerId: "worker-that-moves"},
	}})
}

func (s streamsOfCluster) producer(addr string) (producerv1.ProducerStream_StreamClient, *producerv1.ServerEvent) {
	s.T.Helper()
	stream, err := producerv1.NewProducerStreamClient(s.dial(addr)).Stream(s.ctx)
	if err != nil {
		s.T.Fatalf("open a producer stream at %s: %v", addr, err)
	}
	return stream, suite.AnswerTo(s.T, stream, &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Hello{
		Hello: &producerv1.Hello{Token: "dev-token"},
	}})
}

// sentTo returns the address in an event that sends a client to the leader. The stream
// has to end with it.
func (s streamsOfCluster) sentTo(code, leader string, end error) string {
	s.T.Helper()
	if code != domain.ErrNotLeader.Code || status.Code(end) != codes.Unavailable {
		s.T.Fatalf("the stream says %q and ends with %v, want %s and UNAVAILABLE", code, end, domain.ErrNotLeader.Code)
	}
	return leader
}

func (s streamsOfCluster) workerSentTo(stream workerv1.WorkerStream_StreamClient, ev *workerv1.ServerEvent) string {
	s.T.Helper()
	_, end := stream.Recv()
	return s.sentTo(ev.GetError().GetRefusal().GetCode(), ev.GetError().GetLeaderAddr(), end)
}

func (s streamsOfCluster) producerSentTo(stream producerv1.ProducerStream_StreamClient, ev *producerv1.ServerEvent) string {
	s.T.Helper()
	_, end := stream.Recv()
	return s.sentTo(ev.GetError().GetRefusal().GetCode(), ev.GetError().GetLeaderAddr(), end)
}

// follow goes from node to node as they send it on, and returns where it was served.
// While the cluster elects a leader a node may know no address, or one of before.
func (s streamsOfCluster) follow(addr string, visit func(addr string) (next string, served bool)) string {
	s.T.Helper()
	wait.Until(s.T, 30*time.Second, "a node that serves the stream", func() bool {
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
	s.T.Helper()
	for i, node := range s.Nodes {
		want := suite.NotServing
		if i == leader {
			want = suite.Serving
		}
		plain := insecure.NewCredentials()
		for _, port := range []suite.StreamPort{
			suite.WorkerPort(s.ctx, s.T, node.Settings.WorkerStreamAddr, plain),
			suite.ProducerPort(s.ctx, s.T, node.Settings.ProducerStreamAddr, plain),
		} {
			port.Becomes("", suite.Serving)
			port.Becomes(port.Service, want)
		}
	}
}

// TestStreamsFindTheLeader: a client knows one address, of a node that does not lead. It
// is sent to the leader. When the leadership moves, the streams that are open there end
// and name the next leader, and the client goes on with the lease that it had.
func TestStreamsFindTheLeader(t *testing.T) {
	node.Parallel(t)
	links := suite.RaftLinks{}
	c := suite.StartTrio(t, suite.TrioOptions{
		Shards: 1, HTTPPeers: true,
		Base: func(t *testing.T) *node.Settings {
			t.Helper()
			cfg := suite.OneToken(t)
			cfg.WorkerStreamAddr, cfg.ProducerStreamAddr = node.Addresses(t, 1)[0], node.Addresses(t, 1)[0]
			// Workers reach the node by another name. Producers are sent to the host
			// at which the nodes reach each other.
			cfg.WorkerStreamAdvertiseAddr = "localhost" + portOf(t, cfg.WorkerStreamAddr)
			return cfg
		},
		Raft: func(cfg *node.RaftSettings) { links.Join(t, cfg) },
	})
	ctx, stop := context.WithTimeout(t.Context(), 2*time.Minute)
	defer stop()
	s := streamsOfCluster{c, ctx}
	first := c.WaitLeaderOfAll(20 * time.Second)
	second := c.Others(first)[0]
	workersAt := func(node int) string { return c.Nodes[node].Settings.WorkerStreamAdvertiseAddr }
	producersAt := func(node int) string { return c.Nodes[node].Settings.ProducerStreamAddr }

	s.expectHealth(first)
	balancer := suite.WorkerPort(ctx, t, c.Nodes[second].Settings.WorkerStreamAddr, insecure.NewCredentials())
	watch := balancer.Watch(balancer.Service)
	balancer.Told(watch, suite.NotServing)

	version := c.Call(first, http.MethodGet, "/version", "", nil, nil).Body
	if version["workerStreamAddr"] != workersAt(first) || version["producerStreamAddr"] != portOf(t, producersAt(first)) {
		t.Errorf("the leader reports %v, want its streams at %s and at the port of %s", version, workersAt(first), producersAt(first))
	}
	for _, node := range c.Others(first) {
		if to := s.workerSentTo(s.worker(workersAt(node))); to != workersAt(first) {
			t.Errorf("%s sends workers to %q, want %q", c.Nodes[node].ID, to, workersAt(first))
		}
		if to := s.producerSentTo(s.producer(producersAt(node))); to != producersAt(first) {
			t.Errorf("%s sends producers to %q, want %q", c.Nodes[node].ID, to, producersAt(first))
		}
	}

	worker, welcome := s.worker(workersAt(first))
	producer, admitted := s.producer(producersAt(first))
	if welcome.GetHelloAck() == nil || admitted.GetHelloAck() == nil {
		t.Fatalf("the leader answers a worker with %v and a producer with %v", welcome, admitted)
	}
	create := &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Create{Create: &producerv1.CreateTask{Seq: 1, Command: "GENERATE_MASTER"}}}
	ready := &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{Commands: []string{"GENERATE_MASTER"}, LeaseSeconds: 600}}}
	held := suite.AnswerTo(t, producer, create).GetCreateAck().GetTaskId()
	if got := suite.AnswerTo(t, worker, ready).GetTask().GetTask().GetId(); held == "" || got != held {
		t.Fatalf("the worker got %q, and the producer had created %q", got, held)
	}
	if err := worker.Send(ready); err != nil { // it waits when the node loses the leadership
		t.Fatal(err)
	}

	links.Lead(c, second)
	balancer.Told(watch, suite.Serving)
	last := suite.HeardOn(t, worker)
	if why := last.GetReadyRefused().GetRefusal(); why != nil {
		// The Ready that waited has seen the end of the leadership first.
		if why.GetCode() != domain.ErrLeaderUnavailable.Code {
			t.Errorf("the open Ready is refused with %v", why)
		}
		last = suite.HeardOn(t, worker)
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
	served = s.follow(s.producerSentTo(producer, suite.HeardOn(t, producer)), func(addr string) (string, bool) {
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
	done := suite.AnswerTo(t, worker, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Result{
		Result: &workerv1.Result{TaskId: held, Status: "COMPLETED", ResultJson: []byte(`{}`)},
	}}).GetResultAck()
	if !done.GetOk() {
		t.Errorf("the result of the task from before is answered with %v", done)
	}
	next := suite.AnswerTo(t, producer, create).GetCreateAck().GetTaskId()
	if got := suite.AnswerTo(t, worker, ready).GetTask().GetTask().GetId(); next == "" || got != next {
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
