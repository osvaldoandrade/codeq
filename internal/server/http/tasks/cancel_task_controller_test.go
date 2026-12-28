package tasks

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// cancelCaller is who asks to cancel a task.
type cancelCaller struct {
	claims *auth.Claims
	bound  bool // to topic-a of bindingTenant, to publish
}

// postCancel asks as who to cancel task, and returns the answer and what the
// scheduler was asked. The scheduler answers with the task or with failure.
func postCancel(t *testing.T, who cancelCaller, task *domain.Task, body string, failure error) (*httptest.ResponseRecorder, []coretask.Cancel) {
	t.Helper()
	var asked []coretask.Cancel
	svc := &mockSchedulerService{
		getTaskFunc: func(context.Context, string) (*domain.Task, error) {
			if task == nil {
				return nil, domain.ErrTaskNotFound
			}
			return task, nil
		},
		cancelFunc: func(_ context.Context, cancel coretask.Cancel) (*domain.Task, error) {
			asked = append(asked, cancel)
			if failure != nil {
				return nil, failure
			}
			done := *task
			done.Status, done.Error = domain.StatusCancelled, cancel.Reason
			return &done, nil
		},
	}
	c, rec := newTestContext(t, bytes.NewBufferString(body))
	c.Params = gin.Params{{Key: "id", Value: scopeTaskID}}
	c.Set("tenantID", bindingTenant)
	if who.claims != nil {
		c.Set("userClaims", who.claims)
	}
	if who.bound {
		withScope(c, publishScope())
	}
	NewCancelTaskController(svc).Handle(c)
	return rec, asked
}

func waitingTask(command string) *domain.Task {
	return &domain.Task{ID: scopeTaskID, TenantID: bindingTenant, Command: domain.Command(command), Status: domain.StatusPending}
}

// TestWhoMayCancelWhat: whoever may create a task may cancel it. The scope
// codeq:tasks:cancel and the administrator go past the grant for commands, and
// nobody goes past the tenant or the topic of a binding.
func TestWhoMayCancelWhat(t *testing.T) {
	const reserved = "cf-logs"
	producer := &auth.Claims{EventTypes: []string{"*"}}
	for _, tc := range []struct {
		name string
		who  cancelCaller
		task *domain.Task
		want *domain.Error
	}{
		{"a producer, its task", cancelCaller{claims: producer}, waitingTask("render"), nil},
		{"a producer, a reserved command", cancelCaller{claims: producer}, waitingTask(reserved), domain.ErrEventTypeNotAllowed},
		{"a producer with a grant for it", cancelCaller{claims: &auth.Claims{EventTypes: []string{reserved}}}, waitingTask(reserved), nil},
		{"a producer with a grant for another one", cancelCaller{claims: &auth.Claims{EventTypes: []string{"cf-events"}}}, waitingTask(reserved), domain.ErrEventTypeNotAllowed},
		{"the scope", cancelCaller{claims: &auth.Claims{Scopes: []string{auth.ScopeTasksCancel}}}, waitingTask(reserved), nil},
		{"another scope", cancelCaller{claims: &auth.Claims{Scopes: []string{auth.ScopeDLQManage}}}, waitingTask(reserved), domain.ErrEventTypeNotAllowed},
		{"an administrator", cancelCaller{claims: &auth.Claims{Scopes: []string{auth.ScopeAdmin}}}, waitingTask(reserved), nil},
		{"an administrator, another tenant", cancelCaller{claims: &auth.Claims{Scopes: []string{auth.ScopeAdmin}}}, &domain.Task{ID: scopeTaskID, TenantID: otherTenant, Command: "render"}, domain.ErrTaskNotFound},
		{"a binding, its topic", cancelCaller{claims: producer, bound: true}, waitingTask(topicA), nil},
		{"a binding, another topic", cancelCaller{claims: producer, bound: true}, waitingTask(topicB), domain.ErrTaskNotFound},
		{"an administrator, no task", cancelCaller{claims: &auth.Claims{Scopes: []string{auth.ScopeAdmin}}}, nil, domain.ErrTaskNotFound},
	} {
		rec, asked := postCancel(t, tc.who, tc.task, `{"reason":"withdrawn"}`, nil)
		if tc.want != nil {
			expectError(t, tc.name, rec, tc.want)
			if len(asked) != 0 {
				t.Errorf("%s: the scheduler was asked to cancel %+v", tc.name, asked)
			}
			continue
		}
		want := coretask.Cancel{TaskID: scopeTaskID, TenantID: bindingTenant, Command: tc.task.Command, Reason: "withdrawn"}
		if rec.Code != http.StatusOK || len(asked) != 1 || asked[0] != want {
			t.Errorf("%s: %d %s, the scheduler was asked %+v; want 200 and %+v", tc.name, rec.Code, rec.Body.String(), asked, want)
		}
		if body := rec.Body.String(); !strings.Contains(body, `"status":"CANCELLED"`) || !strings.Contains(body, `"id":"`+scopeTaskID+`"`) {
			t.Errorf("%s: %s; want the task", tc.name, body)
		}
	}
}

// TestTheReasonOfACancelIsOptional, and so is the body.
func TestTheReasonOfACancelIsOptional(t *testing.T) {
	for body, want := range map[string]string{``: "", `{}`: "", `{"reason":""}`: "", `{"reason":"no longer needed"}`: "no longer needed"} {
		rec, asked := postCancel(t, cancelCaller{claims: &auth.Claims{}}, waitingTask("render"), body, nil)
		if rec.Code != http.StatusOK || len(asked) != 1 || asked[0].Reason != want {
			t.Errorf("body %q: %d, the scheduler was asked %+v; want the reason %q", body, rec.Code, asked, want)
		}
	}
	for _, body := range []string{`{`, `[]`, `{"reason":7}`} {
		rec, asked := postCancel(t, cancelCaller{claims: &auth.Claims{}}, waitingTask("render"), body, nil)
		expectCode(t, "body "+body, rec, domain.ErrInvalidRequest)
		if len(asked) != 0 {
			t.Errorf("body %q reached the scheduler", body)
		}
	}
}

// TestCancelAnswersWithTheCodeOfItsFailure: 409 for a task that has finished,
// and 503 in a cluster that cannot store a cancel yet.
func TestCancelAnswersWithTheCodeOfItsFailure(t *testing.T) {
	for want, status := range map[*domain.Error]int{
		domain.ErrTaskNotFound:        http.StatusNotFound,
		domain.ErrTaskAlreadyFinished: http.StatusConflict,
		domain.ErrFeatureUnavailable:  http.StatusServiceUnavailable,
		domain.ErrOutcomeUnknown:      http.StatusGatewayTimeout,
	} {
		rec, _ := postCancel(t, cancelCaller{claims: &auth.Claims{}}, waitingTask("render"), "", want)
		expectError(t, want.Code, rec, want)
		if rec.Code != status {
			t.Errorf("%s: %d, want %d", want.Code, rec.Code, status)
		}
	}
}

// TestTheWorkerHearsOfACancel with every answer about its lease, and only then.
func TestTheWorkerHearsOfACancel(t *testing.T) {
	routes := leaseRoutes()
	for op, lease := range map[string]string{"heartbeat": `,"leaseUntil":"` + extendedLease + `"`, "progress": ""} {
		for requested, want := range map[bool]string{false: `{"ok":true` + lease + `}`, true: `{"ok":true` + lease + `,"cancelRequested":true}`} {
			svc := &mockSchedulerService{cancelRequested: requested}
			c, rec := newTestContext(t, jsonBody(t, routes[op].body))
			setWorkerClaims(c, scopeWorkerID, []string{"*"})
			routes[op].handle(svc)(c)
			if rec.Code != http.StatusOK || rec.Body.String() != want {
				t.Errorf("%s, cancel requested=%v: %d %s, want %s", op, requested, rec.Code, rec.Body.String(), want)
			}
		}
	}
}
