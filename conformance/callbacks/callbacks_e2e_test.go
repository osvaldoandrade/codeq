package callbacks

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// accepted returns the callbacks that their receiver has not refused.
func accepted(calls []suite.Arrival) []suite.Arrival {
	return slices.DeleteFunc(slices.Clone(calls), func(call suite.Arrival) bool { return call.Answer >= http.StatusMultipleChoices })
}

func eventID(a suite.Arrival) string { return a.Header.Get("X-CodeQ-Event-Id") }

func attempt(a suite.Arrival) int {
	n, _ := strconv.Atoi(a.Header.Get("X-CodeQ-Delivery-Attempt"))
	return n
}

// expectSigned checks the signature of a callback as its receiver would.
func expectSigned(a suite.Arrival, t *testing.T) {
	t.Helper()
	sentAt := a.Header.Get("X-CodeQ-Timestamp")
	if _, err := strconv.ParseInt(sentAt, 10, 64); err != nil {
		t.Fatalf("the time of the signature: %v", err)
	}
	mac := hmac.New(sha256.New, []byte(topicTestSecret))
	_, _ = mac.Write([]byte(sentAt + "." + a.Raw))
	if want := hex.EncodeToString(mac.Sum(nil)); a.Header.Get("X-CodeQ-Signature") != want {
		t.Errorf("the signature is %q, want %q", a.Header.Get("X-CodeQ-Signature"), want)
	}
}

// nextDelivery returns whether one callback of a command has been delivered since
// the call. The counters belong to the process, so they also have what a test did
// when it ran before.
func nextDelivery(s *suite.Server, t *testing.T, command string) func() bool {
	t.Helper()
	series := `codeq_webhook_deliveries_total{command="` + command + `",kind="task_result",outcome="success"}`
	before := s.Metric(t, series)
	return func() bool { return s.Metric(t, series) == before+1 }
}

// TestACallbackIsAnEventE2E: the receiver refuses the callback of a completed task
// and gets it again, byte for byte and under the same ID.
func TestACallbackIsAnEventE2E(t *testing.T) {
	t.Parallel()
	const command = "event-of-a-task"
	s := suite.StartAt(t, t.TempDir(), 2, suite.TellsReceivers(suite.NoLimit))
	hook := suite.NewEventReceiver(t, http.StatusServiceUnavailable)
	id := s.Create(t, map[string]any{"command": command, "webhook": hook.Url, "metadata": map[string]string{"owner": "billing"}})
	s.Take(t, command)
	s.Settle(t, id, "result", map[string]any{"status": "COMPLETED", "result": json.RawMessage(`{"total":9007199254740993}`)})

	first := hook.Wait(t, id, 1)[0]
	delivered := nextDelivery(s, t, command)
	hook.Answer(http.StatusNoContent)
	wait.Until(t, suite.WakeupTimeout, "the callback to be delivered", delivered)
	all := hook.Of(id)
	if len(all) < 2 {
		t.Fatalf("the receiver has refused the callback and got it %d times", len(all))
	}
	for i, call := range all {
		if call.Raw != first.Raw || eventID(call) != eventID(first) || attempt(call) != i+1 {
			t.Errorf("attempt %d of %s:\n%s\nthe first one, %s:\n%s", attempt(call), eventID(call), call.Raw, eventID(first), first.Raw)
		}
		expectSigned(call, t)
	}
	suite.ExpectFields(t, "the event", first.Body, map[string]any{
		"id": eventID(first), "type": string("task.completed"), "tenantId": "dev-tenant", "error": "",
	})
	task := suite.TaskTold(first.Body)
	suite.ExpectFields(t, "the task of the event", task, map[string]any{
		"id": id, "command": command, "status": "COMPLETED", "attempts": 1, "deferrals": 0,
	})
	if metadata, _ := task["metadata"].(map[string]any); metadata["owner"] != "billing" {
		t.Errorf("the metadata of the event is %v", task["metadata"])
	}
	if !strings.Contains(first.Raw, `"result":{"total":9007199254740993}`) {
		t.Errorf("the event does not have the result as the worker sent it: %s", first.Raw)
	}
}

// TestAPendingCallbackOutlivesARestartE2E: the server stops while it owes a
// callback. The next one knows of it from its store and delivers it, as the same
// event.
func TestAPendingCallbackOutlivesARestartE2E(t *testing.T) {
	t.Parallel()
	const command = "event-after-a-restart"
	dir := t.TempDir()
	s := suite.StartAt(t, dir, 1, suite.TellsReceivers(suite.NoLimit))
	hook := suite.NewEventReceiver(t, http.StatusServiceUnavailable)
	id := s.Create(t, map[string]any{"command": command, "webhook": hook.Url})
	s.Take(t, command)
	s.Complete(t, id)
	first := hook.Wait(t, id, 1)[0]
	s.Stop()

	s = suite.StartAt(t, dir, 1, suite.TellsReceivers(suite.NoLimit))
	wait.Until(t, suite.WakeupTimeout, "the server to count the callback it owes", func() bool {
		return s.Metric(t, `codeq_callbacks{shard="0",state="pending"}`) == 1 && s.Metric(t, `codeq_callback_oldest_pending_age_seconds{shard="0"}`) > 0
	})
	delivered := nextDelivery(s, t, command)
	hook.Answer(http.StatusNoContent)
	wait.Until(t, suite.WakeupTimeout, "the callback to be delivered", delivered)
	all := hook.Of(id)
	last := all[len(all)-1]
	if last.Raw != first.Raw || eventID(last) != eventID(first) || attempt(last) < 2 {
		t.Errorf("after the restart the receiver got %s as attempt %d:\n%s\nand before %s:\n%s",
			eventID(last), attempt(last), last.Raw, eventID(first), first.Raw)
	}
}

// callbacks lists the callbacks of the tenant that are in a state.
func callbacks(s *suite.Server, t *testing.T, state string) []any {
	t.Helper()
	r := s.Call(t, http.MethodGet, "/v1/codeq/admin/callbacks?state="+string(state), nil)
	all, isList := r.Body["callbacks"].([]any)
	if r.Status != http.StatusOK || !isList {
		t.Fatalf("%s callbacks: status %d, %s", state, r.Status, r.Raw)
	}
	return all
}

// givenUp waits until the server has given up a callback, and returns it.
func givenUp(s *suite.Server, t *testing.T) map[string]any {
	t.Helper()
	var all []any
	wait.Until(t, suite.WakeupTimeout, "a callback to be given up", func() bool {
		all = callbacks(s, t, "failed")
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
	t.Parallel()
	const command = "event-given-up"
	s := suite.StartAt(t, t.TempDir(), 2, suite.TellsReceivers(2))
	hook := suite.NewEventReceiver(t, http.StatusServiceUnavailable)
	webhook := hook.Url + "/hook?key=k"
	id := s.Create(t, map[string]any{"command": command, "webhook": webhook})
	s.Take(t, command)
	s.Complete(t, id)

	given := givenUp(s, t)
	told := hook.Of(id)
	if len(told) != 2 || len(callbacks(s, t, "pending")) != 0 {
		t.Fatalf("given up after %d attempts: %v", len(told), given)
	}
	event := eventID(told[0])
	suite.ExpectFields(t, "the callback", given, map[string]any{
		"id": event, "type": string("task.completed"), "state": "failed", "taskId": id, "command": command,
		"webhook": webhook, "attempts": 2, "lastError": "answered 503", "occurredAt": told[0].Body["occurredAt"],
	})

	hook.Answer(http.StatusNoContent)
	path := "/v1/codeq/admin/callbacks/" + event + "/redeliver"
	if r := s.Call(t, http.MethodPost, path, nil); r.Status != http.StatusAccepted || r.Raw != `{"id":"`+event+`","state":"pending"}` {
		t.Fatalf("redeliver: status %d, %s", r.Status, r.Raw)
	}
	last := hook.Wait(t, id, 3)[2]
	if last.Raw != told[0].Raw || eventID(last) != event || attempt(last) != 3 {
		t.Errorf("redelivered as attempt %d of %s:\n%s\nand first as %s:\n%s", attempt(last), eventID(last), last.Raw, event, told[0].Raw)
	}
	wait.Until(t, suite.WakeupTimeout, "the callback to be gone", func() bool {
		return len(callbacks(s, t, "pending"))+len(callbacks(s, t, "failed")) == 0
	})
	if r := s.Call(t, http.MethodPost, path, nil); r.Status != http.StatusNotFound {
		t.Errorf("redeliver a callback that has arrived: status %d, %s", r.Status, r.Raw)
	}
}

// TestTheOutboundPolicyHoldsForAStoredCallbackE2E: the operator forbids a
// destination while the server owes it a callback. The server does not call it any
// more, does not try again, and says why without naming the webhook. Once the
// destination is allowed again, the callback can be delivered.
func TestTheOutboundPolicyHoldsForAStoredCallbackE2E(t *testing.T) {
	t.Parallel()
	const command = "event-to-a-forbidden-place"
	dir := t.TempDir()
	hook := suite.NewEventReceiver(t, http.StatusServiceUnavailable)
	s := suite.StartAt(t, dir, 1, suite.TellsReceivers(suite.NoLimit))
	task := map[string]any{"command": command, "webhook": hook.Url + "/?key=s3cret"}
	id := s.Create(t, task)
	s.Take(t, command)
	s.Complete(t, id)
	hook.Wait(t, id, 1)
	s.Stop()

	hook.Answer(http.StatusNoContent)
	s = suite.StartAt(t, dir, 1, suite.TellsReceivers(suite.NoLimit), func(cfg *node.Settings) { cfg.Webhooks = node.WebhookSettings{} })
	if r := s.Call(t, http.MethodPost, "/v1/codeq/tasks", map[string]any{"command": command, "payload": 1, "webhook": task["webhook"]}); r.Status != http.StatusBadRequest {
		t.Errorf("create with a webhook that is not allowed: status %d, %s", r.Status, r.Raw)
	}
	given := givenUp(s, t)
	reason, _ := given["lastError"].(string)
	if !strings.HasPrefix(reason, refusedPrefix) || strings.Contains(reason, "s3cret") || given["attempts"] != float64(1+len(hook.Of(id))) {
		t.Errorf("given up after %d calls: %v", len(hook.Of(id)), given)
	}
	if got := accepted(hook.Of(id)); len(got) != 0 {
		t.Errorf("the forbidden receiver was called: %+v", got)
	}
	s.Stop()

	s = suite.StartAt(t, dir, 1, suite.TellsReceivers(suite.NoLimit))
	event, _ := given["id"].(string)
	if r := s.Call(t, http.MethodPost, "/v1/codeq/admin/callbacks/"+event+"/redeliver", nil); r.Status != http.StatusAccepted {
		t.Fatalf("redeliver: status %d, %s", r.Status, r.Raw)
	}
	wait.Until(t, suite.WakeupTimeout, "the callback to arrive", func() bool { return len(accepted(hook.Of(id))) == 1 })
}

// startDeadlineServer starts a server that gives the tasks of a command an absolute
// deadline.
func startDeadlineServer(t *testing.T, command string, prepare ...func(*node.Settings)) *suite.Server {
	t.Helper()
	s := suite.StartAt(t, t.TempDir(), 1, append(prepare, suite.Durable)...)
	policy := map[string]any{"priorityTiers": []int{0}, "maxAttempts": 1, "retentionSeconds": 3600, "absoluteExpiry": true}
	if r := s.Call(t, http.MethodPut, suite.PathTopic(command), policy); r.Status != http.StatusCreated {
		t.Fatalf("policy of %s: status %d, %s", command, r.Status, r.Raw)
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
	t.Parallel()
	const command = "event-after-the-deadline"
	s := startDeadlineServer(t, command, suite.TellsReceivers(suite.NoLimit), func(cfg *node.Settings) {
		cfg.ResultWebhookBaseBackoffSeconds, cfg.ResultWebhookMaxBackoffSeconds = 1, 1
	})
	hook := suite.NewEventReceiver(t, http.StatusServiceUnavailable)
	id := s.Create(t, map[string]any{
		"command": command, "webhook": hook.Url, "metadata": map[string]string{"owner": "billing"}, "expiresAt": deadlineIn(3 * time.Second),
	})
	s.Take(t, command)
	s.Complete(t, id)

	whole := hook.Wait(t, id, 1)[0]
	var late suite.Arrival
	wait.Until(t, suite.WakeupTimeout, "an attempt after the deadline", func() bool {
		all := hook.Of(id)
		late = all[len(all)-1]
		return late.Body["contentExpired"] == true
	})
	delivered := nextDelivery(s, t, command)
	hook.Answer(http.StatusNoContent)
	if whole.Body["contentExpired"] != nil || whole.Body["result"] == nil || !strings.Contains(whole.Raw, "billing") {
		t.Errorf("before the deadline the event is\n%s", whole.Raw)
	}
	if late.Body["result"] != nil || strings.Contains(late.Raw, "billing") {
		t.Errorf("after the deadline the event is\n%s", late.Raw)
	}
	expectSigned(late, t)
	suite.ExpectFields(t, "the event after the deadline", late.Body, map[string]any{
		"id": eventID(whole), "type": string("task.completed"), "occurredAt": whole.Body["occurredAt"],
	})
	suite.ExpectFields(t, "the task of the event after the deadline", suite.TaskTold(late.Body), map[string]any{"id": id, "status": "COMPLETED"})
	wait.Until(t, suite.WakeupTimeout, "the callback to be delivered", delivered)
}

// createInBatch creates a task in a batch of one, and returns its ID.
func createInBatch(s *suite.Server, t *testing.T, task map[string]any) string {
	t.Helper()
	r := s.Call(t, http.MethodPost, "/v1/codeq/tasks/batch", map[string]any{"tasks": []any{task}})
	var answer struct {
		Results []struct {
			Task domain.Task `json:"task"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(r.Raw), &answer); r.Status != http.StatusOK || err != nil || len(answer.Results) != 1 {
		t.Fatalf("create of a batch: status %d, %s", r.Status, r.Raw)
	}
	return answer.Results[0].Task.ID
}

// TestEachWayToEndATaskIsToldE2E ends tasks through the API, or lets time end
// them, and reads what their receivers hear.
func TestEachWayToEndATaskIsToldE2E(t *testing.T) {
	t.Parallel()
	const deadlined = "event-with-a-deadline"
	s := startDeadlineServer(t, deadlined, suite.TellsReceivers(3))
	hook := suite.NewEventReceiver(t, http.StatusNoContent)
	for name, tc := range map[string]struct {
		event         string
		status, error string
		create        map[string]any
		batched       bool          // the task is created in a batch
		lifetime      time.Duration // of a task with a deadline
		lease         int           // of the worker that claims the task; none does without
		end           func(id string)
	}{
		"a result": {
			event: "task.completed", status: "COMPLETED", lease: 60,
			end: func(id string) { s.Complete(t, id) },
		},
		"a result in a batch": {
			event: "task.completed", status: "COMPLETED", batched: true, lease: 60,
			end: func(id string) {
				batch := map[string]any{"results": []any{map[string]any{"taskId": id, "status": "COMPLETED", "result": suite.OkResult}}}
				if r := s.Call(t, http.MethodPost, "/v1/codeq/tasks/batch/results", batch); r.Status != http.StatusOK {
					t.Errorf("results: status %d, %s", r.Status, r.Raw)
				}
			},
		},
		"a failure": {
			event: "task.failed", status: "FAILED", error: "no such customer", lease: 60,
			end: func(id string) {
				s.Settle(t, id, "result", map[string]any{"status": "FAILED", "error": "no such customer"})
			},
		},
		"a nack for good": {
			event: "task.failed", status: "FAILED", error: "no such order", lease: 60,
			end: func(id string) {
				s.Settle(t, id, "nack", map[string]any{"reason": "no such order", "retryable": false})
			},
		},
		"the last nack": {
			event: "task.dead_lettered", status: "FAILED", error: "busy", create: map[string]any{"maxAttempts": 1}, lease: 60,
			end: func(id string) { s.Settle(t, id, "nack", map[string]any{"reason": "busy"}) },
		},
		"the last lease": {
			event: "task.dead_lettered", status: "FAILED", error: "LEASE_EXPIRED", create: map[string]any{"maxAttempts": 1}, lease: 1,
		},
		"a cancel": {
			event: "task.cancelled", status: "CANCELLED", error: "the user closed the export",
			end: func(id string) {
				if r := s.Call(t, http.MethodPost, suite.PathCancel(id), map[string]any{"reason": "the user closed the export"}); r.Status != http.StatusOK {
					t.Errorf("cancel: status %d, %s", r.Status, r.Raw)
				}
			},
		},
		"the deadline": {
			event: "task.expired", status: string("EXPIRED"), create: map[string]any{"command": deadlined}, lifetime: 2 * time.Second,
			end: func(id string) {
				wait.Until(t, suite.WakeupTimeout, "the deadline", func() bool {
					return s.Call(t, http.MethodGet, "/v1/codeq/tasks/"+id, nil).Status == http.StatusNotFound
				})
				// The server looks for such tasks every 30 seconds, and a claim that
				// comes across one removes it at once.
				if got := s.Take(t, deadlined); got != "" {
					t.Errorf("a claim got %s after its deadline", got)
				}
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			command := "event-of-" + strings.ReplaceAll(name, " ", "-")
			task := map[string]any{"command": command, "webhook": hook.Url}
			maps.Copy(task, tc.create)
			if tc.lifetime > 0 {
				task["expiresAt"] = deadlineIn(tc.lifetime)
			}
			create := s.Create
			if tc.batched {
				create = func(t *testing.T, task map[string]any) string { return createInBatch(s, t, task) }
			}
			id := create(t, task)
			if tc.lease > 0 {
				if status, got := s.Post(t, "/v1/codeq/tasks/claim", map[string]any{"commands": []string{command}, "leaseSeconds": tc.lease}); got != id {
					t.Fatalf("claim: status %d, task %s, want %s", status, got, id)
				}
			}
			if tc.end != nil {
				tc.end(id)
			}
			told := hook.Wait(t, id, 1)[0]
			suite.ExpectFields(t, "the event", told.Body, map[string]any{
				"id": eventID(told), "type": string(tc.event), "error": tc.error,
			})
			suite.ExpectFields(t, "the task of the event", suite.TaskTold(told.Body), map[string]any{"id": id, "status": tc.status})
			// It is a list for a result that came alone too, which the store has none of.
			if artifacts, isList := told.Body["artifacts"].([]any); !isList || len(artifacts) != 0 {
				t.Errorf("the artifacts of the event are %v, want an empty list", told.Body["artifacts"])
			}
		})
	}
}
