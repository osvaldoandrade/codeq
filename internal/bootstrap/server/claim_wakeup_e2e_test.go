package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// A claim that found nothing waits for a task instead of polling for one
// (issue #764). These tests drive it over HTTP and the worker stream.

const (
	keyWaitSeconds = "waitSeconds"
	keyCount       = "count"
	wakeupTimeout  = 20 * time.Second
	// wakeupFallback is the claimFallback of the storage adapter: how often a
	// waiting claim looks again although nothing happened.
	wakeupFallback = 5 * time.Second
)

// wakeupServer is one server with one keep-alive HTTP client.
type wakeupServer struct {
	url        string
	client     *http.Client
	streamAddr string
	// stop ends the server before the test does.
	stop func()
}

func startWakeupServer(t *testing.T, shards int) *wakeupServer {
	t.Helper()
	return startWakeupServerAt(t, t.TempDir(), shards)
}

// startWakeupServerAt starts the server over the data directory dir, after
// prepare has seen its configuration.
func startWakeupServerAt(t *testing.T, dir string, shards int, prepare ...func(*config.Config)) *wakeupServer {
	t.Helper()
	cfg := staticForwardConfig(t)
	cfg.PersistenceProvider = topicTestStorageProvider
	cfg.PersistenceConfig, _ = json.Marshal(map[string]any{topicPersistencePathKey: dir, fwdNumShards: shards})
	cfg.WorkerStreamAddr = "127.0.0.1:" + pickThreeFreePorts(t)[0]
	for _, fn := range prepare {
		fn(cfg)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	app, err := NewApplication(cfg)
	if err != nil {
		t.Fatalf("NewApplication: %v", err)
	}
	SetupMappings(app)
	srv := httptest.NewServer(openapi.Check(t, app.Engine))
	stop := sync.OnceFunc(func() {
		srv.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = app.TracingShutdown(ctx)
	})
	t.Cleanup(stop)
	wait.Listening(t, cfg.WorkerStreamAddr)
	return &wakeupServer{url: srv.URL, client: srv.Client(), streamAddr: cfg.WorkerStreamAddr, stop: stop}
}

// call sends one request. It is safe to call from any goroutine.
func (s *wakeupServer) call(t *testing.T, method, path string, body map[string]any) apiResult {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(method, s.url+path, bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+fwdToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		t.Errorf("%s %s: %v", method, path, err)
		return apiResult{}
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ = io.ReadAll(resp.Body)
	out := apiResult{status: resp.StatusCode, raw: string(raw)}
	_ = json.Unmarshal(raw, &out.body)
	return out
}

// post reports the status and the "id" of the answer. It is safe to call from
// any goroutine.
func (s *wakeupServer) post(t *testing.T, path string, body map[string]any) (int, string) {
	t.Helper()
	r := s.call(t, http.MethodPost, path, body)
	id, _ := r.body[keyID].(string)
	return r.status, id
}

func (s *wakeupServer) create(t *testing.T, fields map[string]any) string {
	t.Helper()
	body := map[string]any{keyCommand: fwdCommand, keyPayload: map[string]any{"k": "v"}}
	for k, v := range fields {
		body[k] = v
	}
	status, id := s.post(t, pathTasks, body)
	if status != http.StatusAccepted || id == "" {
		t.Fatalf("create: status %d", status)
	}
	return id
}

// delivery is a task a worker received, and when.
type delivery struct {
	status int
	id     string
	at     time.Time
}

// longPoll claims in the background, for fwdCommand unless commands are named,
// and returns once the claim is waiting.
func (s *wakeupServer) longPoll(t *testing.T, seconds int, commands ...string) <-chan delivery {
	t.Helper()
	if len(commands) == 0 {
		commands = []string{fwdCommand}
	}
	before := claimAttempts(t)
	got := make(chan delivery, 1)
	go func() {
		status, id := s.post(t, pathClaim, map[string]any{keyCommands: commands, fwdLease: 60, keyWaitSeconds: seconds})
		got <- delivery{status, id, time.Now()}
	}()
	waitForIdleClaims(t, before, 1)
	return got
}

// claimAttempts reads codeq_claim_attempts_total over all outcomes.
func claimAttempts(t *testing.T) float64 {
	t.Helper()
	return counterTotal(t, "codeq_claim_attempts_total")
}

// counterTotal sums a counter over all its series. A counter is one per
// process, so a test that reads it does not run in parallel with others.
func counterTotal(t *testing.T, name string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	total := 0.0
	for _, family := range families {
		if family.GetName() == name {
			for _, m := range family.GetMetric() {
				total += m.GetCounter().GetValue()
			}
		}
	}
	return total
}

// waitForIdleClaims waits until n claims that found nothing wait for a task.
// Each has looked twice by then: before it opened its waiter and after.
func waitForIdleClaims(t *testing.T, before float64, n int) {
	t.Helper()
	wait.Until(t, wakeupTimeout, "the claims to wait", func() bool { return claimAttempts(t)-before >= float64(2*n) })
}

func TestIdleLongPollGetsATaskAtOnce(t *testing.T) {
	for name, shards := range map[string]int{"one shard": 1, "four shards": 4} {
		t.Run(name, func(t *testing.T) {
			s := startWakeupServer(t, shards)
			const rounds = 9
			took := make([]time.Duration, 0, rounds)
			for round := range rounds {
				got := s.longPoll(t, 20)
				if round == 0 {
					time.Sleep(2 * time.Second) // idle for a while, not only for a moment
				}
				start := time.Now()
				id := s.create(t, nil)
				d := <-got
				if d.status != http.StatusOK || d.id != id {
					t.Fatalf("claim: status %d id %q, want %s", d.status, d.id, id)
				}
				took = append(took, d.at.Sub(start))
				if status, _ := s.post(t, pathTasks+"/"+id+"/result", map[string]any{keyStatus: statusCompleted, keyResult: okResult}); status != http.StatusOK {
					t.Fatalf("result: status %d", status)
				}
			}
			// The median, so that one slow round on a busy machine does not
			// fail the test. A claim that nothing wakes looks again after
			// wakeupFallback, and a round takes that long then. Half of it is the
			// bound of the other tests of a wake-up, and no runner is that slow in
			// five of nine rounds. That a claim is woken, and not only found by its
			// next look, is in the tests of the store, whose fallback never comes.
			slices.Sort(took)
			if median := took[rounds/2]; median > wakeupFallback/2 {
				t.Fatalf("median from create to delivery %s, all: %v", median, took)
			}
		})
	}
}

func TestLongPollGetsADelayedTaskWhenItIsDue(t *testing.T) {
	s := startWakeupServer(t, 1)
	got := s.longPoll(t, 20)
	due := time.Now().Add(2 * time.Second)
	id := s.create(t, map[string]any{fwdDelay: 2})
	d := <-got
	if d.status != http.StatusOK || d.id != id {
		t.Fatalf("claim: status %d id %q, want %s", d.status, d.id, id)
	}
	// Delayed tasks are due by the second, so up to one second early.
	if late := d.at.Sub(due); late > time.Second || late < -time.Second {
		t.Fatalf("delivered %s after its due time", late)
	}
}

// TestAWaitingBatchClaimTakesWhatIsThere: a batch claim waits for a first task and
// takes what else is there. It does not wait for as many as it may have.
func TestAWaitingBatchClaimTakesWhatIsThere(t *testing.T) {
	const patience = 20 // seconds
	s := startWakeupServer(t, 1)
	claim := func(seconds int) (status int, ids []string) {
		r := s.call(t, http.MethodPost, pathClaim+"/batch", map[string]any{keyCommands: []string{fwdCommand}, fwdLease: 60, keyCount: 3, keyWaitSeconds: seconds})
		tasks, _ := r.body[keyTasks].([]any)
		for _, task := range tasks {
			id, _ := task.(map[string]any)[keyID].(string)
			ids = append(ids, id)
		}
		return r.status, ids
	}
	expect := func(what string, status int, ids, want []string, took time.Duration) {
		t.Helper()
		if status != http.StatusOK || !slices.Equal(ids, want) || took >= patience*time.Second {
			t.Fatalf("%s: status %d with %v after %s, want %v without waiting for more", what, status, ids, took, want)
		}
	}

	type answer struct {
		status int
		ids    []string
	}
	before, got := claimAttempts(t), make(chan answer, 1)
	go func() {
		status, ids := claim(patience)
		got <- answer{status, ids}
	}()
	waitForIdleClaims(t, before, 1)
	start := time.Now()
	id := s.create(t, nil)
	first := <-got
	expect("a claim that waited", first.status, first.ids, []string{id}, time.Since(start))

	ready := []string{s.create(t, nil), s.create(t, nil)}
	start = time.Now()
	status, ids := claim(patience)
	expect("a claim of two ready tasks", status, ids, ready, time.Since(start))

	start = time.Now()
	if status, ids := claim(1); status != http.StatusNoContent || time.Since(start) < time.Second {
		t.Fatalf("a claim of nothing: status %d with %v after %s, want %d after a second", status, ids, time.Since(start), http.StatusNoContent)
	}
}

// ---------------- worker stream ----------------

type wakeupStream struct {
	workerv1.WorkerStream_StreamClient
	// events receives what the server sends. It is closed with the stream.
	events chan *workerv1.ServerEvent
}

func (s *wakeupServer) openStream(t *testing.T) *wakeupStream {
	t.Helper()
	conn, err := grpc.NewClient(s.streamAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		_ = conn.Close()
	})
	client, err := workerv1.NewWorkerStreamClient(conn).Stream(ctx)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	stream := &wakeupStream{WorkerStream_StreamClient: client, events: make(chan *workerv1.ServerEvent, 16)}
	go func() {
		defer close(stream.events)
		for {
			ev, err := client.Recv()
			if err != nil {
				return
			}
			stream.events <- ev
		}
	}()
	stream.send(t, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: fwdToken}}})
	if ev := stream.next(t, wakeupTimeout); ev.GetHelloAck() == nil {
		t.Fatalf("hello answered with %v", ev)
	}
	return stream
}

func (s *wakeupStream) send(t *testing.T, ev *workerv1.WorkerEvent) {
	t.Helper()
	if err := s.Send(ev); err != nil {
		t.Fatalf("send: %v", err)
	}
}

func (s *wakeupStream) ready(t *testing.T, count int32) {
	t.Helper()
	s.readyFor(t, count, fwdCommand)
}

func (s *wakeupStream) readyFor(t *testing.T, count int32, commands ...string) {
	t.Helper()
	s.send(t, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{
		Ready: &workerv1.Ready{Commands: commands, LeaseSeconds: 60, Count: count},
	}})
}

func (s *wakeupStream) next(t *testing.T, timeout time.Duration) *workerv1.ServerEvent {
	t.Helper()
	select {
	case ev, open := <-s.events:
		if !open {
			t.Fatal("the stream ended")
		}
		return ev
	case <-time.After(timeout):
		t.Fatalf("no event within %s", timeout)
	}
	return nil
}

// A Ready is held until there is a task. The server used to drop it without a
// word after 30 seconds.
func TestReadyIdleForOverAMinuteGetsATask(t *testing.T) {
	if testing.Short() {
		t.Skip("idles for 65 seconds; run without -short")
	}
	if idlesInOwnProcess(t) {
		return
	}
	s := startWakeupServer(t, 1)
	single, batch := s.openStream(t), s.openStream(t)
	single.ready(t, 1)
	batch.ready(t, 5)
	select {
	case ev := <-single.events:
		t.Fatalf("the idle stream got %v", ev)
	case ev := <-batch.events:
		t.Fatalf("the idle stream got %v", ev)
	case <-time.After(65 * time.Second):
	}
	// One task at a time, because a batch takes every task that is ready. Each
	// stream has one Ready open, so the second task goes to the other one.
	answers := map[string]int{}
	for range 2 {
		id, got := s.create(t, nil), ""
		select {
		case ev := <-single.events:
			answers["single"]++
			got = ev.GetTask().GetTask().GetId()
		case ev := <-batch.events:
			answers["batch"]++
			if tasks := ev.GetTaskBatch().GetTasks(); len(tasks) == 1 {
				got = tasks[0].GetId()
			}
		case <-time.After(wakeupFallback / 2):
		}
		if got != id {
			t.Fatalf("delivered %q, want %s (answers so far: %v)", got, id, answers)
		}
	}
	if answers["single"] != 1 || answers["batch"] != 1 {
		t.Fatalf("answers per stream: %v, want one each", answers)
	}
}

// Idle workers cost nothing between two tasks but the fallback tick, and a
// task wakes the one that gets it, not all of them.
func TestThousandWaitingReadysDoNotPoll(t *testing.T) {
	s := startWakeupServer(t, 1)
	stream := s.openStream(t)
	const slots = 1000
	start, before := time.Now(), claimAttempts(t)
	for range slots {
		stream.ready(t, 1)
	}
	waitForIdleClaims(t, before, slots)

	// ticks is the most fallback ticks the slots can have had by now.
	ticks := func() float64 { return slots * float64(time.Since(start)/wakeupFallback) }
	idle := claimAttempts(t)
	time.Sleep(2 * time.Second) // a poll every 50 ms would add 40,000 attempts
	if extra := claimAttempts(t) - idle; extra > ticks() {
		t.Fatalf("%v attempts by %d idle slots in 2 s, want at most %v", extra, slots, ticks())
	}

	const tasks = 20
	idle = claimAttempts(t)
	for range tasks {
		id := s.create(t, nil)
		if got := stream.next(t, wakeupFallback/2).GetTask().GetTask().GetId(); got != id {
			t.Fatalf("delivered %q, want %s", got, id)
		}
	}
	// One attempt per task takes it. Leave room for a claim that is woken
	// for nothing now and then, far below one attempt per slot.
	if extra := claimAttempts(t) - idle; extra > 3*tasks+ticks() {
		t.Fatalf("%v attempts for %d tasks with %d slots waiting", extra, tasks, slots)
	}
}

// A worker that closes its side of the stream has its idle Readys ended, so
// the stream ends as well. A Ready that finds a task still gets it.
func TestStreamWithIdleReadysEndsWhenTheWorkerClosesItsSide(t *testing.T) {
	s := startWakeupServer(t, 1)
	id := s.create(t, nil)
	stream := s.openStream(t)
	before := claimAttempts(t)
	stream.ready(t, 1)
	if got := stream.next(t, wakeupTimeout).GetTask().GetTask().GetId(); got != id {
		t.Fatalf("delivered %q, want %s", got, id)
	}
	stream.ready(t, 1)
	stream.ready(t, 5)
	wait.Until(t, wakeupTimeout, "both Readys to wait", func() bool { return claimAttempts(t)-before >= 1+2*2 })
	if err := stream.CloseSend(); err != nil {
		t.Fatalf("close send: %v", err)
	}
	select {
	case ev, open := <-stream.events:
		if open {
			t.Fatalf("got %v, want the end of the stream", ev)
		}
	case <-time.After(wakeupTimeout):
		t.Fatal("the stream is still open")
	}
}
