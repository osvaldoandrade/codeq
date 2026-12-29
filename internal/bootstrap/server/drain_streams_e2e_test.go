package server

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/api/producerpb"
	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/producerclient"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

// withBothStreams serves workers and producers over gRPC on every node.
func withBothStreams(t *testing.T) func(*config.Config) {
	t.Helper()
	return func(cfg *config.Config) { cfg.WorkerStreamAddr, cfg.ProducerStreamAddr = freeAddr(t), freeAddr(t) }
}

// streamsOf returns the addresses of the worker streams and of the producer streams of some
// nodes.
func streamsOf(nodes []*versionNode) (workers, producers []string) {
	for _, n := range nodes {
		workers, producers = append(workers, n.app.Config.WorkerStreamAddr), append(producers, n.app.Config.ProducerStreamAddr)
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
		Addr: strings.Join(streams, ","), Token: fwdToken, Commands: []string{"RENDER"}, LeaseSeconds: leaseSeconds,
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
	case <-time.After(wait.DefaultTimeout):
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
func expectDone(t *testing.T, on *versionNode, id string) {
	t.Helper()
	var task domain.Task
	code, body := doJSON(t, t.Context(), http.MethodGet, on.server.URL+pathTasks+"/"+id, fwdToken, nil, &task)
	if code != http.StatusOK || task.Status != domain.StatusCompleted || task.Attempts != 1 {
		t.Errorf("%s answers %d %s; want task %s completed after one delivery", on.id, code, body, id)
	}
}

// keepCreating creates tasks for ARCHIVE, one after the other, until expectAll is called.
// That one checks that a node has each of them once. None may fail. created counts them.
func keepCreating(t *testing.T, producer *producerclient.Client) (created *atomic.Int64, expectAll func(on *versionNode)) {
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
	return created, func(on *versionNode) {
		t.Helper()
		close(enough)
		<-ended
		var queue domain.QueueStats
		code, body := doJSON(t, t.Context(), http.MethodGet, on.server.URL+"/v1/codeq/admin/queues/ARCHIVE", fwdToken, nil, &queue)
		if code != http.StatusOK || queue.Ready != created.Load() {
			t.Errorf("%s answers %d %s; want the %d tasks that were created", on.id, code, body, created.Load())
		}
	}
}

// oldWorker opens a worker stream by its name from before v0.9.0. A client of that time
// does not know Drain, or ends with it. A node that does not lead serves it as well.
func oldWorker(t *testing.T, addr string) workerpb.WorkerStream_StreamClient {
	t.Helper()
	wait.Listening(t, addr)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	stream, err := workerpb.NewWorkerStreamClient(workerPort(ctx, t, addr, insecure.NewCredentials()).conn).Stream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	hello := &workerpb.WorkerEvent{Event: &workerpb.WorkerEvent_Hello{Hello: &workerpb.Hello{Token: fwdToken}}}
	if ack := answerTo(t, stream, hello); ack.GetHelloAck() == nil {
		t.Fatalf("Hello is answered with %v", ack)
	}
	return stream
}

// takeOn has a worker stream take a task that waits, and returns its ID.
func takeOn(t *testing.T, stream workerpb.WorkerStream_StreamClient, command string) (id string) {
	t.Helper()
	ready := &workerpb.WorkerEvent{Event: &workerpb.WorkerEvent_Ready{Ready: &workerpb.Ready{Commands: []string{command}, Count: 1}}}
	got := answerTo(t, stream, ready)
	if id = got.GetTask().GetTask().GetId(); id == "" {
		t.Fatalf("a Ready is answered with %v, want a task", got)
	}
	return id
}

// clientsOnStreams puts a worker and a producer on the streams of a node, by their names
// from before v0.9.0. The function it returns waits until the node has told both to leave.
func clientsOnStreams(t *testing.T, n *versionNode) (awaitDrain func()) {
	t.Helper()
	worker, addr := oldWorker(t, n.app.Config.WorkerStreamAddr), n.app.Config.ProducerStreamAddr
	wait.Listening(t, addr)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	producer, err := producerpb.NewProducerStreamClient(producerPort(ctx, t, addr, insecure.NewCredentials()).conn).Stream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	hello := &producerpb.ProducerEvent{Event: &producerpb.ProducerEvent_Hello{Hello: &producerpb.Hello{Token: fwdToken}}}
	if ack := answerTo(t, producer, hello); ack.GetHelloAck() == nil {
		t.Fatalf("Hello is answered with %v", ack)
	}
	return func() {
		t.Helper()
		if ev := heardOn(t, worker); ev.GetDrain() == nil {
			t.Errorf("the worker is told %v, want a Drain", ev)
		}
		if ev := heardOn(t, producer); ev.GetDrain() == nil {
			t.Errorf("the producer is told %v, want a Drain", ev)
		}
	}
}

// TestTheStreamsOfANodeThatStops end without a loss. What a worker reports on its stream
// only a leader can store, so the node keeps its shards for a worker whose lease is too
// short to wait for the next leader. No other node takes a create on a stream until then, so
// this one goes on taking them. All clients go on at the next leader, and no create fails.
func TestTheStreamsOfANodeThatStops(t *testing.T) {
	const shards, lease = 2, 2
	c, _ := startSharded(t, shards, withBothStreams(t))
	leader := c.gather(shards)
	leader.app.drain.balancer = 0
	workers, producers := streamsOf(c.nodes)
	producer, worker := producerOn(t, producers...), runWorker(t, workers, lease)
	rendered := worker.takes(producer)
	created, expectCreated := keepCreating(t, producer)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	balancer := workerPort(ctx, t, leader.app.Config.WorkerStreamAddr, insecure.NewCredentials())
	health := balancer.watch(balancer.v1)
	balancer.told(health, serving)

	stopped := make(chan struct{})
	go func() { c.drain(leader); close(stopped) }()
	balancer.told(health, notServing) // long before the node has stopped
	told, leave := leader.app.drain.workers.notice.Join()
	leave()
	<-told.Given()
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
	if took := time.Since(finished); took > 10*time.Second {
		t.Errorf("the node stopped %s after its last worker had left", took)
	}
	heir := c.gather(shards)
	expectDone(t, heir, rendered)
	next := worker.takes(producer)
	worker.finishes()
	expectDone(t, heir, next)
	expectCreated(heir)
}

// TestAWorkerWhoseLeaseLastsLeavesANodeThatStops at once: nobody waits for its handler,
// which can take long, and the next leader stores the result.
func TestAWorkerWhoseLeaseLastsLeavesANodeThatStops(t *testing.T) {
	const shards, lease = 2, 120
	c, _ := startSharded(t, shards, withBothStreams(t))
	leader := c.gather(shards)
	leader.app.drain.balancer = 0
	workers, producers := streamsOf(c.nodes)
	producer, worker := producerOn(t, producers...), runWorker(t, workers, lease)
	rendered := worker.takes(producer)

	began := time.Now()
	c.drain(leader)
	if took := time.Since(began); took > 10*time.Second {
		t.Errorf("the node stopped after %s, although no client needed it any more", took)
	}
	worker.finishes()
	heir := c.gather(shards)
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

// TestAResultWaitsForTheNextLeader: a client from before v0.8.0 holds a node that stops
// until its time is over. A worker of the SDK has left by then, and no node stores its
// result before the next one leads. It keeps the result until then, and does not warn of a
// stop that it was told about.
func TestAResultWaitsForTheNextLeader(t *testing.T) {
	const shards, grace, lease = 2, 10, 60
	c, _ := startSharded(t, shards, withBothStreams(t), func(cfg *config.Config) { cfg.Shutdown.GracePeriodSeconds = grace })
	leader := c.gather(shards)
	leader.app.drain.balancer = 0
	workers, producers := streamsOf(c.nodes)
	producer := producerOn(t, producers...)
	if _, err := producer.Produce(t.Context(), producerclient.CreateRequest{Command: "ARCHIVE", Payload: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	takeOn(t, oldWorker(t, leader.app.Config.WorkerStreamAddr), "ARCHIVE")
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
	go func() { c.drain(leader); close(stopped) }()
	select {
	case <-left:
	case <-stopped:
		t.Fatal("the node has stopped, and the worker had not left it before")
	}
	worker.finishes()
	<-stopped
	expectDone(t, c.gather(shards), rendered)
}

// TestAStopEndsInTime although a worker on a stream never ends, a claim waits for longer
// than the grace period, and the others are gone.
func TestAStopEndsInTime(t *testing.T) {
	const shards, grace = 2, 6 * time.Second
	for name, others := range map[string]bool{"in a cluster": true, "without a quorum": false} {
		t.Run(name, func(t *testing.T) {
			c, _ := startSharded(t, shards, withBothStreams(t), func(cfg *config.Config) { cfg.Shutdown.GracePeriodSeconds = int(grace.Seconds()) })
			leader := c.gather(shards)
			producer := producerOn(t, leader.app.Config.ProducerStreamAddr)
			if _, err := producer.Produce(t.Context(), producerclient.CreateRequest{Command: "RENDER", Payload: []byte(`{}`)}); err != nil {
				t.Fatal(err)
			}
			takeOn(t, oldWorker(t, leader.app.Config.WorkerStreamAddr), "RENDER")
			answered := make(chan struct{})
			go func() {
				defer close(answered)
				doJSON(t, context.Background(), http.MethodPost, leader.server.URL+pathClaim, fwdToken,
					map[string]any{keyCommands: []string{"NOTHING"}, fwdLease: 60, "waitSeconds": 30}, nil)
			}()
			if !others {
				for _, n := range c.nodes {
					if n != leader {
						n.stop()
					}
				}
			}
			began := time.Now()
			c.drain(leader)
			if took := time.Since(began); took > grace {
				t.Errorf("the node stopped after %s, its grace period is %s", took, grace)
			}
			<-answered
		})
	}
}

// TestAWorkerThatDoesNotKnowDrain, as one with a client from before v0.8.0, does not close
// its stream and says nothing while it works. The node waits for its result all the same,
// and ends the stream after that.
func TestAWorkerThatDoesNotKnowDrain(t *testing.T) {
	t.Parallel()
	cfg := newTopicPebbleConfig(t, t.TempDir())
	withBothStreams(t)(cfg)
	app, err := NewApplication(cfg)
	if err != nil {
		t.Fatal(err)
	}
	stream := oldWorker(t, cfg.WorkerStreamAddr)
	say := func(ev *workerpb.WorkerEvent) {
		t.Helper()
		if err := stream.Send(ev); err != nil {
			t.Fatal(err)
		}
	}
	hear := func(what string, heard func(*workerpb.ServerEvent) bool) {
		t.Helper()
		if ev, err := stream.Recv(); err != nil || !heard(ev) {
			t.Fatalf("the worker got %v, %v; want %s", ev, err, what)
		}
	}
	if _, err := producerOn(t, cfg.ProducerStreamAddr).Produce(t.Context(), producerclient.CreateRequest{Command: "RENDER", Payload: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	task := takeOn(t, stream, "RENDER")

	stopped := make(chan error, 1)
	go func() { stopped <- app.Drain(context.Background(), &http.Server{}, "a test") }()
	hear("Drain", func(ev *workerpb.ServerEvent) bool { return ev.GetDrain().GetGraceSeconds() > 0 })
	// A stream on which nobody owes anything ends after a second of silence.
	time.Sleep(1500 * time.Millisecond)
	say(&workerpb.WorkerEvent{Event: &workerpb.WorkerEvent_Result{Result: &workerpb.Result{TaskId: task, Status: "COMPLETED"}}})
	hear("the answer to its result", func(ev *workerpb.ServerEvent) bool { return ev.GetResultAck().GetOk() })
	if ev, err := stream.Recv(); status.Code(err) != codes.Unavailable {
		t.Errorf("the worker got %v, %v; want the end of the stream with UNAVAILABLE", ev, err)
	}
	if err := <-stopped; err != nil {
		t.Error(err)
	}
}
