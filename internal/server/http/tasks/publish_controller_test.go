package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/core/fanout"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// messageRecorder keeps the messages it is given and answers with err.
type messageRecorder struct {
	messages []fanout.Message
	runAt    time.Time
	delay    int
	err      error
}

func (r *messageRecorder) Publish(_ context.Context, m fanout.Message, runAt time.Time, delaySeconds int) (fanout.Published, error) {
	r.messages, r.runAt, r.delay = append(r.messages, m), runAt, delaySeconds
	out := fanout.Published{MessageID: m.ID, Tasks: []fanout.Copy{}}
	if m.ID == "" {
		out.MessageID = "generated"
	}
	if r.err == nil {
		out.Add("billing", "audit")
	}
	return out, r.err
}

// publishTo sends body to the topic with the token of a producer.
func publishTo(t *testing.T, svc messagePublisher, topic, body string, grants ...string) (status int, answer map[string]any) {
	t.Helper()
	c, w := newTestContext(t, bytes.NewBufferString(body))
	setProducerClaims(c, &auth.Claims{Subject: "shop", EventTypes: grants, Raw: map[string]any{"tid": "local-tenant"}})
	c.Params = gin.Params{{Key: topicParam, Value: topic}}
	NewPublishController(svc).Handle(c)
	if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil {
		t.Fatalf("answer %d %q: %v", w.Code, w.Body, err)
	}
	return w.Code, answer
}

func TestPublishController(t *testing.T) {
	recorder := &messageRecorder{}
	status, answer := publishTo(t, recorder, "orders", `{"payload":{ "b":1, "a":2 },"priority":3,"webhook":"https://example.com/done",
		"maxAttempts":7,"maxDeferrals":2,"runAt":"2030-01-02T03:04:05Z","delaySeconds":9,"messageId":"order-1","metadata":{"region":"eu"},
		"concurrencyKey":"account-1","concurrencyLimit":2,"command":"","taskId":"","idempotencyKey":"","expiresAt":""}`)
	want := map[string]any{"messageId": "order-1", "tasks": []any{
		map[string]any{"subscription": "audit", "id": "order-1:audit"},
		map[string]any{"subscription": "billing", "id": "order-1:billing"},
	}}
	if status != http.StatusAccepted || !reflect.DeepEqual(answer, want) {
		t.Fatalf("answer %d %v", status, answer)
	}
	stored := fanout.Message{
		ID: "order-1", TenantID: "local-tenant", Topic: "orders", Payload: `{"a":2,"b":1}`, Priority: 3, Webhook: "https://example.com/done",
		Metadata: map[string]string{"region": "eu"}, MaxAttempts: 7, MaxDeferrals: 2, ConcurrencyKey: "account-1", ConcurrencyLimit: 2,
	}
	if got := recorder.messages[0]; !reflect.DeepEqual(got, stored) {
		t.Errorf("published %+v\nwant      %+v", got, stored)
	}
	if !recorder.runAt.Equal(time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)) || recorder.delay != 9 {
		t.Errorf("for %v, in %d seconds", recorder.runAt, recorder.delay)
	}
}

func TestPublishControllerRefusesABody(t *testing.T) {
	for name, tc := range map[string]struct{ body, says string }{
		"no JSON":              {`{`, "invalid body"},
		"no payload":           {`{}`, "Payload"},
		"a null payload":       {`{"payload":null}`, "'payload' is required"},
		"a negative delay":     {`{"payload":1,"delaySeconds":-1}`, "'delaySeconds'"},
		"a time in words":      {`{"payload":1,"runAt":"tomorrow"}`, "'runAt'"},
		"a command":            {`{"payload":1,"command":"orders"}`, "takes no 'command'"},
		"the ID of a task":     {`{"payload":1,"taskId":"order-1"}`, "name the message with 'messageId'"},
		"an idempotency key":   {`{"payload":1,"idempotencyKey":"k"}`, "no 'idempotencyKey'"},
		"a deduplication key":  {`{"payload":1,"deduplicationKey":"k"}`, "no 'deduplicationKey'"},
		"an absolute deadline": {`{"payload":1,"expiresAt":"2030-01-02T03:04:05Z"}`, "takes no 'expiresAt'"},
	} {
		recorder := &messageRecorder{}
		status, answer := publishTo(t, recorder, "orders", tc.body)
		message, _ := answer["message"].(string)
		if status != http.StatusBadRequest || answer["error"] != domain.ErrInvalidRequest.Code || !strings.Contains(message, tc.says) || len(recorder.messages) != 0 {
			t.Errorf("%s: %d %v, %d messages", name, status, answer, len(recorder.messages))
		}
	}
}

// Without the ID in the answer nobody could repeat a message that the server
// named, and a part of it may be stored.
func TestFailedPublishNamesItsMessage(t *testing.T) {
	for body, id := range map[string]string{`{"payload":1}`: "generated", `{"payload":1,"messageId":"order-1"}`: "order-1"} {
		for _, cause := range []error{domain.ErrPublishIncomplete, domain.ErrOutcomeUnknown, domain.ErrStorageCapacity, errors.New("disk fault")} {
			status, answer := publishTo(t, &messageRecorder{err: cause}, "orders", body)
			if status < 400 || answer["error"] != domain.CodeOf(cause) || answer["messageId"] != id {
				t.Errorf("%s fails with %v: %d %v", body, cause, status, answer)
			}
		}
	}
}

// The name of a topic is reserved like a command.
func TestPublishToAReservedTopic(t *testing.T) {
	for name, tc := range map[string]struct {
		grants []string
		want   int
	}{
		"every command":  {[]string{"*"}, http.StatusForbidden},
		"another name":   {[]string{"cf-logs"}, http.StatusForbidden},
		"the topic name": {[]string{"cf-mail"}, http.StatusAccepted},
	} {
		recorder := &messageRecorder{}
		status, answer := publishTo(t, recorder, "cf-mail", `{"payload":1}`, tc.grants...)
		if status != tc.want || (status == http.StatusForbidden) != (len(recorder.messages) == 0) {
			t.Errorf("%s: %d %v, %d messages", name, status, answer, len(recorder.messages))
		}
	}
}
