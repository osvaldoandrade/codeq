package dispatch

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/hold"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

// oneAMinute is a bucket that gives burst requests and practically no more
// while a test runs.
func oneAMinute(burst int) node.RateLimitBucket {
	return node.RateLimitBucket{RequestsPerMinute: 1, BurstSize: burst}
}

// expectRateLimited holds an answer to rate_limited for the bucket of scope.
func expectRateLimited(s *suite.Suite, r suite.ApiResult, scope, operation, label string) {
	s.T.Helper()
	s.Expect(r, http.StatusTooManyRequests, "rate_limited", label)
	if wait, _ := r.Body["retryAfterSeconds"].(float64); r.Body["scope"] != scope || r.Body["operation"] != operation || wait < 1 {
		s.T.Fatalf("%s: %s; want the scope %s, the operation %s and the seconds to wait", label, r.Raw, scope, operation)
	}
}

// rateLimitHits reads codeq_rate_limit_hits_total.
func rateLimitHits(s *suite.Suite, scope, operation string) float64 {
	s.T.Helper()
	const hits = "codeq_rate_limit_hits_total"
	return s.Node.Metrics(hits).Total(hits, map[string]string{"scope": scope, "operation": operation})
}

// ratedStream is a worker stream of the test.
type ratedStream struct {
	t      *testing.T
	stream workerv1.WorkerStream_StreamClient
}

func openRatedStream(s *suite.Suite, token string) *ratedStream {
	s.T.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	s.T.Cleanup(cancel)
	stream, err := workerv1.NewWorkerStreamClient(s.WorkerStreams()).Stream(ctx)
	if err != nil {
		s.T.Fatalf("worker stream: %v", err)
	}
	w := &ratedStream{t: s.T, stream: stream}
	w.send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: token}}})
	if ack := w.next().GetHelloAck(); ack == nil {
		s.T.Fatal("the worker stream did not answer Hello")
	}
	return w
}

func (w *ratedStream) send(ev *workerv1.WorkerEvent) {
	w.t.Helper()
	if err := w.stream.Send(ev); err != nil {
		w.t.Fatalf("send: %v", err)
	}
}

func (w *ratedStream) next() *workerv1.ServerEvent {
	w.t.Helper()
	ev, err := w.stream.Recv()
	if err != nil {
		w.t.Fatalf("receive: %v", err)
	}
	return ev
}

// ready sends a Ready for one task of command.
func (w *ratedStream) ready(command string) {
	w.t.Helper()
	w.send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{Commands: []string{command}}}})
}

// task returns the ID of the task that the next event assigns.
func (w *ratedStream) task() string {
	w.t.Helper()
	ev := w.next()
	id := ev.GetTask().GetTask().GetId()
	if id == "" {
		w.t.Fatalf("got %v, want a task", ev)
	}
	return id
}

// TestTheCreatesOfATenantShareOneRateE2E: whatever token they carry, and whether
// they come over HTTP, on the stream or as the run of a schedule. The creates of
// another tenant have a rate of their own.
func TestTheCreatesOfATenantShareOneRateE2E(t *testing.T) {
	t.Parallel()
	const command, sched = "rated-create", "/v1/codeq/admin/schedules/rated"
	s := suite.With(t, func(cfg *node.Settings) { cfg.RateLimit.Producer = oneAMinute(5) })
	first, second := s.ProducerToken("tenant-a"), s.AdminToken("tenant-a")
	task := map[string]any{"command": command, "payload": 1}
	batch := map[string]any{"tasks": []any{task, task, task}}
	s.Expect(s.Call(http.MethodPut, sched, second, map[string]any{"cron": "@yearly", "command": command}), http.StatusCreated, "", "a schedule, which is no create")

	s.Expect(s.Call(http.MethodPut, suite.TopicPath("orders"), second, suite.LimitedPolicy(nil)), http.StatusCreated, "", "a topic, which is no create")
	for _, name := range []string{"billing", "audit"} {
		s.Expect(s.Call(http.MethodPut, suite.SubscriptionPath("orders", name), second, suite.LimitedPolicy(nil)), http.StatusCreated, "", "a subscription, which is no create")
	}
	message := map[string]any{"payload": 1}

	s.CreateTask(first, command)
	if ack := s.StreamCreateTask(second, &producerv1.CreateTask{Seq: 1, Command: command}); !ack.Ok {
		t.Fatalf("a create on the stream: %v", ack)
	}
	s.Expect(s.Call(http.MethodPost, suite.PublishPath("orders"), first, message), http.StatusAccepted, "", "a publish to two subscriptions, which is one request")
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/batch", second, batch), http.StatusOK, "", "a batch, which is one request")
	s.Expect(s.Call(http.MethodPost, sched+"/run", second, nil), http.StatusAccepted, "", "a run of the schedule")

	for label, refused := range map[string]suite.ApiResult{
		"create":                     s.Call(http.MethodPost, "/v1/codeq/tasks", first, task),
		"create with another token":  s.Call(http.MethodPost, "/v1/codeq/tasks", second, task),
		"batch":                      s.Call(http.MethodPost, "/v1/codeq/tasks/batch", first, batch),
		"another run of a schedule":  s.Call(http.MethodPost, sched+"/run", second, nil),
		"run that names no schedule": s.Call(http.MethodPost, "/v1/codeq/admin/schedules/none/run", second, nil),
	} {
		expectRateLimited(s, refused, "producer", "create_task", label)
	}
	expectRateLimited(s, s.Call(http.MethodPost, suite.PublishPath("orders"), first, message), "producer", "publish", "publish")
	if ack := s.StreamCreateTask(first, &producerv1.CreateTask{Seq: 1, Command: command}); ack.Ok || ack.GetRefusal().GetCode() != domain.ErrRateLimited.Code {
		t.Fatalf("a create on the stream over the rate: %v", ack)
	}
	if depth := s.ReadyDepth(second, command); depth != 6 {
		t.Fatalf("%v tasks wait, want the 6 that were created", depth)
	}

	s.CreateTask(s.ProducerToken("tenant-b"), command)
	if ack := s.StreamCreateTask(s.AdminToken("tenant-b"), &producerv1.CreateTask{Seq: 1, Command: command}); !ack.Ok {
		t.Fatalf("a create of another tenant: %v", ack)
	}
}

// TestTheClaimsOfATenantShareOneRateE2E: a claim over HTTP and a Ready take from
// one bucket. When it is empty, the claim is refused and the Ready waits, until
// the worker closes the stream if need be. What a worker does with a task it has
// takes nothing and goes on meanwhile.
func TestTheClaimsOfATenantShareOneRateE2E(t *testing.T) {
	t.Parallel()
	const command = "rated-claim"
	s := suite.With(t, func(cfg *node.Settings) {
		cfg.RateLimit.Worker = oneAMinute(3)
		cfg.RateLimit.Admin = oneAMinute(1)
	})
	for range 5 {
		s.CreateTask(s.ProducerToken("tenant-a"), command)
	}
	first, second := s.WorkerToken("tenant-a", "worker-1"), s.WorkerToken("tenant-a", "worker-2")
	stream := openRatedStream(s, second)
	claim := map[string]any{"commands": []string{command}}
	batch := map[string]any{"commands": []string{command}, "count": 2}

	held := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", first, claim)
	s.Expect(held, http.StatusOK, "", "claim")
	stream.ready(command)
	streamed := stream.task()
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/claim/batch", first, batch), http.StatusOK, "", "a batch claim, which is one request")

	before := rateLimitHits(s, "worker", "claim")
	stream.ready(command)
	wait.Until(t, 10*time.Second, "the Ready to wait for its token", func() bool { return rateLimitHits(s, "worker", "claim") > before })
	expectRateLimited(s, s.Call(http.MethodPost, "/v1/codeq/tasks/claim", second, claim), "worker", "claim", "claim over the rate")
	expectRateLimited(s, s.Call(http.MethodPost, "/v1/codeq/tasks/claim/batch", first, batch), "worker", "claim", "batch claim over the rate")

	id, _ := held.Body["id"].(string)
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/heartbeat", first, map[string]any{}), http.StatusOK, "", "heartbeat")
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/result", first, map[string]any{"status": "COMPLETED", "result": suite.OkResult}), http.StatusOK, "", "result")
	stream.send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Result{Result: &workerv1.Result{TaskId: streamed, Status: "COMPLETED", ResultJson: []byte(`{"ok":true}`)}}})
	if ev := stream.next(); !ev.GetResultAck().GetOk() {
		t.Fatalf("got %v, want the ack of the result", ev)
	}
	// Another tenant has a rate of its own, and there is no task for it.
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/claim", s.WorkerToken("tenant-b", "worker-1"), claim), http.StatusNoContent, "", "a claim of another tenant")

	if err := stream.stream.CloseSend(); err != nil {
		t.Fatal(err)
	}
	if ev, err := stream.stream.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("got %v and %v, want the end of the stream with the Ready that waited", ev, err)
	}
	if depth := s.ReadyDepth(s.AdminToken("tenant-a"), command); depth != 1 {
		t.Fatalf("%v tasks wait, want the one that nobody claimed", depth)
	}

	s.Expect(s.Call(http.MethodPost, "/v1/codeq/admin/tasks/cleanup", s.AdminToken("tenant-a"), map[string]any{}), http.StatusOK, "", "cleanup")
	other := s.ScopedToken("tenant-a", []string{"codeq:dlq:manage"}, nil)
	expectRateLimited(s, s.Call(http.MethodPost, "/v1/codeq/admin/tasks/cleanup", other, map[string]any{}), "admin", "cleanup", "cleanup with another token")
}

// TestEveryReadyOverTheRateGetsItsTaskE2E: workers that want more than the rate
// allows are slowed down, and none of their Readys is lost or refused.
func TestEveryReadyOverTheRateGetsItsTaskE2E(t *testing.T) {
	t.Parallel()
	const command, readys, interval = "rated-ready", 6, 100 * time.Millisecond
	s := suite.With(t, func(cfg *node.Settings) {
		cfg.RateLimit.Worker = node.RateLimitBucket{RequestsPerMinute: 600, BurstSize: 1}
	})
	for range 2 * readys {
		s.CreateTask(s.ProducerToken("tenant-a"), command)
	}
	streams := []*ratedStream{openRatedStream(s, s.WorkerToken("tenant-a", "worker-1")), openRatedStream(s, s.WorkerToken("tenant-a", "worker-2"))}

	start := time.Now()
	for range readys {
		for _, stream := range streams {
			stream.ready(command)
		}
	}
	assigned := map[string]bool{}
	for range readys {
		for _, stream := range streams {
			assigned[stream.task()] = true
		}
	}
	if len(assigned) != 2*readys {
		t.Fatalf("%d tasks for %d Readys", len(assigned), 2*readys)
	}
	if took := time.Since(start); took < (2*readys-1)*interval {
		t.Fatalf("%d Readys got their tasks in %s, which is over the rate", 2*readys, took)
	}
}

// TestAReadyBeyondTheOpenOnesIsRefusedE2E: the Ready is dropped, the metric
// counts it, and the one that is open gets the next task.
func TestAReadyBeyondTheOpenOnesIsRefusedE2E(t *testing.T) {
	t.Parallel()
	const command = "open-ready"
	s := suite.With(t, func(cfg *node.Settings) { cfg.Limits.MaxReadyPerStream = new(int64(1)) })
	before := rateLimitHits(s, "worker", "open_ready")
	stream := openRatedStream(s, s.WorkerToken("tenant-a", "worker-1"))
	stream.ready(command)
	stream.ready(command)
	if e := stream.next().GetReadyRefused(); e.GetRefusal().GetCode() != domain.ErrRateLimited.Code {
		t.Fatalf("a second open Ready: %v", e)
	}
	if got := rateLimitHits(s, "worker", "open_ready") - before; got != 1 {
		t.Fatalf("the metric counts %v refused Readys, want 1", got)
	}
	want := s.CreateTask(s.ProducerToken("tenant-a"), command)
	if got := stream.task(); got != want {
		t.Fatalf("the open Ready got %s, want %s", got, want)
	}
}

// TestAWorkerWithMoreSlotsThanOpenReadysE2E: the server holds one Ready of the
// stream and refuses those of the other slots. The Go client asks again for them,
// so every slot of the worker gets a task.
func TestAWorkerWithMoreSlotsThanOpenReadysE2E(t *testing.T) {
	t.Parallel()
	const command, slots = "crowded-worker", 3
	s := suite.With(t, func(cfg *node.Settings) { cfg.Limits.MaxReadyPerStream = new(int64(1)) })
	worker, err := workerclient.New(workerclient.Config{
		Addr: s.WorkerAddr, Token: s.WorkerToken("tenant-a", "worker-1"), Commands: []string{command},
		Concurrency: slots, Logger: slog.New(slog.NewTextHandler(t.Output(), nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Close()
	before := rateLimitHits(s, "worker", "open_ready")
	var gate hold.Gate
	gate.Close()
	ctx, stop := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	go func() {
		ended <- worker.Run(ctx, func(context.Context, workerclient.Task) workerclient.Result {
			gate.Wait()
			return workerclient.Completed(nil)
		})
	}()

	wait.Until(t, wait.DefaultTimeout, "the Readys of the other slots to be refused", func() bool {
		return rateLimitHits(s, "worker", "open_ready")-before >= slots-1
	})
	for range slots {
		s.CreateTask(s.ProducerToken("tenant-a"), command)
	}
	wait.Until(t, wait.DefaultTimeout, "a task for every slot at once", func() bool { return gate.Waiting() == slots })
	gate.Open()
	stop()
	if err := <-ended; err != nil {
		t.Fatalf("the worker ended with %v", err)
	}
}

// TestAForwardedRequestTakesOneTokenOfTheLeader: a create that a follower sends
// on is counted by the leader, once, so it does not matter which node a client
// talks to.
func TestAForwardedRequestTakesOneTokenOfTheLeader(t *testing.T) {
	t.Parallel()
	const burst = 4
	c := suite.StartTrio(t, suite.TrioOptions{Shards: 1, HTTPPeers: true, Base: func(t *testing.T) *node.Settings {
		t.Helper()
		cfg := suite.OneToken(t)
		cfg.RateLimit.Producer = oneAMinute(burst)
		return cfg
	}})
	leader := c.WaitLeaderOfAll(10 * time.Second)
	followers := c.Others(leader)
	for _, node := range []int{followers[0], followers[0], followers[1], leader} {
		c.Create(node, "dev-token", "GENERATE_MASTER")
	}
	for _, node := range []int{followers[0], followers[1], leader} {
		r := c.Call(node, http.MethodPost, "/v1/codeq/tasks", "dev-token", map[string]any{"command": "GENERATE_MASTER", "payload": 1}, nil)
		c.Expect(r, http.StatusTooManyRequests, "rate_limited", "a create over the rate on "+c.Nodes[node].ID)
		if r.Header.Get("Retry-After") == "" || r.Body["scope"] != "producer" {
			t.Fatalf("the refusal on %s: %v %s; want Retry-After and the scope", c.Nodes[node].ID, r.Header, r.Raw)
		}
	}
	// A follower has counted nothing of what it only sent on. The next leader
	// serves the tenant at its full rate.
	c.Nodes[leader].Close()
	next := c.WaitLeaderOfAll(20 * time.Second)
	created := 0
	for c.Call(next, http.MethodPost, "/v1/codeq/tasks", "dev-token", map[string]any{"command": "GENERATE_MASTER", "payload": 1}, nil).Status == http.StatusAccepted {
		created++
	}
	if created != burst {
		t.Errorf("%s has taken %d tasks of the tenant, want %d", c.Nodes[next].ID, created, burst)
	}
}
