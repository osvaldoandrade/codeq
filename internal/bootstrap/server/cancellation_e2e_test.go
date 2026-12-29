package server

import (
	"cmp"
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// ADR 0019 through the production server: a producer withdraws a task.
// cancellation_raft_test.go does the same in a cluster. The requests the route
// refuses are in error_contract_e2e_test.go, and what another tenant learns is
// in the conformance suite.

const (
	withdrawn            = "the user closed the export"
	statusCancelled      = string(domain.StatusCancelled)
	statusInProgress     = string(domain.StatusInProgress)
	keyCancelRequested   = "cancelRequested"
	keyCancelRequestedAt = "cancelRequestedAt"
	keyCancelReason      = "cancelReason"
	suiteTenant          = "local-tenant" // of the static tokens
)

func pathCancel(id string) string { return pathTasks + "/" + id + "/cancel" }

// withdraw cancels the task id as a producer of its tenant and returns the
// answer.
func (s *bindingSuite) withdraw(id, reason string) apiResult {
	s.t.Helper()
	r := s.call(http.MethodPost, pathCancel(id), s.producerToken(suiteTenant), map[string]any{keyReason: reason})
	s.expect(r, http.StatusOK, "", "cancel")
	return r
}

// expectEnd holds what the task id, its result and its callback say to status
// and to the error text. The callback names the time of the result, or the moment
// after it at which the store took the result.
func (s *bindingSuite) expectEnd(hooks *captureSink, id, status, text string) {
	s.t.Helper()
	result := s.call(http.MethodGet, pathTasks+"/"+id+"/result", staticProducerTok, nil)
	s.expect(result, http.StatusOK, "", "read the result")
	record, _ := result.body[keyResult].(map[string]any)
	task, told := s.read(id), hooks.wait(s.t, id, wait.DefaultTimeout)
	for what, got := range map[string]struct{ status, text any }{
		"task":     {task[keyStatus], task[keyError]},
		"result":   {record[keyStatus], record[keyError]},
		"callback": {taskTold(told)[keyStatus], told[keyError]},
	} {
		if said, _ := got.text.(string); got.status != status || said != text {
			s.t.Errorf("the %s says %v, want %s with the error %q", what, got, status, text)
		}
	}
	completed, occurred := timeIn(s.t, record["completedAt"]), timeIn(s.t, told["occurredAt"])
	if occurred.Before(completed) || occurred.After(time.Now()) {
		s.t.Errorf("the task ended at %v by its result, and at %v by its callback", completed, occurred)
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
func (s *bindingSuite) expectNothingWaits(command string, deadLetters int) {
	s.t.Helper()
	stats := s.call(http.MethodGet, pathAdminQueues+"/"+command, staticProducerTok, nil)
	s.expect(stats, http.StatusOK, "", "queue counters")
	for state, want := range map[string]int{"ready": 0, "delayed": 0, "inProgress": 0, "dlq": deadLetters} {
		if stats.body[state] != float64(want) {
			s.t.Errorf("queue counters %s, want %d %s", stats.raw, want, state)
		}
	}
	claim := s.call(http.MethodPost, pathClaim, staticWorkerTok, map[string]any{keyCommands: []string{command}})
	s.expect(claim, http.StatusNoContent, "", "claim after the end")
}

func newCallbacks(t *testing.T) (hooks *captureSink, url string) {
	t.Helper()
	hooks = newCaptureSink()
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
	s := newBindingSuite(t)
	var commands []string
	for command, tc := range map[string]struct {
		identity string // what the create names the task by
		delay    int    // of the create, in seconds
		giveBack bool   // a worker had the task and gave it back
	}{
		"cancel-ready":       {identity: fwdTaskID},
		"cancel-delayed":     {identity: fwdTaskID, delay: 1},
		"cancel-given-back":  {identity: fwdTaskID, giveBack: true},
		"cancel-ready-key":   {identity: byKey},
		"cancel-delayed-key": {identity: byKey, delay: 1},
	} {
		t.Run(command, func(t *testing.T) {
			s.t = t
			commands = append(commands, command)
			create := func() (string, apiResult) {
				t.Helper()
				r := s.call(http.MethodPost, pathTasks, staticProducerTok, map[string]any{
					keyCommand: command, keyPayload: 1, tc.identity: command, fwdDelay: tc.delay, keyWebhook: hookURL,
				})
				s.expect(r, http.StatusAccepted, "", "create")
				id, _ := r.body[keyID].(string)
				return id, r
			}
			cancelled := `codeq_task_cancelled_total{command="` + command + `",phase="waiting"}`
			before := s.metric(cancelled)
			id, _ := create()
			if tc.giveBack {
				s.deliver(command, id, 1, 0)
				s.giveBack("nack", id, map[string]any{fwdDelay: 1}, `{"status":"requeued","delaySeconds":1}`)
			}
			if again, r := create(); again != id {
				t.Fatalf("a second create made another task: %s", r.raw)
			}

			first := s.withdraw(id, withdrawn)
			if first.body[keyStatus] != statusCancelled || first.body[keyError] != withdrawn || first.body[keyCancelRequestedAt] != nil {
				t.Fatalf("the answer is %s, want the task CANCELLED", first.raw)
			}
			s.expectEnd(hooks, id, statusCancelled, withdrawn)
			s.expectNothingWaits(command, 0)
			if again := s.withdraw(id, "another reason"); again.raw != first.raw {
				t.Errorf("a repeated cancel answers\n %s, want\n %s", again.raw, first.raw)
			}
			if n := s.metric(cancelled) - before; n != 1 {
				t.Errorf("counted %v cancelled tasks, want 1", n)
			}

			switch next, r := create(); {
			case tc.identity == fwdTaskID && (next != id || r.body[keyStatus] != statusCancelled):
				t.Errorf("a create under the ID of the task answers %s, want the cancelled task", r.raw)
			case tc.identity == byKey && next == id:
				t.Error("the cancelled task still holds its deduplication key")
			case tc.identity == byKey:
				s.withdraw(next, "")
			}
		})
	}
	// By the time this claim gives up every delay is over.
	s.t = t
	late := s.call(http.MethodPost, pathClaim, staticWorkerTok, map[string]any{keyCommands: commands, "waitSeconds": 2})
	s.expect(late, http.StatusNoContent, "", "claim after the delays")
}

// TestNoCancelBelowItsClusterVersion: a server that is held at the version of the
// previous release, so that it can go back, writes nothing which that release does
// not know. It refuses a cancel and says what it waits for, and the task goes its
// way.
func TestNoCancelBelowItsClusterVersion(t *testing.T) {
	const command = "cancel-held-back"
	s := newBindingSuiteWith(t, pinAt(int(clusterversion.Cancellation.Since())-1))
	id := s.accountedTask(command, nil)
	path := pathTasks + "/" + id
	before := s.call(http.MethodGet, path, staticProducerTok, nil)
	refused := s.call(http.MethodPost, pathCancel(id), s.producerToken(suiteTenant), nil)
	s.expect(refused, http.StatusServiceUnavailable, domain.ErrFeatureUnavailable.Code, "cancel")
	if message, _ := refused.body["message"].(string); !strings.Contains(message, "cancellation needs cluster version 2 and the cluster is at 1") {
		t.Errorf("the refusal says %q, want what it waits for", message)
	}
	if after := s.call(http.MethodGet, path, staticProducerTok, nil); after.raw != before.raw {
		t.Fatalf("a refused cancel changed the task:\n before %s\n after  %s", before.raw, after.raw)
	}
	s.deliver(command, id, 1, 0)
}

// workerAnswer sends ev on a worker stream and returns the answer. The stream
// belongs to the worker whose tasks are cancelled, so it hears of that too.
func (s *bindingSuite) workerAnswer(stream workerv1.WorkerStream_StreamClient, ev *workerv1.WorkerEvent) *workerv1.ServerEvent {
	s.t.Helper()
	if err := stream.Send(ev); err != nil {
		s.t.Fatalf("send %v: %v", ev, err)
	}
	for {
		answer, err := stream.Recv()
		if err != nil {
			s.t.Fatalf("no answer to %v: %v", ev, err)
		}
		if answer.GetTaskCancel() == nil {
			return answer
		}
	}
}

// deliveryEnd is a way in which the delivery of a cancelled task ends, and what
// becomes of the task.
type deliveryEnd struct {
	by           func(id string)
	status, text string
}

// deliveryEnds are the rows of the table of ADR 0019, over HTTP and on the
// worker stream.
func (s *bindingSuite) deliveryEnds(stream workerv1.WorkerStream_StreamClient) map[string]deliveryEnd {
	result := func(body map[string]any) func(string) {
		return func(id string) {
			s.t.Helper()
			s.expect(s.call(http.MethodPost, pathTasks+"/"+id+"/result", staticWorkerTok, body), http.StatusOK, "", "result")
		}
	}
	batch := func(id string) {
		s.t.Helper()
		body := map[string]any{keyResults: []any{map[string]any{fwdTaskID: id, keyStatus: statusCancelled}}}
		if r := s.call(http.MethodPost, pathTasks+"/batch/results", staticWorkerTok, body); r.status != http.StatusOK || r.body[keyResults].([]any)[0].(map[string]any)[keyError] != nil {
			s.t.Fatalf("batch of results: %d %s", r.status, r.raw)
		}
	}
	giveBack := func(action string, body map[string]any, want string) func(string) {
		return func(id string) { s.t.Helper(); s.giveBack(action, id, body, want) }
	}
	accepted := func(event func(id string) *workerv1.WorkerEvent, ok func(*workerv1.ServerEvent) bool) func(string) {
		return func(id string) {
			s.t.Helper()
			if answer := s.workerAnswer(stream, event(id)); !ok(answer) {
				s.t.Fatalf("the stream answers %v", answer)
			}
		}
	}
	return map[string]deliveryEnd{
		"cancel-by-result":      {result(map[string]any{keyStatus: statusCancelled}), statusCancelled, withdrawn},
		"cancel-by-own-error":   {result(map[string]any{keyStatus: statusCancelled, keyError: "stopped at row 7"}), statusCancelled, "stopped at row 7"},
		"cancel-by-batch":       {batch, statusCancelled, withdrawn},
		"cancel-then-complete":  {result(map[string]any{keyStatus: statusCompleted, keyResult: okResult}), statusCompleted, ""},
		"cancel-then-fail":      {result(map[string]any{keyStatus: statusFailed, keyError: "no such row"}), statusFailed, "no such row"},
		"cancel-by-nack":        {giveBack("nack", map[string]any{fwdDelay: 5, keyReason: "busy"}, `{"status":"cancelled","delaySeconds":0}`), statusCancelled, withdrawn},
		"cancel-by-final-nack":  {giveBack("nack", map[string]any{"retryable": false, keyReason: "broken"}, `{"status":"cancelled","delaySeconds":0}`), statusCancelled, withdrawn},
		"cancel-by-defer":       {giveBack("defer", map[string]any{fwdDelay: 5, keyReason: "no license is free"}, `{"status":"cancelled","delaySeconds":0,"deferrals":0}`), statusCancelled, withdrawn},
		"cancel-by-abandon":     {giveBack("abandon", nil, `{"status":"cancelled"}`), statusCancelled, withdrawn},
		"cancel-by-lease-end":   {s.letLeaseEnd, statusCancelled, withdrawn},
		"cancel-stream-nack":    {accepted(nackEvent, func(e *workerv1.ServerEvent) bool { return e.GetNackAck().GetStatus() == "cancelled" }), statusCancelled, withdrawn},
		"cancel-stream-defer":   {accepted(deferEvent, func(e *workerv1.ServerEvent) bool { return e.GetDeferAck().GetStatus() == "cancelled" }), statusCancelled, withdrawn},
		"cancel-stream-abandon": {accepted(abandonEvent, func(e *workerv1.ServerEvent) bool { return e.GetAbandonAck().GetOk() }), statusCancelled, withdrawn},
		"cancel-stream-result":  {accepted(cancelledEvent, func(e *workerv1.ServerEvent) bool { return e.GetResultAck().GetOk() }), statusCancelled, withdrawn},
		"cancel-stream-batch":   {accepted(cancelledBatchEvent, func(e *workerv1.ServerEvent) bool { return e.GetResultAckBatch().GetAcks()[0].GetOk() }), statusCancelled, withdrawn},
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
	return &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Result{Result: &workerv1.Result{TaskId: id, Status: statusCancelled}}}
}

func cancelledBatchEvent(id string) *workerv1.WorkerEvent {
	return &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_ResultBatch{ResultBatch: &workerv1.ResultBatch{Results: []*workerv1.Result{{TaskId: id, Status: statusCancelled}}}}}
}

// letLeaseEnd shortens the lease on the task id and waits until the server has
// noticed its end.
func (s *bindingSuite) letLeaseEnd(id string) {
	s.t.Helper()
	s.expect(s.call(http.MethodPost, pathTasks+"/"+id+"/heartbeat", staticWorkerTok, map[string]any{fwdExtend: 1}), http.StatusOK, "", "a short lease")
	wait.Until(s.t, wait.DefaultTimeout, "the end of the lease", func() bool { return s.read(id)[keyStatus] != statusInProgress })
}

// TestHowACancelledDeliveryEnds is the table of ADR 0019. A worker holds the task
// and goes on holding it. It hears of the cancel with its next heartbeat and its
// next progress report, and then ends the delivery in one of the ways there are.
func TestHowACancelledDeliveryEnds(t *testing.T) {
	t.Parallel()
	hooks, hookURL := newCallbacks(t)
	s := newBindingSuite(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The cases share the stream, and each one has two minutes. On a slow machine all of
	// them together take longer than that.
	limit := time.AfterFunc(2*time.Minute, cancel)
	defer limit.Stop()
	stream, _, err := s.streamAs(ctx, staticWorkerTok, "")
	if err != nil {
		t.Fatal(err)
	}
	for command, end := range s.deliveryEnds(stream) {
		t.Run(command, func(t *testing.T) {
			s.t = t
			limit.Reset(2 * time.Minute)
			counter := `codeq_task_cancelled_total{command="` + command + `",phase="in_progress"}`
			before := s.metric(counter)
			id := s.accountedTask(command, map[string]any{keyWebhook: hookURL})
			s.deliver(command, id, 1, 0)
			held := s.read(id)

			asked := s.withdraw(id, withdrawn).body
			if asked[keyStatus] != statusInProgress || asked[keyCancelRequestedAt] == nil || asked[keyCancelReason] != withdrawn {
				t.Fatalf("the answer is %v, want the request on a task in progress", asked)
			}
			if asked["leaseUntil"] != held["leaseUntil"] || asked["workerId"] != held["workerId"] {
				t.Fatalf("the cancel changed the lease: %v, before %v", asked, held)
			}
			if again := s.withdraw(id, "another reason").body; again[keyCancelReason] != withdrawn || again[keyCancelRequestedAt] != asked[keyCancelRequestedAt] {
				t.Fatalf("a repeated cancel changed the request: %v, before %v", again, asked)
			}
			for action, body := range map[string]map[string]any{"heartbeat": {fwdExtend: 60}, keyProgress: {keyProgress: 50}} {
				r := s.call(http.MethodPost, pathTasks+"/"+id+"/"+action, staticWorkerTok, body)
				if s.expect(r, http.StatusOK, "", action); r.body[keyCancelRequested] != true {
					t.Fatalf("a %s answers %s, want the cancel request in it", action, r.raw)
				}
			}

			end.by(id)
			s.expectEnd(hooks, id, end.status, end.text)
			attempts, _ := s.read(id)["attemptLog"].([]any)
			last, _ := attempts[len(attempts)-1].(map[string]any)
			if why, _ := last[keyError].(string); why != cmp.Or(whyItCameBack[command], end.text) {
				t.Errorf("the attempt ended with %q; want the reason of the worker, or else %q", why, end.text)
			}
			deadLetters, cancelled := 0, 1
			if end.status == statusFailed {
				deadLetters = 1
			}
			if end.status != statusCancelled {
				cancelled = 0
			}
			s.expectNothingWaits(command, deadLetters)
			if n := s.metric(counter) - before; n != float64(cancelled) {
				t.Errorf("counted %v cancelled tasks, want %d", n, cancelled)
			}
		})
	}
}

// TestACancelledTaskGivesUpItsPlace under the limit of its queue when its delivery
// ends, and that wakes the claim that waits for the next task. The cancel alone
// makes no room: a worker still has the task.
func TestACancelledTaskGivesUpItsPlace(t *testing.T) {
	s := startWakeupServer(t, 1)
	s.limitQueue(t, limitedQueue, map[string]any{keyMaxConsumers: 1})
	waits := s.fill(t, limitedQueue, 4)
	held := s.take(t, limitedQueue)
	for _, end := range []struct {
		how  string
		body map[string]any
	}{
		{"result", map[string]any{keyStatus: statusCancelled}},
		{"nack", map[string]any{fwdDelay: 5}},
		{"abandon", nil},
	} {
		waits = slices.DeleteFunc(waits, func(id string) bool { return id == held })
		next := s.longPoll(t, 20, limitedQueue)
		if r := s.call(t, http.MethodPost, pathCancel(held), nil); r.status != http.StatusOK || r.body[keyStatus] != statusInProgress {
			t.Fatalf("cancel: status %d, %s; want the task in progress", r.status, r.raw)
		}
		s.expectStats(t, limitedQueue, map[string]any{keyReady: len(waits), keyInProgress: 1, keyInFlight: 1, keyMaxInFlight: 1})
		s.settle(t, held, end.how, end.body)
		held = requireDelivered(t, next, waits...)
	}
	s.expectStats(t, limitedQueue, map[string]any{keyReady: 0, "delayed": 0, keyInProgress: 1, keyInFlight: 1})
}

// TestAWaiterForTheResultHearsOfTheCancel: a producer that waits for the result
// is answered as soon as there will be no other, with a task that waits and with
// one whose worker lets go of it.
func TestAWaiterForTheResultHearsOfTheCancel(t *testing.T) {
	const command = "cancel-awaited"
	s := newBindingSuite(t)
	for _, deliver := range []bool{false, true} {
		id := s.accountedTask(command, nil)
		if deliver {
			s.deliver(command, id, 1, 0)
		}
		answer := make(chan apiResult, 1)
		go func() {
			defer close(answer)
			answer <- s.call(http.MethodGet, pathTasks+"/"+id+"/result?waitSeconds=30", staticProducerTok, nil)
		}()
		s.withdraw(id, withdrawn)
		if deliver {
			s.giveBack("abandon", id, nil, `{"status":"cancelled"}`)
		}
		got := <-answer
		s.expect(got, http.StatusOK, "", "wait for the result")
		if record, _ := got.body[keyResult].(map[string]any); record[keyStatus] != statusCancelled || record[keyError] != withdrawn {
			t.Errorf("the waiter was answered %s", got.raw)
		}
	}
}

// TestWhoMayCancelATask: whoever may create a task may cancel it. The scope
// codeq:tasks:cancel and an administrator of the tenant reach every command, and
// a binding-scoped token its own topic. Nobody reaches another tenant.
func TestWhoMayCancelATask(t *testing.T) {
	const ordinary, reserved = "cancel-ordinary", "cf-cancel"
	s := newBindingSuite(t)
	owner := s.scopedToken(isoTenantA, nil, []string{reserved})
	binding := func(policy, tenant, topic string) string { return s.bindingToken(policy, tenant, topic, "pod-1", nil) }
	mayNot, unknown := domain.ErrEventTypeNotAllowed, domain.ErrTaskNotFound
	for name, tc := range map[string]struct {
		token              string
		ordinary, reserved *domain.Error
	}{
		"a producer":                               {s.producerToken(isoTenantA), nil, mayNot},
		"a producer with the wildcard":             {s.scopedToken(isoTenantA, nil, []string{"*"}), nil, mayNot},
		"a producer that names the command":        {owner, nil, nil},
		"codeq:tasks:cancel":                       {s.scopedToken(isoTenantA, []string{auth.ScopeTasksCancel}, nil), nil, nil},
		"an administrator":                         {s.adminToken(isoTenantA), nil, nil},
		"another scope":                            {s.scopedToken(isoTenantA, []string{auth.ScopeDLQManage}, nil), nil, mayNot},
		"the topic controller":                     {s.scopedToken(isoTenantA, []string{auth.ScopeTopicsManage}, nil), domain.ErrForbidden, domain.ErrForbidden},
		"a binding of the topic":                   {binding(policyPublish, isoTenantA, reserved), unknown, nil},
		"a binding of another topic":               {binding(policyPublish, isoTenantA, "cf-other"), unknown, unknown},
		"a binding that subscribes":                {binding(policySubscribe, isoTenantA, reserved), domain.ErrUnauthorized, domain.ErrUnauthorized},
		"a producer of another tenant":             {s.scopedToken(isoTenantB, nil, []string{reserved}), unknown, unknown},
		"codeq:tasks:cancel of another tenant":     {s.scopedToken(isoTenantB, []string{auth.ScopeTasksCancel}, nil), unknown, unknown},
		"an administrator of another tenant":       {s.adminToken(isoTenantB), unknown, unknown},
		"a binding of another tenant's same topic": {binding(policyPublish, isoTenantB, reserved), unknown, unknown},
	} {
		for command, refusal := range map[string]*domain.Error{ordinary: tc.ordinary, reserved: tc.reserved} {
			t.Run(name+", "+command, func(t *testing.T) {
				s.t = t
				id := s.createTask(owner, command)
				read := func() apiResult { return s.call(http.MethodGet, pathTasks+"/"+id, owner, nil) }
				before := read()
				r := s.call(http.MethodPost, pathCancel(id), tc.token, nil)
				if refusal == nil {
					s.expect(r, http.StatusOK, "", "cancel")
					if after := read(); after.body[keyStatus] != statusCancelled || after.raw != r.raw {
						t.Fatalf("the answer is %s and the task %s, want both CANCELLED", r.raw, after.raw)
					}
					return
				}
				if r.body[keyError] != refusal.Code {
					t.Fatalf("answered %d %s, want %s", r.status, r.raw, refusal.Code)
				}
				if after := read(); after.raw != before.raw {
					t.Fatalf("a refused cancel changed the task:\n before %s\n after  %s", before.raw, after.raw)
				}
			})
		}
	}
}

// TestACancelAndAClaimForTheSameTask: one of the two comes first. Either the
// task ends while it waits and no worker gets it, or the worker has it and is
// told. No task is lost and none is delivered once it is CANCELLED.
func TestACancelAndAClaimForTheSameTask(t *testing.T) {
	const command = "cancel-race"
	s := newBindingSuite(t)
	producer := s.producerToken(suiteTenant)
	send := func(path, token string, body map[string]any) <-chan apiResult {
		answer := make(chan apiResult, 1)
		go func() {
			defer close(answer)
			answer <- s.call(http.MethodPost, path, token, body)
		}()
		return answer
	}
	for i := range 60 {
		id := s.accountedTask(command, nil)
		var claims, cancels <-chan apiResult
		claim := func() {
			claims = send(pathClaim, staticWorkerTok, map[string]any{keyCommands: []string{command}})
		}
		cancel := func() { cancels = send(pathCancel(id), producer, map[string]any{keyReason: withdrawn}) }
		if i%2 == 0 {
			claim()
			cancel()
		} else {
			cancel()
			claim()
		}
		claimed, cancelled := <-claims, <-cancels
		s.expect(cancelled, http.StatusOK, "", "cancel")
		delivered := claimed.status == http.StatusOK && claimed.body[keyID] == id
		if !delivered && claimed.status != http.StatusNoContent {
			t.Fatalf("round %d: the claim is answered %d %s", i, claimed.status, claimed.raw)
		}
		if delivered != (cancelled.body[keyStatus] == statusInProgress) {
			t.Fatalf("round %d: the worker was answered %d %s and the producer %s", i, claimed.status, claimed.raw, cancelled.raw)
		}
		if delivered {
			s.giveBack("abandon", id, nil, `{"status":"cancelled"}`)
		}
		if task := s.read(id); task[keyStatus] != statusCancelled {
			t.Fatalf("round %d: the task is %v", i, task)
		}
	}
	s.expectNothingWaits(command, 0)
}

// TestTheWorkerStreamTellsOfACancel: every stream of the worker that holds the
// task is told at once, and nobody else, not even a worker of another tenant
// that goes by the same name.
func TestTheWorkerStreamTellsOfACancel(t *testing.T) {
	const command, exporter = "cancel-stream", "exporter"
	s := newBindingSuite(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	open := func(token string) workerv1.WorkerStream_StreamClient {
		t.Helper()
		stream, _, err := s.streamAs(ctx, token, "")
		if err != nil {
			t.Fatal(err)
		}
		// The answer shows that the server listens to the stream, and so
		// that it knows of it.
		if ack := s.workerAnswer(stream, heartbeatEvent("no-such-task")).GetHeartbeatAck(); ack.GetRefusal().GetCode() != domain.ErrTaskNotFound.Code {
			t.Fatalf("a heartbeat for no task answers %v", ack)
		}
		return stream
	}
	worker := s.workerToken(isoTenantA, exporter)
	holder, second := open(worker), open(worker)
	strangers := map[string]workerv1.WorkerStream_StreamClient{
		"another worker of the tenant":            open(s.workerToken(isoTenantA, "another")),
		"a worker of the same name in a tenant B": open(s.workerToken(isoTenantB, exporter)),
	}

	id := s.createTask(s.producerToken(isoTenantA), command)
	ready := &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{Commands: []string{command}, LeaseSeconds: 60}}}
	if got := s.workerAnswer(holder, ready).GetTask().GetTask().GetId(); got != id {
		t.Fatalf("the stream got task %q, want %s", got, id)
	}
	r := s.call(http.MethodPost, pathCancel(id), s.producerToken(isoTenantA), map[string]any{keyReason: withdrawn})
	s.expect(r, http.StatusOK, "", "cancel")

	for name, stream := range map[string]workerv1.WorkerStream_StreamClient{"the holder": holder, "the holder's other stream": second} {
		event, err := stream.Recv()
		if err != nil || event.GetTaskCancel().GetTaskId() != id || event.GetTaskCancel().GetReason() != withdrawn {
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

	if ack := s.workerAnswer(holder, heartbeatEvent(id)).GetHeartbeatAck(); !ack.GetOk() || !ack.GetCancelRequested() {
		t.Errorf("the heartbeat of a cancelled task answers %v", ack)
	}
	if ack := s.workerAnswer(holder, cancelledEvent(id)).GetResultAck(); !ack.GetOk() {
		t.Errorf("the CANCELLED result answers %v", ack)
	}
	if task := s.call(http.MethodGet, pathTasks+"/"+id, worker, nil); task.body[keyStatus] != statusCancelled || task.body[keyError] != withdrawn {
		t.Errorf("the task is %s", task.raw)
	}
}

// TestACancelledTaskWithADeadlineLeavesNothing: on a topic with absolute expiry a
// cancelled task is gone like an acknowledged one (ADR 0012). The answer and the
// callback are the last of it, and its ID can be used again.
func TestACancelledTaskWithADeadlineLeavesNothing(t *testing.T) {
	hooks, hookURL := newCallbacks(t)
	s := newBindingSuite(t, true)
	policy := map[string]any{logsPrioritiesKey: []int{0}, logsAttemptsKey: 100, logsDLQKey: logsTestDLQ, logsRetentionKey: 3600, logsAbsoluteFlag: true}
	s.expect(s.call(http.MethodPut, pathAdmin+"/topics/"+logsTestTopic, s.adminToken(tenantConveste), policy), http.StatusCreated, "", "absolute policy")
	producer := s.scopedToken(tenantConveste, nil, []string{logsTestTopic})
	worker := s.workerToken(tenantConveste, "logs-worker", logsTestTopic)
	const id = "logs-cancelled" // the same one each time
	work := func(action string, body map[string]any) func() {
		return func() {
			t.Helper()
			s.expect(s.call(http.MethodPost, pathTasks+"/"+id+"/"+action, worker, body), http.StatusOK, "", action)
		}
	}
	for name, end := range map[string]func(){
		"while it waits":     nil,
		"a CANCELLED result": work("result", map[string]any{keyStatus: statusCancelled}),
		"a nack":             work("nack", map[string]any{fwdDelay: 0}),
	} {
		created := s.call(http.MethodPost, pathTasks, producer, map[string]any{
			keyCommand: logsTestTopic, keyPayload: 1, fwdTaskID: id, keyWebhook: hookURL,
			logsExpiryKey: time.Now().Add(30 * time.Minute).UTC().Format(time.RFC3339Nano),
		})
		s.expect(created, http.StatusAccepted, "", name+", create")
		want := statusCancelled
		if end != nil {
			want = statusInProgress
			s.expect(s.call(http.MethodPost, pathClaim, worker, map[string]any{keyCommands: []string{logsTestTopic}}), http.StatusOK, "", name+", claim")
		}
		cancelled := s.call(http.MethodPost, pathCancel(id), producer, map[string]any{keyReason: withdrawn})
		s.expect(cancelled, http.StatusOK, "", name+", cancel")
		if cancelled.body[keyStatus] != want {
			t.Fatalf("%s: the cancel answers %s, want the task %s", name, cancelled.raw, want)
		}
		if end != nil {
			end()
		}
		if got := hooks.wait(t, id, wait.DefaultTimeout); taskTold(got)[keyStatus] != statusCancelled || got[keyError] != withdrawn {
			t.Errorf("%s: the callback says %v", name, got)
		}
		s.expect(s.call(http.MethodGet, pathTasks+"/"+id, producer, nil), http.StatusNotFound, domain.ErrTaskNotFound.Code, name+", read")
		s.expect(s.call(http.MethodGet, pathTasks+"/"+id+"/result", producer, nil), http.StatusNotFound, domain.ErrTaskNotFound.Code, name+", read the result")
		s.expect(s.call(http.MethodPost, pathCancel(id), producer, nil), http.StatusNotFound, domain.ErrTaskNotFound.Code, name+", cancel again")
		s.expect(s.call(http.MethodPost, pathClaim, worker, map[string]any{keyCommands: []string{logsTestTopic}}), http.StatusNoContent, "", name+", claim after the end")
	}
}
