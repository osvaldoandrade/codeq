package tasks

import (
	"cmp"
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	keyCancelRequested   = "cancelRequested"
	keyCancelRequestedAt = "cancelRequestedAt"
	keyCancelReason      = "cancelReason"
)

// expectEnd holds what the task id, its result and its callback say to status
// and to the error text. The callback names the time of the result, or the moment
// after it at which the store took the result.
func expectEnd(s *suite.Suite, hooks *suite.CaptureSink, id, status, text string) {
	s.T.Helper()
	result := s.Call(http.MethodGet, "/v1/codeq/tasks/"+id+"/result", suite.StaticProducer, nil)
	s.Expect(result, http.StatusOK, "", "read the result")
	record, _ := result.Body["result"].(map[string]any)
	task, told := read(s, id), hooks.Wait(s.T, id, wait.DefaultTimeout)
	for what, got := range map[string]struct{ status, text any }{
		"task":     {task["status"], task["error"]},
		"result":   {record["status"], record["error"]},
		"callback": {suite.TaskTold(told)["status"], told["error"]},
	} {
		if said, _ := got.text.(string); got.status != status || said != text {
			s.T.Errorf("the %s says %v, want %s with the error %q", what, got, status, text)
		}
	}
	completed, occurred := timeIn(s.T, record["completedAt"]), timeIn(s.T, told["occurredAt"])
	if occurred.Before(completed) || occurred.After(time.Now()) {
		s.T.Errorf("the task ended at %v by its result, and at %v by its callback", completed, occurred)
	}
}

// timeIn reads a time of an answer.
func timeIn(t *testing.T, value any) time.Time {
	t.Helper()
	text, _ := value.(string)
	at, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		t.Fatalf("%v is no time: %v", value, err)
	}
	return at
}

// expectNothingWaits requires that command has no task that a worker could get,
// now or later, and as many dead letters as given.
func expectNothingWaits(s *suite.Suite, command string, deadLetters int) {
	s.T.Helper()
	stats := s.Call(http.MethodGet, "/v1/codeq/admin/queues/"+command, suite.StaticProducer, nil)
	s.Expect(stats, http.StatusOK, "", "queue counters")
	for state, want := range map[string]int{"ready": 0, "delayed": 0, "inProgress": 0, "dlq": deadLetters} {
		if stats.Body[state] != float64(want) {
			s.T.Errorf("queue counters %s, want %d %s", stats.Raw, want, state)
		}
	}
	claim := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", suite.StaticWorker, map[string]any{"commands": []string{command}})
	s.Expect(claim, http.StatusNoContent, "", "claim after the end")
}

func newCallbacks(t *testing.T) (hooks *suite.CaptureSink, url string) {
	t.Helper()
	hooks = suite.NewCaptureSink()
	receiver := httptest.NewServer(hooks)
	t.Cleanup(receiver.Close)
	return hooks, receiver.URL
}

// TestAWaitingTaskIsCancelledAtOnce, wherever it waits. Nobody gets it. A create
// under its ID returns it as it is, and its deduplication key is free again.
func TestAWaitingTaskIsCancelledAtOnce(t *testing.T) {
	t.Parallel()
	const byKey = "deduplicationKey"
	hooks, hookURL := newCallbacks(t)
	s := suite.New(t)
	var commands []string
	for command, tc := range map[string]struct {
		identity string // what the create names the task by
		delay    int    // of the create, in seconds
		giveBack bool   // a worker had the task and gave it back
	}{
		"cancel-ready":       {identity: "taskId"},
		"cancel-delayed":     {identity: "taskId", delay: 1},
		"cancel-given-back":  {identity: "taskId", giveBack: true},
		"cancel-ready-key":   {identity: byKey},
		"cancel-delayed-key": {identity: byKey, delay: 1},
	} {
		t.Run(command, func(t *testing.T) {
			s.T = t
			commands = append(commands, command)
			create := func() (string, suite.ApiResult) {
				t.Helper()
				r := s.Call(http.MethodPost, "/v1/codeq/tasks", suite.StaticProducer, map[string]any{
					"command": command, "payload": 1, tc.identity: command, "delaySeconds": tc.delay, "webhook": hookURL,
				})
				s.Expect(r, http.StatusAccepted, "", "create")
				id, _ := r.Body["id"].(string)
				return id, r
			}
			cancelled := `codeq_task_cancelled_total{command="` + command + `",phase="waiting"}`
			before := s.Metric(cancelled)
			id, _ := create()
			if tc.giveBack {
				deliver(s, command, id, 1, 0)
				giveBack(s, "nack", id, map[string]any{"delaySeconds": 1}, `{"status":"requeued","delaySeconds":1}`)
			}
			if again, r := create(); again != id {
				t.Fatalf("a second create made another task: %s", r.Raw)
			}

			first := s.Withdraw(id, "the user closed the export")
			if first.Body["status"] != "CANCELLED" || first.Body["error"] != "the user closed the export" || first.Body[keyCancelRequestedAt] != nil {
				t.Fatalf("the answer is %s, want the task CANCELLED", first.Raw)
			}
			expectEnd(s, hooks, id, "CANCELLED", "the user closed the export")
			expectNothingWaits(s, command, 0)
			if again := s.Withdraw(id, "another reason"); again.Raw != first.Raw {
				t.Errorf("a repeated cancel answers\n %s, want\n %s", again.Raw, first.Raw)
			}
			if n := s.Metric(cancelled) - before; n != 1 {
				t.Errorf("counted %v cancelled tasks, want 1", n)
			}

			switch next, r := create(); {
			case tc.identity == "taskId" && (next != id || r.Body["status"] != "CANCELLED"):
				t.Errorf("a create under the ID of the task answers %s, want the cancelled task", r.Raw)
			case tc.identity == byKey && next == id:
				t.Error("the cancelled task still holds its deduplication key")
			case tc.identity == byKey:
				s.Withdraw(next, "")
			}
		})
	}
	// By the time this claim gives up every delay is over.
	s.T = t
	late := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", suite.StaticWorker, map[string]any{"commands": commands, "waitSeconds": 2})
	s.Expect(late, http.StatusNoContent, "", "claim after the delays")
}

// deliveryEnd is a way in which the delivery of a cancelled task ends, and what
// becomes of the task.
type deliveryEnd struct {
	by           func(id string)
	status, text string
}

// deliveryEnds are the rows of the table of ADR 0019, over HTTP and on the
// worker stream.
func deliveryEnds(s *suite.Suite, stream workerv1.WorkerStream_StreamClient) map[string]deliveryEnd {
	result := func(body map[string]any) func(string) {
		return func(id string) {
			s.T.Helper()
			s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/result", suite.StaticWorker, body), http.StatusOK, "", "result")
		}
	}
	batch := func(id string) {
		s.T.Helper()
		body := map[string]any{"results": []any{map[string]any{"taskId": id, "status": "CANCELLED"}}}
		if r := s.Call(http.MethodPost, "/v1/codeq/tasks/batch/results", suite.StaticWorker, body); r.Status != http.StatusOK || r.Body["results"].([]any)[0].(map[string]any)["error"] != nil {
			s.T.Fatalf("batch of results: %d %s", r.Status, r.Raw)
		}
	}
	giveBack := func(action string, body map[string]any, want string) func(string) {
		return func(id string) { s.T.Helper(); giveBack(s, action, id, body, want) }
	}
	accepted := func(event func(id string) *workerv1.WorkerEvent, ok func(*workerv1.ServerEvent) bool) func(string) {
		return func(id string) {
			s.T.Helper()
			if answer := s.WorkerAnswer(stream, event(id)); !ok(answer) {
				s.T.Fatalf("the stream answers %v", answer)
			}
		}
	}
	return map[string]deliveryEnd{
		"cancel-by-result":      {result(map[string]any{"status": "CANCELLED"}), "CANCELLED", "the user closed the export"},
		"cancel-by-own-error":   {result(map[string]any{"status": "CANCELLED", "error": "stopped at row 7"}), "CANCELLED", "stopped at row 7"},
		"cancel-by-batch":       {batch, "CANCELLED", "the user closed the export"},
		"cancel-then-complete":  {result(map[string]any{"status": "COMPLETED", "result": suite.OkResult}), "COMPLETED", ""},
		"cancel-then-fail":      {result(map[string]any{"status": "FAILED", "error": "no such row"}), "FAILED", "no such row"},
		"cancel-by-nack":        {giveBack("nack", map[string]any{"delaySeconds": 5, "reason": "busy"}, `{"status":"cancelled","delaySeconds":0}`), "CANCELLED", "the user closed the export"},
		"cancel-by-final-nack":  {giveBack("nack", map[string]any{"retryable": false, "reason": "broken"}, `{"status":"cancelled","delaySeconds":0}`), "CANCELLED", "the user closed the export"},
		"cancel-by-defer":       {giveBack("defer", map[string]any{"delaySeconds": 5, "reason": "no license is free"}, `{"status":"cancelled","delaySeconds":0,"deferrals":0}`), "CANCELLED", "the user closed the export"},
		"cancel-by-abandon":     {giveBack("abandon", nil, `{"status":"cancelled"}`), "CANCELLED", "the user closed the export"},
		"cancel-by-lease-end":   {func(id string) { letLeaseEnd(s, id) }, "CANCELLED", "the user closed the export"},
		"cancel-stream-nack":    {accepted(nackEvent, func(e *workerv1.ServerEvent) bool { return e.GetNackAck().GetStatus() == "cancelled" }), "CANCELLED", "the user closed the export"},
		"cancel-stream-defer":   {accepted(deferEvent, func(e *workerv1.ServerEvent) bool { return e.GetDeferAck().GetStatus() == "cancelled" }), "CANCELLED", "the user closed the export"},
		"cancel-stream-abandon": {accepted(abandonEvent, func(e *workerv1.ServerEvent) bool { return e.GetAbandonAck().GetOk() }), "CANCELLED", "the user closed the export"},
		"cancel-stream-result":  {accepted(cancelledEvent, func(e *workerv1.ServerEvent) bool { return e.GetResultAck().GetOk() }), "CANCELLED", "the user closed the export"},
		"cancel-stream-batch":   {accepted(cancelledBatchEvent, func(e *workerv1.ServerEvent) bool { return e.GetResultAckBatch().GetAcks()[0].GetOk() }), "CANCELLED", "the user closed the export"},
	}
}

// whyItCameBack is the reason of the workers that give the task back and say why.
// The attempt log has it. The task has the reason of the cancel.
var whyItCameBack = map[string]string{
	"cancel-by-nack": "busy", "cancel-by-final-nack": "broken", "cancel-by-defer": "no license is free", "cancel-stream-nack": "busy",
}

func nackEvent(id string) *workerv1.WorkerEvent {
	return &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Nack{Nack: &workerv1.Nack{TaskId: id, DelaySeconds: 5, Reason: "busy"}}}
}

func deferEvent(id string) *workerv1.WorkerEvent {
	return &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Defer{Defer: &workerv1.Defer{TaskId: id, DelaySeconds: 5}}}
}

func abandonEvent(id string) *workerv1.WorkerEvent {
	return &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Abandon{Abandon: &workerv1.Abandon{TaskId: id}}}
}

func heartbeatEvent(id string) *workerv1.WorkerEvent {
	return &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Heartbeat{Heartbeat: &workerv1.Heartbeat{TaskId: id, ExtendSeconds: 60}}}
}

func cancelledEvent(id string) *workerv1.WorkerEvent {
	return &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Result{Result: &workerv1.Result{TaskId: id, Status: "CANCELLED"}}}
}

func cancelledBatchEvent(id string) *workerv1.WorkerEvent {
	return &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_ResultBatch{ResultBatch: &workerv1.ResultBatch{Results: []*workerv1.Result{{TaskId: id, Status: "CANCELLED"}}}}}
}

// letLeaseEnd shortens the lease on the task id and waits until the server has
// noticed its end.
func letLeaseEnd(s *suite.Suite, id string) {
	s.T.Helper()
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/heartbeat", suite.StaticWorker, map[string]any{"extendSeconds": 1}), http.StatusOK, "", "a short lease")
	wait.Until(s.T, wait.DefaultTimeout, "the end of the lease", func() bool { return read(s, id)["status"] != "IN_PROGRESS" })
}

// TestHowACancelledDeliveryEnds is the table of ADR 0019. A worker holds the task
// and goes on holding it. It hears of the cancel with its next heartbeat and its
// next progress report, and then ends the delivery in one of the ways there are.
func TestHowACancelledDeliveryEnds(t *testing.T) {
	t.Parallel()
	hooks, hookURL := newCallbacks(t)
	s := suite.New(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The cases share the stream, and each one has two minutes. On a slow machine all of
	// them together take longer than that.
	limit := time.AfterFunc(2*time.Minute, cancel)
	defer limit.Stop()
	stream, _, err := s.StreamAs(ctx, suite.StaticWorker, "")
	if err != nil {
		t.Fatal(err)
	}
	for command, end := range deliveryEnds(s, stream) {
		t.Run(command, func(t *testing.T) {
			s.T = t
			limit.Reset(2 * time.Minute)
			counter := `codeq_task_cancelled_total{command="` + command + `",phase="in_progress"}`
			before := s.Metric(counter)
			id := accountedTask(s, command, map[string]any{"webhook": hookURL})
			deliver(s, command, id, 1, 0)
			held := read(s, id)

			asked := s.Withdraw(id, "the user closed the export").Body
			if asked["status"] != "IN_PROGRESS" || asked[keyCancelRequestedAt] == nil || asked[keyCancelReason] != "the user closed the export" {
				t.Fatalf("the answer is %v, want the request on a task in progress", asked)
			}
			if asked["leaseUntil"] != held["leaseUntil"] || asked["workerId"] != held["workerId"] {
				t.Fatalf("the cancel changed the lease: %v, before %v", asked, held)
			}
			if again := s.Withdraw(id, "another reason").Body; again[keyCancelReason] != "the user closed the export" || again[keyCancelRequestedAt] != asked[keyCancelRequestedAt] {
				t.Fatalf("a repeated cancel changed the request: %v, before %v", again, asked)
			}
			for action, body := range map[string]map[string]any{"heartbeat": {"extendSeconds": 60}, "progress": {"progress": 50}} {
				r := s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/"+action, suite.StaticWorker, body)
				if s.Expect(r, http.StatusOK, "", action); r.Body[keyCancelRequested] != true {
					t.Fatalf("a %s answers %s, want the cancel request in it", action, r.Raw)
				}
			}

			end.by(id)
			expectEnd(s, hooks, id, end.status, end.text)
			attempts, _ := read(s, id)["attemptLog"].([]any)
			last, _ := attempts[len(attempts)-1].(map[string]any)
			if why, _ := last["error"].(string); why != cmp.Or(whyItCameBack[command], end.text) {
				t.Errorf("the attempt ended with %q; want the reason of the worker, or else %q", why, end.text)
			}
			deadLetters, cancelled := 0, 1
			if end.status == "FAILED" {
				deadLetters = 1
			}
			if end.status != "CANCELLED" {
				cancelled = 0
			}
			expectNothingWaits(s, command, deadLetters)
			if n := s.Metric(counter) - before; n != float64(cancelled) {
				t.Errorf("counted %v cancelled tasks, want %d", n, cancelled)
			}
		})
	}
}

// TestACancelledTaskGivesUpItsPlace under the limit of its queue when its delivery
// ends, and that wakes the claim that waits for the next task. The cancel alone
// makes no room: a worker still has the task.
func TestACancelledTaskGivesUpItsPlace(t *testing.T) {
	t.Parallel()
	s := suite.Start(t, 1)
	s.LimitQueue(t, "limited", map[string]any{"maxConsumers": 1})
	waits := s.Fill(t, "limited", 4)
	held := s.Take(t, "limited")
	for _, end := range []struct {
		how  string
		body map[string]any
	}{
		{"result", map[string]any{"status": "CANCELLED"}},
		{"nack", map[string]any{"delaySeconds": 5}},
		{"abandon", nil},
	} {
		waits = slices.DeleteFunc(waits, func(id string) bool { return id == held })
		next := s.LongPoll(t, 20, "limited")
		if r := s.Call(t, http.MethodPost, suite.PathCancel(held), nil); r.Status != http.StatusOK || r.Body["status"] != "IN_PROGRESS" {
			t.Fatalf("cancel: status %d, %s; want the task in progress", r.Status, r.Raw)
		}
		s.ExpectStats(t, "limited", map[string]any{"ready": len(waits), "inProgress": 1, "inFlight": 1, "maxInFlight": 1})
		s.Settle(t, held, end.how, end.body)
		held = suite.RequireDelivered(t, next, waits...)
	}
	s.ExpectStats(t, "limited", map[string]any{"ready": 0, "delayed": 0, "inProgress": 1, "inFlight": 1})
}

// TestAWaiterForTheResultHearsOfTheCancel: a producer that waits for the result
// is answered as soon as there will be no other, with a task that waits and with
// one whose worker lets go of it.
func TestAWaiterForTheResultHearsOfTheCancel(t *testing.T) {
	t.Parallel()
	const command = "cancel-awaited"
	s := suite.New(t)
	for _, delivered := range []bool{false, true} {
		id := accountedTask(s, command, nil)
		if delivered {
			deliver(s, command, id, 1, 0)
		}
		answer := make(chan suite.ApiResult, 1)
		go func() {
			defer close(answer)
			answer <- s.Call(http.MethodGet, "/v1/codeq/tasks/"+id+"/result?waitSeconds=30", suite.StaticProducer, nil)
		}()
		s.Withdraw(id, "the user closed the export")
		if delivered {
			giveBack(s, "abandon", id, nil, `{"status":"cancelled"}`)
		}
		got := <-answer
		s.Expect(got, http.StatusOK, "", "wait for the result")
		if record, _ := got.Body["result"].(map[string]any); record["status"] != "CANCELLED" || record["error"] != "the user closed the export" {
			t.Errorf("the waiter was answered %s", got.Raw)
		}
	}
}

// TestWhoMayCancelATask: whoever may create a task may cancel it. The scope
// codeq:tasks:cancel and an administrator of the tenant reach every command, and
// a binding-scoped token its own topic. Nobody reaches another tenant.
func TestWhoMayCancelATask(t *testing.T) {
	t.Parallel()
	const ordinary, reserved = "cancel-ordinary", "cf-cancel"
	s := suite.New(t)
	owner := s.ScopedToken("tenant-a", nil, []string{reserved})
	binding := func(policy, tenant, topic string) string { return s.BindingToken(policy, tenant, topic, "pod-1", nil) }
	mayNot, unknown := domain.ErrEventTypeNotAllowed, domain.ErrTaskNotFound
	for name, tc := range map[string]struct {
		token              string
		ordinary, reserved *domain.Error
	}{
		"a producer":                               {s.ProducerToken("tenant-a"), nil, mayNot},
		"a producer with the wildcard":             {s.ScopedToken("tenant-a", nil, []string{"*"}), nil, mayNot},
		"a producer that names the command":        {owner, nil, nil},
		"codeq:tasks:cancel":                       {s.ScopedToken("tenant-a", []string{"codeq:tasks:cancel"}, nil), nil, nil},
		"an administrator":                         {s.AdminToken("tenant-a"), nil, nil},
		"another scope":                            {s.ScopedToken("tenant-a", []string{"codeq:dlq:manage"}, nil), nil, mayNot},
		"the topic controller":                     {s.ScopedToken("tenant-a", []string{"codeq:topics:manage"}, nil), domain.ErrForbidden, domain.ErrForbidden},
		"a binding of the topic":                   {binding("Publish", "tenant-a", reserved), unknown, nil},
		"a binding of another topic":               {binding("Publish", "tenant-a", "cf-other"), unknown, unknown},
		"a binding that subscribes":                {binding("Subscribe", "tenant-a", reserved), domain.ErrUnauthorized, domain.ErrUnauthorized},
		"a producer of another tenant":             {s.ScopedToken("tenant-b", nil, []string{reserved}), unknown, unknown},
		"codeq:tasks:cancel of another tenant":     {s.ScopedToken("tenant-b", []string{"codeq:tasks:cancel"}, nil), unknown, unknown},
		"an administrator of another tenant":       {s.AdminToken("tenant-b"), unknown, unknown},
		"a binding of another tenant's same topic": {binding("Publish", "tenant-b", reserved), unknown, unknown},
	} {
		for command, refusal := range map[string]*domain.Error{ordinary: tc.ordinary, reserved: tc.reserved} {
			t.Run(name+", "+command, func(t *testing.T) {
				s.T = t
				id := s.CreateTask(owner, command)
				read := func() suite.ApiResult { return s.Call(http.MethodGet, "/v1/codeq/tasks/"+id, owner, nil) }
				before := read()
				r := s.Call(http.MethodPost, suite.PathCancel(id), tc.token, nil)
				if refusal == nil {
					s.Expect(r, http.StatusOK, "", "cancel")
					if after := read(); after.Body["status"] != "CANCELLED" || after.Raw != r.Raw {
						t.Fatalf("the answer is %s and the task %s, want both CANCELLED", r.Raw, after.Raw)
					}
					return
				}
				if r.Body["error"] != refusal.Code {
					t.Fatalf("answered %d %s, want %s", r.Status, r.Raw, refusal.Code)
				}
				if after := read(); after.Raw != before.Raw {
					t.Fatalf("a refused cancel changed the task:\n before %s\n after  %s", before.Raw, after.Raw)
				}
			})
		}
	}
}

// TestACancelAndAClaimForTheSameTask: one of the two comes first. Either the
// task ends while it waits and no worker gets it, or the worker has it and is
// told. No task is lost and none is delivered once it is CANCELLED.
func TestACancelAndAClaimForTheSameTask(t *testing.T) {
	t.Parallel()
	const command = "cancel-race"
	s := suite.New(t)
	producer := s.ProducerToken("local-tenant")
	send := func(path, token string, body map[string]any) <-chan suite.ApiResult {
		answer := make(chan suite.ApiResult, 1)
		go func() {
			defer close(answer)
			answer <- s.Call(http.MethodPost, path, token, body)
		}()
		return answer
	}
	for i := range 60 {
		id := accountedTask(s, command, nil)
		var claims, cancels <-chan suite.ApiResult
		claim := func() {
			claims = send("/v1/codeq/tasks/claim", suite.StaticWorker, map[string]any{"commands": []string{command}})
		}
		cancel := func() {
			cancels = send(suite.PathCancel(id), producer, map[string]any{"reason": "the user closed the export"})
		}
		if i%2 == 0 {
			claim()
			cancel()
		} else {
			cancel()
			claim()
		}
		claimed, cancelled := <-claims, <-cancels
		s.Expect(cancelled, http.StatusOK, "", "cancel")
		delivered := claimed.Status == http.StatusOK && claimed.Body["id"] == id
		if !delivered && claimed.Status != http.StatusNoContent {
			t.Fatalf("round %d: the claim is answered %d %s", i, claimed.Status, claimed.Raw)
		}
		if delivered != (cancelled.Body["status"] == "IN_PROGRESS") {
			t.Fatalf("round %d: the worker was answered %d %s and the producer %s", i, claimed.Status, claimed.Raw, cancelled.Raw)
		}
		if delivered {
			giveBack(s, "abandon", id, nil, `{"status":"cancelled"}`)
		}
		if task := read(s, id); task["status"] != "CANCELLED" {
			t.Fatalf("round %d: the task is %v", i, task)
		}
	}
	expectNothingWaits(s, command, 0)
}

// TestTheWorkerStreamTellsOfACancel: every stream of the worker that holds the
// task is told at once, and nobody else, not even a worker of another tenant
// that goes by the same name.
func TestTheWorkerStreamTellsOfACancel(t *testing.T) {
	t.Parallel()
	const command, exporter = "cancel-stream", "exporter"
	s := suite.New(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	open := func(token string) workerv1.WorkerStream_StreamClient {
		t.Helper()
		stream, _, err := s.StreamAs(ctx, token, "")
		if err != nil {
			t.Fatal(err)
		}
		// The answer shows that the server listens to the stream, and so
		// that it knows of it.
		if ack := s.WorkerAnswer(stream, heartbeatEvent("no-such-task")).GetHeartbeatAck(); ack.GetRefusal().GetCode() != domain.ErrTaskNotFound.Code {
			t.Fatalf("a heartbeat for no task answers %v", ack)
		}
		return stream
	}
	worker := s.WorkerToken("tenant-a", exporter)
	holder, second := open(worker), open(worker)
	strangers := map[string]workerv1.WorkerStream_StreamClient{
		"another worker of the tenant":            open(s.WorkerToken("tenant-a", "another")),
		"a worker of the same name in a tenant B": open(s.WorkerToken("tenant-b", exporter)),
	}

	id := s.CreateTask(s.ProducerToken("tenant-a"), command)
	ready := &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{Commands: []string{command}, LeaseSeconds: 60}}}
	if got := s.WorkerAnswer(holder, ready).GetTask().GetTask().GetId(); got != id {
		t.Fatalf("the stream got task %q, want %s", got, id)
	}
	r := s.Call(http.MethodPost, suite.PathCancel(id), s.ProducerToken("tenant-a"), map[string]any{"reason": "the user closed the export"})
	s.Expect(r, http.StatusOK, "", "cancel")

	for name, stream := range map[string]workerv1.WorkerStream_StreamClient{"the holder": holder, "the holder's other stream": second} {
		event, err := stream.Recv()
		if err != nil || event.GetTaskCancel().GetTaskId() != id || event.GetTaskCancel().GetReason() != "the user closed the export" {
			t.Fatalf("%s hears %v, %v; want the cancel of %s", name, event, err, id)
		}
	}
	// A stream keeps its order, so whatever the cancel sent would come before
	// the answer to a heartbeat that follows it.
	for name, stream := range strangers {
		if err := stream.Send(heartbeatEvent("no-such-task")); err != nil {
			t.Fatal(err)
		}
		if event, err := stream.Recv(); err != nil || event.GetHeartbeatAck() == nil {
			t.Errorf("%s hears %v, %v", name, event, err)
		}
	}

	if ack := s.WorkerAnswer(holder, heartbeatEvent(id)).GetHeartbeatAck(); !ack.GetOk() || !ack.GetCancelRequested() {
		t.Errorf("the heartbeat of a cancelled task answers %v", ack)
	}
	if ack := s.WorkerAnswer(holder, cancelledEvent(id)).GetResultAck(); !ack.GetOk() {
		t.Errorf("the CANCELLED result answers %v", ack)
	}
	if task := s.Call(http.MethodGet, "/v1/codeq/tasks/"+id, worker, nil); task.Body["status"] != "CANCELLED" || task.Body["error"] != "the user closed the export" {
		t.Errorf("the task is %s", task.Raw)
	}
}

// TestACancelledTaskWithADeadlineLeavesNothing: on a topic with absolute expiry a
// cancelled task is gone like an acknowledged one (ADR 0012). The answer and the
// callback are the last of it, and its ID can be used again.
func TestACancelledTaskWithADeadlineLeavesNothing(t *testing.T) {
	t.Parallel()
	hooks, hookURL := newCallbacks(t)
	s := suite.New(t, true)
	policy := map[string]any{"priorityTiers": []int{0}, "maxAttempts": 100, "deadLetterTopicRef": logsTestDLQ, "retentionSeconds": 3600, "absoluteExpiry": true}
	s.Expect(s.Call(http.MethodPut, "/v1/codeq/admin/topics/"+logsTestTopic, s.AdminToken("acme"), policy), http.StatusCreated, "", "absolute policy")
	producer := s.ScopedToken("acme", nil, []string{logsTestTopic})
	worker := s.WorkerToken("acme", "logs-worker", logsTestTopic)
	const id = "logs-cancelled" // the same one each time
	work := func(action string, body map[string]any) func() {
		return func() {
			t.Helper()
			s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/"+action, worker, body), http.StatusOK, "", action)
		}
	}
	for name, end := range map[string]func(){
		"while it waits":     nil,
		"a CANCELLED result": work("result", map[string]any{"status": "CANCELLED"}),
		"a nack":             work("nack", map[string]any{"delaySeconds": 0}),
	} {
		created := s.Call(http.MethodPost, "/v1/codeq/tasks", producer, map[string]any{
			"command": logsTestTopic, "payload": 1, "taskId": id, "webhook": hookURL,
			"expiresAt": time.Now().Add(30 * time.Minute).UTC().Format(time.RFC3339Nano),
		})
		s.Expect(created, http.StatusAccepted, "", name+", create")
		want := "CANCELLED"
		if end != nil {
			want = "IN_PROGRESS"
			s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/claim", worker, map[string]any{"commands": []string{logsTestTopic}}), http.StatusOK, "", name+", claim")
		}
		cancelled := s.Call(http.MethodPost, suite.PathCancel(id), producer, map[string]any{"reason": "the user closed the export"})
		s.Expect(cancelled, http.StatusOK, "", name+", cancel")
		if cancelled.Body["status"] != want {
			t.Fatalf("%s: the cancel answers %s, want the task %s", name, cancelled.Raw, want)
		}
		if end != nil {
			end()
		}
		if got := hooks.Wait(t, id, wait.DefaultTimeout); suite.TaskTold(got)["status"] != "CANCELLED" || got["error"] != "the user closed the export" {
			t.Errorf("%s: the callback says %v", name, got)
		}
		s.Expect(s.Call(http.MethodGet, "/v1/codeq/tasks/"+id, producer, nil), http.StatusNotFound, domain.ErrTaskNotFound.Code, name+", read")
		s.Expect(s.Call(http.MethodGet, "/v1/codeq/tasks/"+id+"/result", producer, nil), http.StatusNotFound, domain.ErrTaskNotFound.Code, name+", read the result")
		s.Expect(s.Call(http.MethodPost, suite.PathCancel(id), producer, nil), http.StatusNotFound, domain.ErrTaskNotFound.Code, name+", cancel again")
		s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/claim", worker, map[string]any{"commands": []string{logsTestTopic}}), http.StatusNoContent, "", name+", claim after the end")
	}
}
