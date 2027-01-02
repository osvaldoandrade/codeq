package cluster

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/producerclient"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

// withBothStreams serves workers and producers over gRPC on every node.
func withBothStreams(t *testing.T) func(*node.Settings) {
	t.Helper()
	return func(cfg *node.Settings) {
		cfg.WorkerStreamAddr, cfg.ProducerStreamAddr = node.Addresses(t, 1)[0], node.Addresses(t, 1)[0]
	}
}

// streamsOf returns the addresses of the worker streams and of the producer streams of some
// nodes.
func streamsOf(nodes []*suite.Member) (workers, producers []string) {
	for _, n := range nodes {
		workers, producers = append(workers, n.Settings.WorkerStreamAddr), append(producers, n.Settings.ProducerStreamAddr)
	}
	return workers, producers
}

// heldWorker is a worker of the Go SDK with one handler, which works on a task until the
// test lets it finish.
type heldWorker struct {
	t *testing.T
	// began gets the ID of a task, finish ends its handler, and settled says what became of
	// it.
	began   chan string
	finish  chan struct{}
	settled chan error
}

// runWorker runs a worker for RENDER that knows some streams, until the test is over.
func runWorker(t *testing.T, streams []string, leaseSeconds int, changes ...func(*workerclient.Config)) *heldWorker {
	t.Helper()
	w := &heldWorker{t: t, began: make(chan string, 1), finish: make(chan struct{}), settled: make(chan error, 1)}
	cfg := workerclient.Config{
		Addr: strings.Join(streams, ","), Token: "dev-token", Commands: []string{"RENDER"}, LeaseSeconds: leaseSeconds,
		Insecure: true, Logger: slog.New(slog.NewTextHandler(t.Output(), nil)),
		OnSettled: func(_ workerclient.Task, err error) { w.settled <- err },
	}
	for _, change := range changes {
		change(&cfg)
	}
	worker, err := workerclient.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() {
		ended <- worker.Run(ctx, func(ctx context.Context, task workerclient.Task) workerclient.Result {
			w.began <- task.ID
			select {
			case <-w.finish:
				return workerclient.Completed(nil)
			case <-ctx.Done():
				return workerclient.NackWithBackoff(context.Cause(ctx).Error())
			}
		})
	}()
	t.Cleanup(func() {
		stop()
		if err := <-ended; err != nil {
			t.Errorf("Run = %v", err)
		}
		_ = worker.Close()
	})
	return w
}

// takes creates a task, and returns its ID once the worker has it.
func (w *heldWorker) takes(producer *producerclient.Client) (id string) {
	w.t.Helper()
	id, err := producer.Produce(w.t.Context(), producerclient.CreateRequest{Command: "RENDER", Payload: []byte(`{}`)})
	if err != nil {
		w.t.Fatal(err)
	}
	select {
	case got := <-w.began:
		if got != id {
			w.t.Fatalf("the worker has got %s, want %s", got, id)
		}
	case <-time.After(suite.Patience):
		w.t.Fatalf("the worker has not got %s", id)
	}
	return id
}

// finishes lets the handler finish, and waits until a server has stored that.
func (w *heldWorker) finishes() {
	w.t.Helper()
	select {
	case w.finish <- struct{}{}:
	case err := <-w.settled:
		w.t.Fatalf("the handler has ended before it was done: %v", err)
	}
	select {
	case err := <-w.settled:
		if err != nil {
			w.t.Errorf("the task of the worker did not end as its handler said: %v", err)
		}
	case <-time.After(time.Minute):
		w.t.Fatal("no server has stored what the handler returned")
	}
}

// expectDone checks that a node has a task as completed by its first delivery.
func expectDone(t *testing.T, on *suite.Member, id string) {
	t.Helper()
	var task domain.Task
	code, body := suite.DoJSON(t, t.Context(), http.MethodGet, on.URL()+"/v1/codeq/tasks/"+id, "dev-token", nil, &task)
	if code != http.StatusOK || task.Status != domain.StatusCompleted || task.Attempts != 1 {
		t.Errorf("%s answers %d %s; want task %s completed after one delivery", on.ID, code, body, id)
	}
}

// keepCreating creates tasks for ARCHIVE, one after the other, until expectAll is called.
// That one checks that a node has each of them once. None may fail. created counts them.
func keepCreating(t *testing.T, producer *producerclient.Client) (created *atomic.Int64, expectAll func(on *suite.Member)) {
	t.Helper()
	enough, ended := make(chan struct{}), make(chan struct{})
	created = new(atomic.Int64)
	go func() {
		defer close(ended)
		for {
			if _, err := producer.Produce(t.Context(), producerclient.CreateRequest{Command: "ARCHIVE", Payload: []byte(`{}`)}); err != nil {
				t.Errorf("after %d creates one has failed: %v", created.Load(), err)
				return
			}
			created.Add(1)
			select {
			case <-enough:
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()
	t.Cleanup(func() { <-ended })
	return created, func(on *suite.Member) {
		t.Helper()
		close(enough)
		<-ended
		var queue domain.QueueStats
		code, body := suite.DoJSON(t, t.Context(), http.MethodGet, on.URL()+"/v1/codeq/admin/queues/ARCHIVE", "dev-token", nil, &queue)
		if code != http.StatusOK || queue.Ready != created.Load() {
			t.Errorf("%s answers %d %s; want the %d tasks that were created", on.ID, code, body, created.Load())
		}
	}
}

// bareWorker opens a worker stream that the test reads itself. It stays when the node asks
// it to leave.
func bareWorker(t *testing.T, addr string) workerv1.WorkerStream_StreamClient {
	t.Helper()
	wait.Listening(t, addr)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	stream, err := workerv1.NewWorkerStreamClient(suite.WorkerPort(ctx, t, addr, insecure.NewCredentials()).Conn).Stream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	hello := &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: "dev-token"}}}
	if ack := suite.AnswerTo(t, stream, hello); ack.GetHelloAck() == nil {
		t.Fatalf("Hello is answered with %v", ack)
	}
	return stream
}

// takeOn has a worker stream take a task that waits, and returns its ID.
func takeOn(t *testing.T, stream workerv1.WorkerStream_StreamClient, command string) (id string) {
	t.Helper()
	ready := &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{Commands: []string{command}, Count: 1}}}
	got := suite.AnswerTo(t, stream, ready)
	if id = got.GetTask().GetTask().GetId(); id == "" {
		t.Fatalf("a Ready is answered with %v, want a task", got)
	}
	return id
}

// TestTheStreamsOfANodeThatStops end without a loss. What a worker reports on its stream
// only a leader can store, so the node keeps its shards for a worker whose lease is too
// short to wait for the next leader. No other node takes a create on a stream until then, so
// this one goes on taking them. All clients go on at the next leader, and no create fails.
func TestTheStreamsOfANodeThatStops(t *testing.T) {
	node.Parallel(t)
	const shards, lease = 2, 2
	c, _ := startSharded(t, shards, withBothStreams(t))
	leader := gather(c, shards)
	workers, producers := streamsOf(c.Nodes)
	producer, worker := suite.ProducerOn(t, producers...), runWorker(t, workers, lease)
	rendered := worker.takes(producer)
	created, expectCreated := keepCreating(t, producer)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	balancer := suite.WorkerPort(ctx, t, leader.Settings.WorkerStreamAddr, insecure.NewCredentials())
	health := balancer.Watch(balancer.Service)
	balancer.Told(health, suite.Serving)
	told := bareWorker(t, leader.Settings.WorkerStreamAddr)

	stopped := make(chan struct{})
	go func() { drain(leader); close(stopped) }()
	balancer.Told(health, suite.NotServing) // long before the node has stopped
	for asked := false; !asked; {
		heard, err := told.Recv()
		if err != nil {
			t.Fatalf("a worker stream ends with %v before the node has asked it to leave", err)
		}
		asked = heard.GetDrain() != nil
	}
	before := created.Load()
	select {
	case <-stopped:
		t.Error("the node has stopped while a worker had a task that it could not keep")
	case <-time.After(3 * lease * time.Second): // the worker has renewed its lease meanwhile
	}
	if n := created.Load() - before; n < 20 {
		t.Errorf("%d creates while the node waited for the worker, want them to go on", n)
	}
	worker.finishes()
	finished := time.Now()
	<-stopped
	if took := time.Since(finished); took > balancerTime+10*time.Second {
		t.Errorf("the node stopped %s after its last worker had left", took)
	}
	heir := gather(c, shards)
	expectDone(t, heir, rendered)
	next := worker.takes(producer)
	worker.finishes()
	expectDone(t, heir, next)
	expectCreated(heir)
}

// TestAWorkerWhoseLeaseLastsLeavesANodeThatStops at once: nobody waits for its handler,
// which can take long, and the next leader stores the result.
func TestAWorkerWhoseLeaseLastsLeavesANodeThatStops(t *testing.T) {
	node.Parallel(t)
	const shards, lease = 2, 120
	c, _ := startSharded(t, shards, withBothStreams(t))
	leader := gather(c, shards)
	workers, producers := streamsOf(c.Nodes)
	producer, worker := suite.ProducerOn(t, producers...), runWorker(t, workers, lease)
	rendered := worker.takes(producer)

	began := time.Now()
	drain(leader)
	if took := time.Since(began); took > balancerTime+10*time.Second {
		t.Errorf("the node stopped after %s, although no client needed it any more", took)
	}
	worker.finishes()
	heir := gather(c, shards)
	expectDone(t, heir, rendered)
	next := worker.takes(producer)
	worker.finishes()
	expectDone(t, heir, next)
}

// closingStream says when the client closes its side of a stream.
type closingStream struct {
	grpc.ClientStream
	closed func()
}

func (s closingStream) CloseSend() error {
	s.closed()
	return s.ClientStream.CloseSend()
}

// TestAResultWaitsForTheNextLeader: a client that does not leave holds a node that stops
// until its time is over. A worker of the SDK has left by then, and no node stores its
// result before the next one leads. It keeps the result until then, and does not warn of a
// stop that it was told about.
func TestAResultWaitsForTheNextLeader(t *testing.T) {
	node.Parallel(t)
	const shards, grace, lease = 2, 18, 60 // the stores get the last sixth of it to close
	c, _ := startSharded(t, shards, withBothStreams(t), func(cfg *node.Settings) { cfg.Shutdown.GracePeriodSeconds = grace })
	leader := gather(c, shards)
	workers, producers := streamsOf(c.Nodes)
	producer := suite.ProducerOn(t, producers...)
	if _, err := producer.Produce(t.Context(), producerclient.CreateRequest{Command: "ARCHIVE", Payload: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	takeOn(t, bareWorker(t, leader.Settings.WorkerStreamAddr), "ARCHIVE")
	var warnings bytes.Buffer
	t.Cleanup(func() { // when the worker has ended
		if warnings.Len() > 0 {
			t.Errorf("the worker warns:\n%s", warnings.String())
		}
	})
	left := make(chan struct{}, 1)
	leaves := func(ctx context.Context, desc *grpc.StreamDesc, conn *grpc.ClientConn, method string, open grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		stream, err := open(ctx, desc, conn, method, opts...)
		return closingStream{stream, func() {
			select {
			case left <- struct{}{}:
			default:
			}
		}}, err
	}
	worker := runWorker(t, workers, lease, func(cfg *workerclient.Config) {
		cfg.Logger = slog.New(slog.NewTextHandler(&warnings, &slog.HandlerOptions{Level: slog.LevelWarn}))
		cfg.DialOptions = []grpc.DialOption{grpc.WithStreamInterceptor(leaves)}
	})
	rendered := worker.takes(producer)

	stopped := make(chan struct{})
	go func() { drain(leader); close(stopped) }()
	select {
	case <-left:
	case <-stopped:
		t.Fatal("the node has stopped, and the worker had not left it before")
	}
	worker.finishes()
	<-stopped
	expectDone(t, gather(c, shards), rendered)
}

// TestAStopEndsInTime although a worker on a stream never ends, a claim waits for longer
// than the grace period, and the others are gone.
func TestAStopEndsInTime(t *testing.T) {
	node.Parallel(t)
	// The stores get the last sixth of it to close, and a busy machine needs more than a second.
	const shards, grace = 2, 18 * time.Second
	for name, others := range map[string]bool{"in a cluster": true, "without a quorum": false} {
		t.Run(name, func(t *testing.T) {
			c, _ := startSharded(t, shards, withBothStreams(t), func(cfg *node.Settings) { cfg.Shutdown.GracePeriodSeconds = int(grace.Seconds()) })
			leader := gather(c, shards)
			producer := suite.ProducerOn(t, leader.Settings.ProducerStreamAddr)
			if _, err := producer.Produce(t.Context(), producerclient.CreateRequest{Command: "RENDER", Payload: []byte(`{}`)}); err != nil {
				t.Fatal(err)
			}
			takeOn(t, bareWorker(t, leader.Settings.WorkerStreamAddr), "RENDER")
			answered := make(chan struct{})
			go func() {
				defer close(answered)
				suite.DoJSON(t, context.Background(), http.MethodPost, leader.URL()+"/v1/codeq/tasks/claim", "dev-token",
					map[string]any{"commands": []string{"NOTHING"}, "leaseSeconds": 60, "waitSeconds": 30}, nil)
			}()
			if !others {
				for _, n := range c.Nodes {
					if n != leader {
						n.Stop()
					}
				}
			}
			began := time.Now()
			drain(leader)
			if took := time.Since(began); took > grace {
				t.Errorf("the node stopped after %s, its grace period is %s", took, grace)
			}
			<-answered
		})
	}
}

// TestAWorkerThatIgnoresDrain, as one with a client of its own can, does not close its
// stream and says nothing while it works. The node waits for its result all the same,
// and ends the stream after that.
func TestAWorkerThatIgnoresDrain(t *testing.T) {
	node.Parallel(t)
	cfg := node.Basic(t.TempDir())
	withBothStreams(t)(cfg)
	server := suite.StartWith(t, cfg)
	stream := bareWorker(t, cfg.WorkerStreamAddr)
	say := func(ev *workerv1.WorkerEvent) {
		t.Helper()
		if err := stream.Send(ev); err != nil {
			t.Fatal(err)
		}
	}
	hear := func(what string, heard func(*workerv1.ServerEvent) bool) {
		t.Helper()
		if ev, err := stream.Recv(); err != nil || !heard(ev) {
			t.Fatalf("the worker got %v, %v; want %s", ev, err, what)
		}
	}
	if _, err := suite.ProducerOn(t, cfg.ProducerStreamAddr).Produce(t.Context(), producerclient.CreateRequest{Command: "RENDER", Payload: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	task := takeOn(t, stream, "RENDER")

	server.Send(syscall.SIGTERM)
	hear("Drain", func(ev *workerv1.ServerEvent) bool { return ev.GetDrain().GetGraceSeconds() > 0 })
	// A stream on which nobody owes anything ends after a second of silence.
	time.Sleep(1500 * time.Millisecond)
	say(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Result{Result: &workerv1.Result{TaskId: task, Status: "COMPLETED"}}})
	hear("the answer to its result", func(ev *workerv1.ServerEvent) bool { return ev.GetResultAck().GetOk() })
	if ev, err := stream.Recv(); status.Code(err) != codes.Unavailable {
		t.Errorf("the worker got %v, %v; want the end of the stream with UNAVAILABLE", ev, err)
	}
	if status := server.Wait(); status != 0 {
		t.Errorf("the server ends with %d\n%s", status, server.Log())
	}
}
