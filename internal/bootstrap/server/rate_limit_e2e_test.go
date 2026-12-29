package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	"github.com/osvaldoandrade/codeq/internal/testutil/hold"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

// oneAMinute is a bucket that gives burst requests and practically no more
// while a test runs.
func oneAMinute(burst int) config.RateLimitBucketConfig {
	return config.RateLimitBucketConfig{RequestsPerMinute: 1, BurstSize: burst}
}

// expectRateLimited holds an answer to rate_limited for the bucket of scope.
func (s *bindingSuite) expectRateLimited(r apiResult, scope, operation, label string) {
	s.t.Helper()
	s.expect(r, http.StatusTooManyRequests, "rate_limited", label)
	if wait, _ := r.body["retryAfterSeconds"].(float64); r.body["scope"] != scope || r.body["operation"] != operation || wait < 1 {
		s.t.Fatalf("%s: %s; want the scope %s, the operation %s and the seconds to wait", label, r.raw, scope, operation)
	}
}

// rateLimitHits reads codeq_rate_limit_hits_total. The counter is one per
// process, so a test that reads it does not run in parallel with others.
func rateLimitHits(t *testing.T, scope, operation string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	for _, family := range families {
		if family.GetName() != "codeq_rate_limit_hits_total" {
			continue
		}
		for _, m := range family.GetMetric() {
			if labelValue(m.GetLabel(), "scope") == scope && labelValue(m.GetLabel(), "operation") == operation {
				return m.GetCounter().GetValue()
			}
		}
	}
	return 0
}

// ratedStream is a worker stream of the test.
type ratedStream struct {
	t      *testing.T
	stream workerv1.WorkerStream_StreamClient
}

func (s *bindingSuite) ratedStream(token string) *ratedStream {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	s.t.Cleanup(cancel)
	stream, err := workerv1.NewWorkerStreamClient(s.workerStreams()).Stream(ctx)
	if err != nil {
		s.t.Fatalf("worker stream: %v", err)
	}
	w := &ratedStream{t: s.t, stream: stream}
	w.send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: token}}})
	if ack := w.next().GetHelloAck(); ack == nil {
		s.t.Fatal("the worker stream did not answer Hello")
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
	const command, sched = "rated-create", pathAdmin + "/schedules/rated"
	s := newBindingSuiteWith(t, func(cfg *config.Config) { cfg.RateLimit.Producer = oneAMinute(5) })
	first, second := s.producerToken(isoTenantA), s.adminToken(isoTenantA)
	task := map[string]any{keyCommand: command, keyPayload: 1}
	batch := map[string]any{keyTasks: []any{task, task, task}}
	s.expect(s.call(http.MethodPut, sched, second, map[string]any{"cron": "@yearly", keyCommand: command}), http.StatusCreated, "", "a schedule, which is no create")

	s.expect(s.call(http.MethodPut, topicPath(fanTopic), second, limitedPolicy(nil)), http.StatusCreated, "", "a topic, which is no create")
	for _, name := range []string{fanBilling, fanAudit} {
		s.expect(s.call(http.MethodPut, subscriptionPath(fanTopic, name), second, limitedPolicy(nil)), http.StatusCreated, "", "a subscription, which is no create")
	}
	message := map[string]any{keyPayload: 1}

	s.createTask(first, command)
	if ack := s.streamCreateTask(second, &producerv1.CreateTask{Seq: 1, Command: command}); !ack.Ok {
		t.Fatalf("a create on the stream: %v", ack)
	}
	s.expect(s.call(http.MethodPost, publishPath(fanTopic), first, message), http.StatusAccepted, "", "a publish to two subscriptions, which is one request")
	s.expect(s.call(http.MethodPost, pathTasksBatch, second, batch), http.StatusOK, "", "a batch, which is one request")
	s.expect(s.call(http.MethodPost, sched+"/run", second, nil), http.StatusAccepted, "", "a run of the schedule")

	for label, refused := range map[string]apiResult{
		"create":                     s.call(http.MethodPost, pathTasks, first, task),
		"create with another token":  s.call(http.MethodPost, pathTasks, second, task),
		"batch":                      s.call(http.MethodPost, pathTasksBatch, first, batch),
		"another run of a schedule":  s.call(http.MethodPost, sched+"/run", second, nil),
		"run that names no schedule": s.call(http.MethodPost, pathAdmin+"/schedules/none/run", second, nil),
	} {
		s.expectRateLimited(refused, "producer", "create_task", label)
	}
	s.expectRateLimited(s.call(http.MethodPost, publishPath(fanTopic), first, message), "producer", "publish", "publish")
	if ack := s.streamCreateTask(first, &producerv1.CreateTask{Seq: 1, Command: command}); ack.Ok || ack.GetRefusal().GetCode() != domain.ErrRateLimited.Code {
		t.Fatalf("a create on the stream over the rate: %v", ack)
	}
	if depth := s.readyDepth(second, command); depth != 6 {
		t.Fatalf("%v tasks wait, want the 6 that were created", depth)
	}

	s.createTask(s.producerToken(isoTenantB), command)
	if ack := s.streamCreateTask(s.adminToken(isoTenantB), &producerv1.CreateTask{Seq: 1, Command: command}); !ack.Ok {
		t.Fatalf("a create of another tenant: %v", ack)
	}
}

// TestTheClaimsOfATenantShareOneRateE2E: a claim over HTTP and a Ready take from
// one bucket. When it is empty, the claim is refused and the Ready waits, until
// the worker closes the stream if need be. What a worker does with a task it has
// takes nothing and goes on meanwhile.
func TestTheClaimsOfATenantShareOneRateE2E(t *testing.T) {
	const command = "rated-claim"
	s := newBindingSuiteWith(t, func(cfg *config.Config) {
		cfg.RateLimit.Worker = oneAMinute(3)
		cfg.RateLimit.Admin = oneAMinute(1)
	})
	for range 5 {
		s.createTask(s.producerToken(isoTenantA), command)
	}
	first, second := s.workerToken(isoTenantA, "worker-1"), s.workerToken(isoTenantA, "worker-2")
	stream := s.ratedStream(second)
	claim := map[string]any{keyCommands: []string{command}}
	batch := map[string]any{keyCommands: []string{command}, "count": 2}

	held := s.call(http.MethodPost, pathClaim, first, claim)
	s.expect(held, http.StatusOK, "", "claim")
	stream.ready(command)
	streamed := stream.task()
	s.expect(s.call(http.MethodPost, pathClaim+"/batch", first, batch), http.StatusOK, "", "a batch claim, which is one request")

	before := rateLimitHits(t, "worker", "claim")
	stream.ready(command)
	wait.Until(t, 10*time.Second, "the Ready to wait for its token", func() bool { return rateLimitHits(t, "worker", "claim") > before })
	s.expectRateLimited(s.call(http.MethodPost, pathClaim, second, claim), "worker", "claim", "claim over the rate")
	s.expectRateLimited(s.call(http.MethodPost, pathClaim+"/batch", first, batch), "worker", "claim", "batch claim over the rate")

	id, _ := held.body[keyID].(string)
	s.expect(s.call(http.MethodPost, pathTasks+"/"+id+"/heartbeat", first, map[string]any{}), http.StatusOK, "", "heartbeat")
	s.expect(s.call(http.MethodPost, pathTasks+"/"+id+"/result", first, map[string]any{keyStatus: statusCompleted, keyResult: okResult}), http.StatusOK, "", "result")
	stream.send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Result{Result: &workerv1.Result{TaskId: streamed, Status: statusCompleted, ResultJson: []byte(`{"ok":true}`)}}})
	if ev := stream.next(); !ev.GetResultAck().GetOk() {
		t.Fatalf("got %v, want the ack of the result", ev)
	}
	// Another tenant has a rate of its own, and there is no task for it.
	s.expect(s.call(http.MethodPost, pathClaim, s.workerToken(isoTenantB, "worker-1"), claim), http.StatusNoContent, "", "a claim of another tenant")

	if err := stream.stream.CloseSend(); err != nil {
		t.Fatal(err)
	}
	if ev, err := stream.stream.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("got %v and %v, want the end of the stream with the Ready that waited", ev, err)
	}
	if depth := s.readyDepth(s.adminToken(isoTenantA), command); depth != 1 {
		t.Fatalf("%v tasks wait, want the one that nobody claimed", depth)
	}

	s.expect(s.call(http.MethodPost, pathCleanup, s.adminToken(isoTenantA), map[string]any{}), http.StatusOK, "", "cleanup")
	other := s.scopedToken(isoTenantA, []string{"codeq:dlq:manage"}, nil)
	s.expectRateLimited(s.call(http.MethodPost, pathCleanup, other, map[string]any{}), "admin", "cleanup", "cleanup with another token")
}

// TestEveryReadyOverTheRateGetsItsTaskE2E: workers that want more than the rate
// allows are slowed down, and none of their Readys is lost or refused.
func TestEveryReadyOverTheRateGetsItsTaskE2E(t *testing.T) {
	const command, readys, interval = "rated-ready", 6, 100 * time.Millisecond
	s := newBindingSuiteWith(t, func(cfg *config.Config) {
		cfg.RateLimit.Worker = config.RateLimitBucketConfig{RequestsPerMinute: 600, BurstSize: 1}
	})
	for range 2 * readys {
		s.createTask(s.producerToken(isoTenantA), command)
	}
	streams := []*ratedStream{s.ratedStream(s.workerToken(isoTenantA, "worker-1")), s.ratedStream(s.workerToken(isoTenantA, "worker-2"))}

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
	const command = "open-ready"
	s := newBindingSuiteWith(t, func(cfg *config.Config) { cfg.Limits.MaxReadyPerStream = new(int64(1)) })
	before := rateLimitHits(t, "worker", "open_ready")
	stream := s.ratedStream(s.workerToken(isoTenantA, "worker-1"))
	stream.ready(command)
	stream.ready(command)
	if e := stream.next().GetReadyRefused(); e.GetRefusal().GetCode() != domain.ErrRateLimited.Code {
		t.Fatalf("a second open Ready: %v", e)
	}
	if got := rateLimitHits(t, "worker", "open_ready") - before; got != 1 {
		t.Fatalf("the metric counts %v refused Readys, want 1", got)
	}
	want := s.createTask(s.producerToken(isoTenantA), command)
	if got := stream.task(); got != want {
		t.Fatalf("the open Ready got %s, want %s", got, want)
	}
}

// TestAWorkerWithMoreSlotsThanOpenReadysE2E: the server holds one Ready of the
// stream and refuses those of the other slots. The Go client asks again for them,
// so every slot of the worker gets a task.
func TestAWorkerWithMoreSlotsThanOpenReadysE2E(t *testing.T) {
	const command, slots = "crowded-worker", 3
	s := newBindingSuiteWith(t, func(cfg *config.Config) { cfg.Limits.MaxReadyPerStream = new(int64(1)) })
	worker, err := workerclient.New(workerclient.Config{
		Addr: s.workerAddr, Token: s.workerToken(isoTenantA, "worker-1"), Commands: []string{command},
		Concurrency: slots, Logger: slog.New(slog.NewTextHandler(t.Output(), nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Close()
	before := rateLimitHits(t, "worker", "open_ready")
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
		return rateLimitHits(t, "worker", "open_ready")-before >= slots-1
	})
	for range slots {
		s.createTask(s.producerToken(isoTenantA), command)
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
	const burst = 4
	c := startForwardCluster(t, fwdOptions{shards: 1, httpPeers: true, base: func(t *testing.T) *config.Config {
		t.Helper()
		cfg := staticForwardConfig(t)
		cfg.RateLimit.Producer = oneAMinute(burst)
		return cfg
	}})
	leader := c.waitLeaderOfAll(10 * time.Second)
	followers := c.others(leader)
	for _, node := range []int{followers[0], followers[0], followers[1], leader} {
		c.create(node, fwdToken, fwdCommand)
	}
	for _, node := range []int{followers[0], followers[1], leader} {
		r := c.call(node, http.MethodPost, pathTasks, fwdToken, map[string]any{keyCommand: fwdCommand, keyPayload: 1}, nil)
		c.expect(r, http.StatusTooManyRequests, "rate_limited", "a create over the rate on "+c.nodes[node].id)
		if r.header.Get(fwdRetryAfter) == "" || r.body["scope"] != "producer" {
			t.Fatalf("the refusal on %s: %v %s; want Retry-After and the scope", c.nodes[node].id, r.header, r.raw)
		}
	}
	// A follower has counted nothing of what it only sent on. The next leader
	// serves the tenant at its full rate.
	left := func(node int) (tokens int) {
		for c.nodes[node].app.RateLimits.Take(context.Background(), ratelimit.CreateTask, "dev-tenant") == nil {
			tokens++
		}
		return tokens
	}
	for node, want := range map[int]int{leader: 0, followers[0]: burst, followers[1]: burst} {
		if got := left(node); got != want {
			t.Errorf("%s has %d tokens left for the tenant, want %d", c.nodes[node].id, got, want)
		}
	}
}
