package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/internal/upcoming"
	"github.com/osvaldoandrade/codeq/pkg/api/producerpb"
	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// The upcoming-limits e2e tests send requests over the limits of v0.6.0 (ADR
// 0017) to the production router and to both streams. This release serves
// them: each one succeeds, moves the counter of its kind and is logged once.

const (
	upCommand  = "up-render"
	upWorker   = "worker-1"
	upDay      = 24 * 60 * 60
	upProducer = "grpc_producer_stream"
	upWorkers  = "grpc_worker_stream"
)

// upcomingSuite is a binding suite whose HTTP routes and streams write their
// log to a buffer.
type upcomingSuite struct {
	*bindingSuite
	run string // sets the tenants of this run apart from any other
	mu  sync.Mutex
	log bytes.Buffer
}

func (s *upcomingSuite) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.log.Write(p)
}

func newUpcomingSuite(t *testing.T) *upcomingSuite {
	t.Helper()
	s := &upcomingSuite{run: strconv.FormatInt(time.Now().UnixNano(), 36)}
	logger := slog.New(slog.NewJSONHandler(s, nil))
	var app *Application
	s.bindingSuite = newBindingSuiteWith(t, func(*config.Config) {}, func(a *Application) error {
		app = a
		a.Engine.Use(middleware.LoggerMiddleware(logger))
		return nil
	})
	// The streams of the application log to standard output, so the suite
	// talks to two of its own, started the same way on the same services.
	cfg := &config.Config{ProducerStreamAddr: freeAddr(t), WorkerStreamAddr: freeAddr(t), DefaultLeaseSeconds: 60}
	producers, err := startProducerStreamServer(cfg, app.Scheduler, app.ProducerValidator, logger)
	if err != nil {
		t.Fatal(err)
	}
	workers, err := startWorkerStreamServer(cfg, app.Scheduler, app.Results, app.WorkerValidator, app.ProducerValidator, logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		stopGRPCServer(ctx, workers)
		stopGRPCServer(ctx, producers)
	})
	s.prodAddr, s.workerAddr = cfg.ProducerStreamAddr, cfg.WorkerStreamAddr
	wait.Listening(t, s.prodAddr, s.workerAddr)
	return s
}

// upcomingCase is one request over one limit.
type upcomingCase struct {
	name string
	kind string
	// count is how often the request counts; zero means once.
	count float64
	route string
	// value is what the log line reports; empty when it depends on the clock.
	value string
	send  func(tenant string)
}

// expect sends each request as a tenant of its own and checks what the
// operator sees of it.
func (s *upcomingSuite) expect(t *testing.T, cases []upcomingCase) {
	t.Helper()
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s.t = t
			tenant := fmt.Sprintf("up-%s-%d", s.run, i)
			before := s.refusals()
			tc.send(tenant)
			after := s.refusals()
			for kind := range after {
				want := 0.0
				if kind == tc.kind {
					want = max(tc.count, 1)
				}
				if got := after[kind] - before[kind]; got != want {
					t.Errorf("kind %s moved by %v, want %v", kind, got, want)
				}
			}
			warnings := s.warnings(tenant)
			if len(warnings) != 1 {
				t.Fatalf("%d warnings, want 1: %v", len(warnings), warnings)
			}
			if w := warnings[0]; w["level"] != "WARN" || w["kind"] != tc.kind || w["route"] != tc.route || (tc.value != "" && w["value"] != tc.value) ||
				!strings.Contains(w["msg"], "v0.6.0 will refuse this request") || !strings.Contains(w["msg"], "UPGRADING.md") {
				t.Errorf("warning %v, want kind %s, route %s and value %q", w, tc.kind, tc.route, tc.value)
			}
		})
	}
}

// refusals scrapes codeq_upcoming_refusal_total by kind.
func (s *upcomingSuite) refusals() map[string]float64 {
	s.t.Helper()
	got := map[string]float64{}
	for line := range strings.Lines(s.call(http.MethodGet, "/metrics", "", nil).raw) {
		series, ok := strings.CutPrefix(line, `codeq_upcoming_refusal_total{kind="`)
		if !ok {
			continue
		}
		kind, value, _ := strings.Cut(strings.TrimSpace(series), `"} `)
		n, err := strconv.ParseFloat(value, 64)
		if err != nil {
			s.t.Fatalf("series %q: %v", line, err)
		}
		got[kind] = n
	}
	if len(got) != 5 {
		s.t.Fatalf("kinds exported: %v, want five", got)
	}
	return got
}

// warnings returns the log lines about upcoming refusals of one tenant.
func (s *upcomingSuite) warnings(tenant string) []map[string]string {
	s.t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []map[string]string
	for line := range strings.Lines(s.log.String()) {
		var fields map[string]string
		if json.Unmarshal([]byte(line), &fields) == nil && fields["event"] == "codeq_upcoming_refusal" && fields["tenantId"] == tenant {
			out = append(out, fields)
		}
	}
	return out
}

// post sends body to path and fails unless the answer has status.
func (s *upcomingSuite) post(path, token string, status int, body any) apiResult {
	s.t.Helper()
	r := s.call(http.MethodPost, path, token, body)
	s.bindingSuite.expect(r, status, "", path)
	return r
}

// leased creates a task of tenant and claims it as upWorker.
func (s *upcomingSuite) leased(tenant string) (id, token string) {
	s.t.Helper()
	token = s.workerToken(tenant, upWorker)
	id = s.createTask(s.producerToken(tenant), upCommand)
	s.post(pathClaim, token, http.StatusOK, map[string]any{keyCommands: []string{upCommand}})
	return id, token
}

func upTask(command string, payload any) map[string]any {
	return map[string]any{keyCommand: command, keyPayload: payload}
}

func with(body map[string]any, key string, value any) map[string]any {
	body[key] = value
	return body
}

func jsonBytes(body any) string {
	b, _ := json.Marshal(body)
	return strconv.Itoa(len(b)) + " bytes"
}

func TestRequestsOverUpcomingLimitsSucceedAndWarnE2E(t *testing.T) {
	s := newUpcomingSuite(t)
	mib := strings.Repeat("x", 1<<20)
	part := strings.Repeat("x", 600<<10) // two of them go over the limit
	in31Days := time.Now().Add(31 * upDay * time.Second).UTC().Format(time.RFC3339)

	bigTask := upTask(upCommand, mib)
	bigTasks := map[string]any{keyTasks: []any{upTask(upCommand, part), upTask(upCommand, part)}}
	bigResult := map[string]any{keyStatus: statusCompleted, keyResult: map[string]any{"text": mib}}

	s.expect(t, []upcomingCase{
		{name: "body of a create", kind: "body", route: pathTasks, value: jsonBytes(bigTask), send: func(tenant string) {
			r := s.post(pathTasks, s.producerToken(tenant), http.StatusAccepted, bigTask)
			if payload, _ := r.body[keyPayload].(string); len(payload) != len(mib)+2 {
				s.t.Errorf("the task holds a payload of %d bytes, want it whole", len(payload))
			}
		}},
		{name: "body of a create without a Content-Length", kind: "body", route: pathTasks, value: jsonBytes(bigTask), send: func(tenant string) {
			b, _ := json.Marshal(bigTask)
			req, _ := http.NewRequest(http.MethodPost, s.base+pathTasks, io.MultiReader(bytes.NewReader(b)))
			req.Header.Set("Authorization", "Bearer "+s.producerToken(tenant))
			resp, err := s.client.Do(req)
			if err != nil {
				s.t.Fatal(err)
			}
			defer resp.Body.Close()
			if _, _ = io.Copy(io.Discard, resp.Body); resp.StatusCode != http.StatusAccepted {
				s.t.Errorf("status %d, want 202", resp.StatusCode)
			}
		}},
		{name: "body of a batch create", kind: "body", route: pathTasksBatch, value: jsonBytes(bigTasks), send: func(tenant string) {
			s.post(pathTasksBatch, s.producerToken(tenant), http.StatusOK, bigTasks)
		}},
		{name: "body of a result", kind: "body", route: pathTasks + "/:id/result", value: jsonBytes(bigResult), send: func(tenant string) {
			id, token := s.leased(tenant)
			s.post(pathTasks+"/"+id+"/result", token, http.StatusOK, bigResult)
		}},
		{name: "body of a batch of results", kind: "body", route: pathTasks + "/batch/results", send: func(tenant string) {
			id, token := s.leased(tenant)
			r := s.post(pathTasks+"/batch/results", token, http.StatusOK, map[string]any{keyResults: []any{
				map[string]any{"taskId": id, keyStatus: statusCompleted, keyResult: map[string]any{"text": mib}},
			}})
			if !strings.Contains(r.raw, id) || strings.Contains(r.raw, `"error"`) {
				s.t.Errorf("the result was not stored: %.200s", r.raw)
			}
		}},
		{name: "delaySeconds", kind: "delay", route: pathTasks, value: "2678400 seconds", send: func(tenant string) {
			s.post(pathTasks, s.producerToken(tenant), http.StatusAccepted, with(upTask(upCommand, 1), "delaySeconds", 31*upDay))
		}},
		{name: "runAt", kind: "delay", route: pathTasks, send: func(tenant string) {
			s.post(pathTasks, s.producerToken(tenant), http.StatusAccepted, with(upTask(upCommand, 1), "runAt", in31Days))
		}},
		{name: "delays in a batch", kind: "delay", count: 2, route: pathTasksBatch, value: "2678400 seconds", send: func(tenant string) {
			s.post(pathTasksBatch, s.producerToken(tenant), http.StatusOK, map[string]any{keyTasks: []any{
				upTask(upCommand, 1), with(upTask(upCommand, 2), "delaySeconds", 31*upDay), with(upTask(upCommand, 3), "runAt", in31Days),
			}})
		}},
		{name: "command", kind: "command", route: pathTasks, value: "reports/daily", send: func(tenant string) {
			r := s.post(pathTasks, s.producerToken(tenant), http.StatusAccepted, upTask("reports/daily", 1))
			if r.body[keyCommand] != "reports/daily" {
				s.t.Errorf("created %s, want the command as sent", r.raw)
			}
		}},
		{name: "commands in a batch", kind: "command", count: 2, route: pathTasksBatch, value: "send mail", send: func(tenant string) {
			s.post(pathTasksBatch, s.producerToken(tenant), http.StatusOK, map[string]any{keyTasks: []any{
				upTask(upCommand, 1), upTask("send mail", 2), upTask("-sync", 3),
			}})
		}},
		{name: "command of a schedule", kind: "command", route: pathAdmin + "/schedules/:name", value: "reports/daily", send: func(tenant string) {
			r := s.call(http.MethodPut, pathAdmin+"/schedules/nightly", s.adminToken(tenant), map[string]any{keyCron: "@yearly", keyCommand: " reports/daily "})
			s.bindingSuite.expect(r, http.StatusCreated, "", "schedule")
		}},
		{name: "lease of a claim", kind: "lease", route: pathClaim, value: "43201 seconds", send: func(tenant string) {
			s.createTask(s.producerToken(tenant), upCommand)
			r := s.post(pathClaim, s.workerToken(tenant, upWorker), http.StatusOK, map[string]any{keyCommands: []string{upCommand}, "leaseSeconds": 43201})
			until, err := time.Parse(time.RFC3339, fmt.Sprint(r.body["leaseUntil"]))
			if err != nil || time.Until(until) < 12*time.Hour-time.Minute {
				s.t.Errorf("leased until %v, want the 12 hours and a second it asked for", r.body["leaseUntil"])
			}
		}},
		{name: "lease of a claim that finds no task", kind: "lease", route: pathClaim, value: "86400 seconds", send: func(tenant string) {
			s.post(pathClaim, s.workerToken(tenant, upWorker), http.StatusNoContent, map[string]any{keyCommands: []string{upCommand}, "leaseSeconds": upDay})
		}},
		{name: "lease of a batch claim", kind: "lease", route: pathClaim + "/batch", value: "86400 seconds", send: func(tenant string) {
			s.createTask(s.producerToken(tenant), upCommand)
			s.post(pathClaim+"/batch", s.workerToken(tenant, upWorker), http.StatusOK, map[string]any{keyCommands: []string{upCommand}, "leaseSeconds": upDay, "count": 10})
		}},
		{name: "lease of a heartbeat", kind: "lease", route: pathTasks + "/:id/heartbeat", value: "86400 seconds", send: func(tenant string) {
			id, token := s.leased(tenant)
			s.post(pathTasks+"/"+id+"/heartbeat", token, http.StatusOK, map[string]any{"extendSeconds": upDay})
		}},
	})
}

// produce opens a producer stream as tenant, sends ev and returns the answer.
func (s *upcomingSuite) produce(tenant string, ev *producerpb.ProducerEvent) *producerpb.ServerEvent {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait.DefaultTimeout)
	defer cancel()
	stream, err := producerpb.NewProducerStreamClient(s.producerStreams()).Stream(ctx)
	if err != nil {
		s.t.Fatalf("producer stream: %v", err)
	}
	_ = stream.Send(&producerpb.ProducerEvent{Event: &producerpb.ProducerEvent_Hello{Hello: &producerpb.Hello{Token: s.producerToken(tenant)}}})
	if _, err := stream.Recv(); err != nil {
		s.t.Fatalf("producer hello: %v", err)
	}
	_ = stream.Send(ev)
	answer, err := stream.Recv()
	if err != nil {
		s.t.Fatalf("producer answer: %v", err)
	}
	return answer
}

func (s *upcomingSuite) produceTask(tenant string, task *producerpb.CreateTask) {
	s.t.Helper()
	if ack := s.produce(tenant, &producerpb.ProducerEvent{Event: &producerpb.ProducerEvent_Create{Create: task}}).GetCreateAck(); !ack.GetOk() {
		s.t.Errorf("create: %v", ack)
	}
}

func (s *upcomingSuite) produceTasks(tenant string, tasks []*producerpb.CreateTask) {
	s.t.Helper()
	acks := s.produce(tenant, &producerpb.ProducerEvent{Event: &producerpb.ProducerEvent_CreateBatch{CreateBatch: &producerpb.CreateTaskBatch{Tasks: tasks}}}).GetCreateAckBatch().GetAcks()
	if len(acks) != len(tasks) {
		s.t.Fatalf("%d acks for %d creates", len(acks), len(tasks))
	}
	for _, ack := range acks {
		if !ack.GetOk() {
			s.t.Errorf("create in a batch: %v", ack)
		}
	}
}

// work opens a worker stream as upWorker of tenant, sends ev and returns the
// answer.
func (s *upcomingSuite) work(tenant string, ev *workerpb.WorkerEvent) *workerpb.ServerEvent {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait.DefaultTimeout)
	defer cancel()
	stream, err := workerpb.NewWorkerStreamClient(s.workerStreams()).Stream(ctx)
	if err != nil {
		s.t.Fatalf("worker stream: %v", err)
	}
	_ = stream.Send(&workerpb.WorkerEvent{Event: &workerpb.WorkerEvent_Hello{Hello: &workerpb.Hello{Token: s.workerToken(tenant, upWorker)}}})
	if _, err := stream.Recv(); err != nil {
		s.t.Fatalf("worker hello: %v", err)
	}
	_ = stream.Send(ev)
	answer, err := stream.Recv()
	if err != nil {
		s.t.Fatalf("worker answer: %v", err)
	}
	return answer
}

func streamTasks(n int, payload string) []*producerpb.CreateTask {
	tasks := make([]*producerpb.CreateTask, n)
	for i := range tasks {
		tasks[i] = &producerpb.CreateTask{Seq: uint64(i + 1), Command: upCommand, Payload: []byte(payload)} // #nosec G115 -- small test value
	}
	return tasks
}

func TestStreamMessagesOverUpcomingLimitsSucceedAndWarnE2E(t *testing.T) {
	s := newUpcomingSuite(t)
	mib := strconv.Quote(strings.Repeat("x", 1<<20)) // 1 MiB and two quotes
	part := strconv.Quote(strings.Repeat("x", 600<<10))
	ready := func(lease, count int32) *workerpb.WorkerEvent {
		return &workerpb.WorkerEvent{Event: &workerpb.WorkerEvent_Ready{Ready: &workerpb.Ready{Commands: []string{upCommand}, LeaseSeconds: lease, Count: count}}}
	}

	s.expect(t, []upcomingCase{
		{name: "body of a create", kind: "body", route: upProducer, value: "1048578 bytes", send: func(tenant string) {
			s.produceTask(tenant, streamTasks(1, mib)[0])
		}},
		{name: "body of a batch create", kind: "body", route: upProducer, value: "1228804 bytes", send: func(tenant string) {
			s.produceTasks(tenant, streamTasks(2, part))
		}},
		{name: "creates in a batch", kind: "batch", route: upProducer, value: "101 items", send: func(tenant string) {
			s.produceTasks(tenant, streamTasks(101, `1`))
		}},
		{name: "delaySeconds", kind: "delay", route: upProducer, value: "2678400 seconds", send: func(tenant string) {
			s.produceTask(tenant, &producerpb.CreateTask{Seq: 1, Command: upCommand, DelaySeconds: 31 * upDay})
		}},
		{name: "runAt", kind: "delay", route: upProducer, send: func(tenant string) {
			s.produceTask(tenant, &producerpb.CreateTask{Seq: 1, Command: upCommand, RunAt: timestamppb.New(time.Now().Add(31 * upDay * time.Second))})
		}},
		{name: "command", kind: "command", route: upProducer, value: "reports/daily", send: func(tenant string) {
			s.produceTask(tenant, &producerpb.CreateTask{Seq: 1, Command: "reports/daily"})
		}},
		{name: "lease of a claim", kind: "lease", route: upWorkers, value: "43201 seconds", send: func(tenant string) {
			id := s.createTask(s.producerToken(tenant), upCommand)
			if task := s.work(tenant, ready(43201, 1)).GetTask().GetTask(); task.GetId() != id {
				s.t.Errorf("claimed %v, want %s", task, id)
			}
		}},
		{name: "tasks in a claim", kind: "batch", route: upWorkers, value: "11 items", send: func(tenant string) {
			s.post(pathTasksBatch, s.producerToken(tenant), http.StatusOK, map[string]any{keyTasks: []any{
				upTask(upCommand, 1), upTask(upCommand, 2),
			}})
			if tasks := s.work(tenant, ready(60, 11)).GetTaskBatch().GetTasks(); len(tasks) != 2 {
				s.t.Errorf("claimed %d tasks, want both", len(tasks))
			}
		}},
		{name: "lease of a heartbeat", kind: "lease", route: upWorkers, value: "86400 seconds", send: func(tenant string) {
			id, _ := s.leased(tenant)
			ack := s.work(tenant, &workerpb.WorkerEvent{Event: &workerpb.WorkerEvent_Heartbeat{Heartbeat: &workerpb.Heartbeat{TaskId: id, ExtendSeconds: upDay}}}).GetHeartbeatAck()
			if !ack.GetOk() {
				s.t.Errorf("heartbeat: %v", ack)
			}
		}},
		{name: "body of a result", kind: "body", route: upWorkers, value: "1048587 bytes", send: func(tenant string) {
			id, _ := s.leased(tenant)
			result := &workerpb.Result{TaskId: id, Status: statusCompleted, ResultJson: []byte(`{"text":` + mib + `}`)}
			if ack := s.work(tenant, &workerpb.WorkerEvent{Event: &workerpb.WorkerEvent_Result{Result: result}}).GetResultAck(); !ack.GetOk() {
				s.t.Errorf("result: %v", ack)
			}
		}},
		{name: "body of a batch of results", kind: "body", route: upWorkers, value: "1228811 bytes", send: func(tenant string) {
			done, _ := s.leased(tenant)
			failed, _ := s.leased(tenant)
			results := []*workerpb.Result{
				{TaskId: done, Status: statusCompleted, ResultJson: []byte(`{"text":` + part + `}`)},
				{TaskId: failed, Status: "FAILED", Error: strings.Trim(part, `"`)},
			}
			acks := s.work(tenant, &workerpb.WorkerEvent{Event: &workerpb.WorkerEvent_ResultBatch{ResultBatch: &workerpb.ResultBatch{Results: results}}}).GetResultAckBatch().GetAcks()
			if len(acks) != 2 || !acks[0].GetOk() || !acks[1].GetOk() {
				s.t.Errorf("acks %v, want both results stored", acks)
			}
		}},
		{name: "results in a batch", kind: "batch", route: upWorkers, value: "101 items", send: func(tenant string) {
			id, _ := s.leased(tenant)
			results := make([]*workerpb.Result, 101)
			for i := range results {
				results[i] = &workerpb.Result{TaskId: missingID, Status: statusCompleted, ResultJson: []byte(`{}`)}
			}
			results[0].TaskId = id
			acks := s.work(tenant, &workerpb.WorkerEvent{Event: &workerpb.WorkerEvent_ResultBatch{ResultBatch: &workerpb.ResultBatch{Results: results}}}).GetResultAckBatch().GetAcks()
			if len(acks) != 101 || !acks[0].GetOk() || acks[1].GetOk() {
				s.t.Errorf("%d acks, the first %v and the second %v; want the leased task completed", len(acks), acks[0], acks[1])
			}
		}},
	})
}

// TestRequestsAtUpcomingLimitsDoNotWarnE2E: a request exactly at a limit is
// one v0.6.0 accepts, so nothing is counted and nothing is logged.
func TestRequestsAtUpcomingLimitsDoNotWarnE2E(t *testing.T) {
	s := newUpcomingSuite(t)
	tenant := "up-" + s.run
	producer, worker := s.producerToken(tenant), s.workerToken(tenant, upWorker)
	before := s.refusals()

	empty, _ := json.Marshal(upTask(upCommand, ""))
	largest := upTask(upCommand, strings.Repeat("x", upcoming.MaxBodyBytes-len(empty)))
	if got := jsonBytes(largest); got != "1048576 bytes" {
		t.Fatalf("the largest body has %s", got)
	}
	s.post(pathTasks, producer, http.StatusAccepted, largest)
	s.post(pathTasks, producer, http.StatusAccepted, with(upTask(strings.Repeat("c", 200), 1), "delaySeconds", 30*upDay))
	r := s.call(http.MethodPut, pathAdmin+"/schedules/nightly", s.adminToken(tenant), map[string]any{keyCron: "@yearly", keyCommand: " SYNC "})
	s.bindingSuite.expect(r, http.StatusCreated, "", "schedule")
	claimed := s.post(pathClaim, worker, http.StatusOK, map[string]any{keyCommands: []string{upCommand}, "leaseSeconds": 43200})
	id, _ := claimed.body[keyID].(string)
	s.post(pathTasks+"/"+id+"/heartbeat", worker, http.StatusOK, map[string]any{"extendSeconds": 43200})
	s.post(pathTasks+"/"+id+"/result", worker, http.StatusOK, map[string]any{keyStatus: statusCompleted, keyResult: okResult})

	s.produceTasks(tenant, streamTasks(100, `1`))
	ready := &workerpb.Ready{Commands: []string{upCommand}, LeaseSeconds: 43200, Count: 10}
	if tasks := s.work(tenant, &workerpb.WorkerEvent{Event: &workerpb.WorkerEvent_Ready{Ready: ready}}).GetTaskBatch().GetTasks(); len(tasks) != 10 {
		t.Errorf("claimed %d tasks, want 10", len(tasks))
	}

	for kind, n := range s.refusals() {
		if n != before[kind] {
			t.Errorf("kind %s moved by %v", kind, n-before[kind])
		}
	}
	if warnings := s.warnings(tenant); len(warnings) != 0 {
		t.Errorf("warnings %v, want none", warnings)
	}
}
