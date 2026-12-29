package server

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// eventReceiver is the server of a producer. It answers every callback with the
// same status and keeps it. It fails the test for one that does not fit the OpenAPI
// document.
type eventReceiver struct {
	t      *testing.T
	url    string
	status atomic.Int32
	event  *openapi.Operation
	before atomic.Bool // the server sends what it did before there were events
	mu     sync.Mutex
	got    map[string][]arrival // by task ID
}

// arrival is a callback as it reached its receiver, and the answer it got.
type arrival struct {
	header http.Header
	raw    string
	body   map[string]any
	answer int
}

func newEventReceiver(t *testing.T, status int) *eventReceiver {
	t.Helper()
	r := &eventReceiver{t: t, event: openapi.API(t).Webhooks["taskEnded"], got: map[string][]arrival{}}
	r.answer(status)
	server := httptest.NewServer(r)
	t.Cleanup(server.Close)
	r.url = server.URL
	return r
}

func (r *eventReceiver) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		return // the server is gone, or the test has cut the connection
	}
	if err := r.event.CheckDelivery(req.Header, raw); err != nil && !r.before.Load() {
		r.t.Errorf("a callback does not fit api/openapi/codeq.v1.yaml: %v\n%v\n%s", err, req.Header, raw)
	}
	call := arrival{header: req.Header, raw: string(raw), answer: int(r.status.Load())}
	_ = json.Unmarshal(raw, &call.body)
	id, _ := taskTold(call.body)[keyID].(string)
	if id == "" {
		id, _ = call.body[fwdTaskID].(string) // below the version of the events
	}
	r.mu.Lock()
	r.got[id] = append(r.got[id], call)
	r.mu.Unlock()
	w.WriteHeader(call.answer)
}

// taskTold returns the task of the event in the body of a callback.
func taskTold(body map[string]any) map[string]any {
	task, _ := body[keyTask].(map[string]any)
	return task
}

// answer sets the status of the answers from now on.
func (r *eventReceiver) answer(status int) { r.status.Store(int32(status)) }

// of returns the callbacks for a task so far, in the order of their arrival.
func (r *eventReceiver) of(taskID string) []arrival {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.got[taskID])
}

// wait waits until n callbacks for a task have arrived and returns all of them.
func (r *eventReceiver) wait(t *testing.T, taskID string, n int) []arrival {
	t.Helper()
	wait.Until(t, wakeupTimeout, strconv.Itoa(n)+" callbacks for "+taskID, func() bool { return len(r.of(taskID)) >= n })
	return r.of(taskID)
}

// accepted returns the callbacks that their receiver has not refused.
func accepted(calls []arrival) []arrival {
	return slices.DeleteFunc(slices.Clone(calls), func(call arrival) bool { return call.answer >= http.StatusMultipleChoices })
}

func (a arrival) eventID() string { return a.header.Get("X-CodeQ-Event-Id") }

func (a arrival) attempt() int {
	n, _ := strconv.Atoi(a.header.Get("X-CodeQ-Delivery-Attempt"))
	return n
}

// expectSigned checks the signature of a callback as its receiver would.
func (a arrival) expectSigned(t *testing.T) {
	t.Helper()
	sentAt, err := strconv.ParseInt(a.header.Get("X-CodeQ-Timestamp"), 10, 64)
	if err != nil {
		t.Fatalf("the time of the signature: %v", err)
	}
	if _, want := callback.Sign(topicTestSecret, time.Unix(sentAt, 0), []byte(a.raw)); a.header.Get("X-CodeQ-Signature") != want {
		t.Errorf("the signature is %q, want %q", a.header.Get("X-CodeQ-Signature"), want)
	}
}

// expectFields checks some of the fields of an object.
func expectFields(t *testing.T, what string, got, want map[string]any) {
	t.Helper()
	for field, value := range want {
		if n, isInt := value.(int); isInt {
			value = float64(n)
		}
		if got[field] != value {
			t.Errorf("%s: %s is %v, want %v", what, field, got[field], value)
		}
	}
}

// noLimit leaves it to the window how often a callback is sent, as the default does.
const noLimit = 0

// tellsReceivers makes a server call the receivers of a test, and try each
// callback as often as given.
func tellsReceivers(attempts int) func(*config.Config) {
	return func(cfg *config.Config) {
		cfg.Webhooks = localReceivers()
		cfg.ResultWebhookMaxAttempts = attempts
	}
}

// nextDelivery returns whether one callback of a command has been delivered since
// the call. The counters belong to the process, so they also have what a test did
// when it ran before.
func (s *wakeupServer) nextDelivery(t *testing.T, command string) func() bool {
	t.Helper()
	series := `codeq_webhook_deliveries_total{command="` + command + `",kind="task_result",outcome="success"}`
	before := s.metric(t, series)
	return func() bool { return s.metric(t, series) == before+1 }
}

// TestACallbackIsAnEventE2E: the receiver refuses the callback of a completed task
// and gets it again, byte for byte and under the same ID.
func TestACallbackIsAnEventE2E(t *testing.T) {
	const command = "event-of-a-task"
	s := startWakeupServerAt(t, t.TempDir(), 2, tellsReceivers(noLimit))
	hook := newEventReceiver(t, http.StatusServiceUnavailable)
	id := s.create(t, map[string]any{keyCommand: command, keyWebhook: hook.url, keyMetadata: map[string]string{"owner": "billing"}})
	s.take(t, command)
	s.settle(t, id, "result", map[string]any{keyStatus: statusCompleted, keyResult: json.RawMessage(`{"total":9007199254740993}`)})

	first := hook.wait(t, id, 1)[0]
	delivered := s.nextDelivery(t, command)
	hook.answer(http.StatusNoContent)
	wait.Until(t, wakeupTimeout, "the callback to be delivered", delivered)
	all := hook.of(id)
	if len(all) < 2 {
		t.Fatalf("the receiver has refused the callback and got it %d times", len(all))
	}
	for i, call := range all {
		if call.raw != first.raw || call.eventID() != first.eventID() || call.attempt() != i+1 {
			t.Errorf("attempt %d of %s:\n%s\nthe first one, %s:\n%s", call.attempt(), call.eventID(), call.raw, first.eventID(), first.raw)
		}
		call.expectSigned(t)
	}
	expectFields(t, "the event", first.body, map[string]any{
		keyID: first.eventID(), "type": string(callback.TaskCompleted), "tenantId": "dev-tenant", keyError: "",
	})
	task := taskTold(first.body)
	expectFields(t, "the task of the event", task, map[string]any{
		keyID: id, keyCommand: command, keyStatus: statusCompleted, keyAttempts: 1, keyDeferrals: 0,
	})
	if metadata, _ := task[keyMetadata].(map[string]any); metadata["owner"] != "billing" {
		t.Errorf("the metadata of the event is %v", task[keyMetadata])
	}
	if !strings.Contains(first.raw, `"result":{"total":9007199254740993}`) {
		t.Errorf("the event does not have the result as the worker sent it: %s", first.raw)
	}
}

// TestAPendingCallbackOutlivesARestartE2E: the server stops while it owes a
// callback. The next one knows of it from its store and delivers it, as the same
// event.
//
// The gauges it reads are those of the process, and every application in a process
// writes them every 15 seconds. So the test has a process of its own: beside one
// that another test has left running, it would read the count of that one.
func TestAPendingCallbackOutlivesARestartE2E(t *testing.T) {
	if inOwnProcess(t) {
		return
	}
	const command = "event-after-a-restart"
	dir := t.TempDir()
	s := startWakeupServerAt(t, dir, 1, tellsReceivers(noLimit))
	hook := newEventReceiver(t, http.StatusServiceUnavailable)
	id := s.create(t, map[string]any{keyCommand: command, keyWebhook: hook.url})
	s.take(t, command)
	s.complete(t, id)
	first := hook.wait(t, id, 1)[0]
	s.stop()

	s = startWakeupServerAt(t, dir, 1, tellsReceivers(noLimit))
	wait.Until(t, wakeupTimeout, "the server to count the callback it owes", func() bool {
		return s.metric(t, `codeq_callbacks{shard="0",state="pending"}`) == 1 && s.metric(t, `codeq_callback_oldest_pending_age_seconds{shard="0"}`) > 0
	})
	delivered := s.nextDelivery(t, command)
	hook.answer(http.StatusNoContent)
	wait.Until(t, wakeupTimeout, "the callback to be delivered", delivered)
	all := hook.of(id)
	last := all[len(all)-1]
	if last.raw != first.raw || last.eventID() != first.eventID() || last.attempt() < 2 {
		t.Errorf("after the restart the receiver got %s as attempt %d:\n%s\nand before %s:\n%s",
			last.eventID(), last.attempt(), last.raw, first.eventID(), first.raw)
	}
}

// callbacks lists the callbacks of the tenant that are in a state.
func (s *wakeupServer) callbacks(t *testing.T, state callback.State) []any {
	t.Helper()
	r := s.call(t, http.MethodGet, pathCallbacks+"?state="+string(state), nil)
	all, isList := r.body["callbacks"].([]any)
	if r.status != http.StatusOK || !isList {
		t.Fatalf("%s callbacks: status %d, %s", state, r.status, r.raw)
	}
	return all
}

// givenUp waits until the server has given up a callback, and returns it.
func (s *wakeupServer) givenUp(t *testing.T) map[string]any {
	t.Helper()
	var all []any
	wait.Until(t, wakeupTimeout, "a callback to be given up", func() bool {
		all = s.callbacks(t, callback.StateFailed)
		return len(all) > 0
	})
	if len(all) != 1 {
		t.Fatalf("given up: %v", all)
	}
	given, _ := all[0].(map[string]any)
	return given
}

// TestRedeliverACallbackE2E: the server gives up on a receiver that is down. An
// administrator finds the callback, with the reason, and once the receiver is back
// has it delivered: the same event under the same ID.
func TestRedeliverACallbackE2E(t *testing.T) {
	const command = "event-given-up"
	s := startWakeupServerAt(t, t.TempDir(), 2, tellsReceivers(2))
	hook := newEventReceiver(t, http.StatusServiceUnavailable)
	webhook := hook.url + "/hook?key=k"
	id := s.create(t, map[string]any{keyCommand: command, keyWebhook: webhook})
	s.take(t, command)
	s.complete(t, id)

	given := s.givenUp(t)
	told := hook.of(id)
	if len(told) != 2 || len(s.callbacks(t, callback.StatePending)) != 0 {
		t.Fatalf("given up after %d attempts: %v", len(told), given)
	}
	event := told[0].eventID()
	expectFields(t, "the callback", given, map[string]any{
		keyID: event, "type": string(callback.TaskCompleted), "state": "failed", fwdTaskID: id, keyCommand: command,
		keyWebhook: webhook, keyAttempts: 2, "lastError": "answered 503", "occurredAt": told[0].body["occurredAt"],
	})

	hook.answer(http.StatusNoContent)
	path := pathCallbacks + "/" + event + "/redeliver"
	if r := s.call(t, http.MethodPost, path, nil); r.status != http.StatusAccepted || r.raw != `{"id":"`+event+`","state":"pending"}` {
		t.Fatalf("redeliver: status %d, %s", r.status, r.raw)
	}
	last := hook.wait(t, id, 3)[2]
	if last.raw != told[0].raw || last.eventID() != event || last.attempt() != 3 {
		t.Errorf("redelivered as attempt %d of %s:\n%s\nand first as %s:\n%s", last.attempt(), last.eventID(), last.raw, event, told[0].raw)
	}
	wait.Until(t, wakeupTimeout, "the callback to be gone", func() bool {
		return len(s.callbacks(t, callback.StatePending))+len(s.callbacks(t, callback.StateFailed)) == 0
	})
	if r := s.call(t, http.MethodPost, path, nil); r.status != http.StatusNotFound {
		t.Errorf("redeliver a callback that has arrived: status %d, %s", r.status, r.raw)
	}
}

// TestTheOutboundPolicyHoldsForAStoredCallbackE2E: the operator forbids a
// destination while the server owes it a callback. The server does not call it any
// more, does not try again, and says why without naming the webhook. Once the
// destination is allowed again, the callback can be delivered.
func TestTheOutboundPolicyHoldsForAStoredCallbackE2E(t *testing.T) {
	const command = "event-to-a-forbidden-place"
	dir := t.TempDir()
	hook := newEventReceiver(t, http.StatusServiceUnavailable)
	s := startWakeupServerAt(t, dir, 1, tellsReceivers(noLimit))
	task := map[string]any{keyCommand: command, keyWebhook: hook.url + "/?key=s3cret"}
	id := s.create(t, task)
	s.take(t, command)
	s.complete(t, id)
	hook.wait(t, id, 1)
	s.stop()

	hook.answer(http.StatusNoContent)
	s = startWakeupServerAt(t, dir, 1, tellsReceivers(noLimit), func(cfg *config.Config) { cfg.Webhooks = config.WebhooksConfig{} })
	if r := s.call(t, http.MethodPost, pathTasks, map[string]any{keyCommand: command, keyPayload: 1, keyWebhook: task[keyWebhook]}); r.status != http.StatusBadRequest {
		t.Errorf("create with a webhook that is not allowed: status %d, %s", r.status, r.raw)
	}
	given := s.givenUp(t)
	reason, _ := given["lastError"].(string)
	if !strings.HasPrefix(reason, refusedPrefix) || strings.Contains(reason, "s3cret") || given[keyAttempts] != float64(1+len(hook.of(id))) {
		t.Errorf("given up after %d calls: %v", len(hook.of(id)), given)
	}
	if got := accepted(hook.of(id)); len(got) != 0 {
		t.Errorf("the forbidden receiver was called: %+v", got)
	}
	s.stop()

	s = startWakeupServerAt(t, dir, 1, tellsReceivers(noLimit))
	event, _ := given[keyID].(string)
	if r := s.call(t, http.MethodPost, pathCallbacks+"/"+event+"/redeliver", nil); r.status != http.StatusAccepted {
		t.Fatalf("redeliver: status %d, %s", r.status, r.raw)
	}
	wait.Until(t, wakeupTimeout, "the callback to arrive", func() bool { return len(accepted(hook.of(id))) == 1 })
}

// TestCallbacksBelowTheClusterVersionE2E: a cluster that may still have members of
// the previous release, or that is pinned to be able to go back to it, calls its
// receivers as that release does. It writes nothing into the outbox. Without the
// pin the callbacks are events.
func TestCallbacksBelowTheClusterVersionE2E(t *testing.T) {
	const command = "event-below-the-version"
	dir := t.TempDir()
	hook := newEventReceiver(t, http.StatusNoContent)
	complete := func(s *wakeupServer) arrival {
		t.Helper()
		id := s.create(t, map[string]any{keyCommand: command, keyWebhook: hook.url})
		s.take(t, command)
		s.complete(t, id)
		return hook.wait(t, id, 1)[0]
	}

	previous := int(clusterversion.CallbackOutbox.Since()) - 1
	hook.before.Store(true)
	s := startWakeupServerAt(t, dir, 1, tellsReceivers(3), pinAt(previous))
	before := complete(s)
	before.expectSigned(t)
	for _, r := range []apiResult{
		s.call(t, http.MethodGet, pathCallbacks+"?state=failed", nil),
		s.call(t, http.MethodPost, pathCallbacks+"/none/redeliver", nil),
	} {
		if r.status != http.StatusServiceUnavailable || r.body[keyError] != domain.ErrFeatureUnavailable.Code {
			t.Errorf("below the version an administrator gets %d, %s", r.status, r.raw)
		}
	}
	fields := slices.Sorted(maps.Keys(before.body))
	if want := []string{"artifacts", "completedAt", keyError, "eventType", keyResult, keyStatus, fwdTaskID}; !slices.Equal(fields, want) || before.eventID() != "" {
		t.Errorf("below the version the callback %q has the fields %v, want %v and no ID", before.eventID(), fields, want)
	}
	s.stop()

	hook.before.Store(false)
	s = startWakeupServerAt(t, dir, 1, tellsReceivers(3))
	after := complete(s)
	if after.eventID() == "" || after.body[keyID] != after.eventID() {
		t.Errorf("at the version the callback %q is\n%s", after.eventID(), after.raw)
	}
	// These stay where they were. What the older body says besides is in the task.
	kept := []string{"artifacts", keyError, keyResult}
	for _, field := range fields {
		if _, has := after.body[field]; has != slices.Contains(kept, field) {
			t.Errorf("the event has %s: %v; of the older body it has %v: %s", field, has, kept, after.raw)
		}
	}
}

// startDeadlineServer starts a server that gives the tasks of a command an absolute
// deadline.
func startDeadlineServer(t *testing.T, command string, prepare ...func(*config.Config)) *wakeupServer {
	t.Helper()
	s := startWakeupServerAt(t, t.TempDir(), 1, append(prepare, durable)...)
	policy := map[string]any{logsPrioritiesKey: []int{0}, logsAttemptsKey: 1, logsRetentionKey: 3600, logsAbsoluteFlag: true}
	if r := s.call(t, http.MethodPut, pathTopic(command), policy); r.status != http.StatusCreated {
		t.Fatalf("policy of %s: status %d, %s", command, r.status, r.raw)
	}
	return s
}

func deadlineIn(lifetime time.Duration) string {
	return time.Now().Add(lifetime).UTC().Format(time.RFC3339Nano)
}

// TestACallbackAfterTheDeadlineE2E: the receiver of a completed task is down until the
// absolute deadline of the task has passed. It gets the same event then, without
// anything that was in the task.
func TestACallbackAfterTheDeadlineE2E(t *testing.T) {
	const command = "event-after-the-deadline"
	s := startDeadlineServer(t, command, tellsReceivers(noLimit), func(cfg *config.Config) {
		cfg.ResultWebhookBaseBackoffSeconds, cfg.ResultWebhookMaxBackoffSeconds = 1, 1
	})
	hook := newEventReceiver(t, http.StatusServiceUnavailable)
	id := s.create(t, map[string]any{
		keyCommand: command, keyWebhook: hook.url, keyMetadata: map[string]string{"owner": "billing"}, logsExpiryKey: deadlineIn(3 * time.Second),
	})
	s.take(t, command)
	s.complete(t, id)

	whole := hook.wait(t, id, 1)[0]
	var late arrival
	wait.Until(t, wakeupTimeout, "an attempt after the deadline", func() bool {
		all := hook.of(id)
		late = all[len(all)-1]
		return late.body["contentExpired"] == true
	})
	delivered := s.nextDelivery(t, command)
	hook.answer(http.StatusNoContent)
	if whole.body["contentExpired"] != nil || whole.body[keyResult] == nil || !strings.Contains(whole.raw, "billing") {
		t.Errorf("before the deadline the event is\n%s", whole.raw)
	}
	if late.body[keyResult] != nil || strings.Contains(late.raw, "billing") {
		t.Errorf("after the deadline the event is\n%s", late.raw)
	}
	late.expectSigned(t)
	expectFields(t, "the event after the deadline", late.body, map[string]any{
		keyID: whole.eventID(), "type": string(callback.TaskCompleted), "occurredAt": whole.body["occurredAt"],
	})
	expectFields(t, "the task of the event after the deadline", taskTold(late.body), map[string]any{keyID: id, keyStatus: statusCompleted})
	wait.Until(t, wakeupTimeout, "the callback to be delivered", delivered)
}

// createInBatch creates a task in a batch of one, and returns its ID.
func (s *wakeupServer) createInBatch(t *testing.T, task map[string]any) string {
	t.Helper()
	r := s.call(t, http.MethodPost, pathTasks+"/batch", map[string]any{keyTasks: []any{task}})
	var answer struct {
		Results []struct {
			Task domain.Task `json:"task"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(r.raw), &answer); r.status != http.StatusOK || err != nil || len(answer.Results) != 1 {
		t.Fatalf("create of a batch: status %d, %s", r.status, r.raw)
	}
	return answer.Results[0].Task.ID
}

// TestEachWayToEndATaskIsToldE2E ends tasks through the API, or lets time end
// them, and reads what their receivers hear.
func TestEachWayToEndATaskIsToldE2E(t *testing.T) {
	const deadlined = "event-with-a-deadline"
	s := startDeadlineServer(t, deadlined, tellsReceivers(3))
	hook := newEventReceiver(t, http.StatusNoContent)
	for name, tc := range map[string]struct {
		event         callback.Type
		status, error string
		create        map[string]any
		batched       bool          // the task is created in a batch
		lifetime      time.Duration // of a task with a deadline
		lease         int           // of the worker that claims the task; none does without
		end           func(id string)
	}{
		"a result": {
			event: callback.TaskCompleted, status: statusCompleted, lease: 60,
			end: func(id string) { s.complete(t, id) },
		},
		"a result in a batch": {
			event: callback.TaskCompleted, status: statusCompleted, batched: true, lease: 60,
			end: func(id string) {
				batch := map[string]any{keyResults: []any{map[string]any{fwdTaskID: id, keyStatus: statusCompleted, keyResult: okResult}}}
				if r := s.call(t, http.MethodPost, pathResults, batch); r.status != http.StatusOK {
					t.Errorf("results: status %d, %s", r.status, r.raw)
				}
			},
		},
		"a failure": {
			event: callback.TaskFailed, status: statusFailed, error: "no such customer", lease: 60,
			end: func(id string) {
				s.settle(t, id, "result", map[string]any{keyStatus: statusFailed, keyError: "no such customer"})
			},
		},
		"a nack for good": {
			event: callback.TaskFailed, status: statusFailed, error: "no such order", lease: 60,
			end: func(id string) {
				s.settle(t, id, "nack", map[string]any{keyReason: "no such order", "retryable": false})
			},
		},
		"the last nack": {
			event: callback.TaskDeadLettered, status: statusFailed, error: "busy", create: map[string]any{keyMaxAttempts: 1}, lease: 60,
			end: func(id string) { s.settle(t, id, "nack", map[string]any{keyReason: "busy"}) },
		},
		"the last lease": {
			event: callback.TaskDeadLettered, status: statusFailed, error: "LEASE_EXPIRED", create: map[string]any{keyMaxAttempts: 1}, lease: 1,
		},
		"a cancel": {
			event: callback.TaskCancelled, status: statusCancelled, error: withdrawn,
			end: func(id string) {
				if r := s.call(t, http.MethodPost, pathCancel(id), map[string]any{keyReason: withdrawn}); r.status != http.StatusOK {
					t.Errorf("cancel: status %d, %s", r.status, r.raw)
				}
			},
		},
		"the deadline": {
			event: callback.TaskExpired, status: string(callback.StatusExpired), create: map[string]any{keyCommand: deadlined}, lifetime: 2 * time.Second,
			end: func(id string) {
				wait.Until(t, wakeupTimeout, "the deadline", func() bool {
					return s.call(t, http.MethodGet, pathTasks+"/"+id, nil).status == http.StatusNotFound
				})
				// The server looks for such tasks every 30 seconds, and a claim that
				// comes across one removes it at once.
				if got := s.take(t, deadlined); got != "" {
					t.Errorf("a claim got %s after its deadline", got)
				}
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			command := "event-of-" + strings.ReplaceAll(name, " ", "-")
			task := map[string]any{keyCommand: command, keyWebhook: hook.url}
			maps.Copy(task, tc.create)
			if tc.lifetime > 0 {
				task[logsExpiryKey] = deadlineIn(tc.lifetime)
			}
			create := s.create
			if tc.batched {
				create = s.createInBatch
			}
			id := create(t, task)
			if tc.lease > 0 {
				if status, got := s.post(t, pathClaim, map[string]any{keyCommands: []string{command}, fwdLease: tc.lease}); got != id {
					t.Fatalf("claim: status %d, task %s, want %s", status, got, id)
				}
			}
			if tc.end != nil {
				tc.end(id)
			}
			told := hook.wait(t, id, 1)[0]
			expectFields(t, "the event", told.body, map[string]any{
				keyID: told.eventID(), "type": string(tc.event), keyError: tc.error,
			})
			expectFields(t, "the task of the event", taskTold(told.body), map[string]any{keyID: id, keyStatus: tc.status})
			// It is a list for a result that came alone too, which the store has none of.
			if artifacts, isList := told.body["artifacts"].([]any); !isList || len(artifacts) != 0 {
				t.Errorf("the artifacts of the event are %v, want an empty list", told.body["artifacts"])
			}
		})
	}
}
