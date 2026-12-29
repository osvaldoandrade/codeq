package tasks

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// giveBack posts body to one of the routes that end a delivery, as the worker
// that holds the task.
func giveBack(t *testing.T, svc *mockSchedulerService, handle func(leaseHolder) gin.HandlerFunc, body string) *httptest.ResponseRecorder {
	t.Helper()
	c, rec := newTestContext(t, bytes.NewBufferString(body))
	c.Params = gin.Params{{Key: "id", Value: scopeTaskID}}
	c.Set("tenantID", scopeTenant)
	setWorkerClaims(c, scopeWorkerID, []string{"*"})
	handle(svc)(c)
	return rec
}

func deferHandler(s leaseHolder) gin.HandlerFunc   { return NewDeferController(s).Handle }
func abandonHandler(s leaseHolder) gin.HandlerFunc { return NewAbandonController(s).Handle }
func nackHandler(s leaseHolder) gin.HandlerFunc    { return NewNackController(s).Handle }

// TestReturnsSayWhereTheTaskWent: the three routes that give a task back
// answer 200 with where it is now. Only defer tells a deferral apart; a task
// that has no deferrals left answers as a nack does, on every route.
func TestReturnsSayWhereTheTaskWent(t *testing.T) {
	task := &domain.Task{Deferrals: 4}
	deferred := coretask.Returned{Task: task, DelaySeconds: 30, Deferred: true}
	counted := coretask.Returned{Task: task, DelaySeconds: 30}
	dead := coretask.Returned{Task: task, DeadLettered: true}
	stopped := coretask.Returned{Task: task, Cancelled: true}
	for _, tc := range []struct {
		name   string
		handle func(leaseHolder) gin.HandlerFunc
		result coretask.Returned
		want   string
	}{
		{"defer", deferHandler, deferred, `{"status":"deferred","delaySeconds":30,"deferrals":4}`},
		{"defer without deferrals left", deferHandler, counted, `{"status":"requeued","delaySeconds":30,"deferrals":4}`},
		{"defer on the last delivery", deferHandler, dead, `{"status":"dlq","delaySeconds":0,"deferrals":4}`},
		{"nack", nackHandler, counted, `{"status":"requeued","delaySeconds":30}`},
		{"nack on the last delivery", nackHandler, dead, `{"status":"dlq","delaySeconds":0}`},
		{"abandon", abandonHandler, coretask.Returned{Task: task, Deferred: true}, `{"status":"requeued"}`},
		{"abandon on the last delivery", abandonHandler, dead, `{"status":"dlq"}`},
		{"defer of a cancelled task", deferHandler, stopped, `{"status":"cancelled","delaySeconds":0,"deferrals":4}`},
		{"nack of a cancelled task", nackHandler, stopped, `{"status":"cancelled","delaySeconds":0}`},
		{"abandon of a cancelled task", abandonHandler, stopped, `{"status":"cancelled"}`},
	} {
		rec := giveBack(t, &mockSchedulerService{returned: tc.result}, tc.handle, `{}`)
		if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != tc.want {
			t.Errorf("%s: %d %s, want 200 %s", tc.name, rec.Code, rec.Body.String(), tc.want)
		}
	}
}

func TestDeferPassesTheDelayAndTheReason(t *testing.T) {
	svc := &mockSchedulerService{returned: coretask.Returned{Deferred: true}}
	if rec := giveBack(t, svc, deferHandler, `{"delaySeconds":45,"reason":"no room"}`); rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if svc.deferred.delaySeconds != 45 || svc.deferred.reason != "no room" {
		t.Fatalf("scheduler asked for %+v", svc.deferred)
	}
}

// TestNackPassesItsOptions: retryable is true unless the body says false.
func TestNackPassesItsOptions(t *testing.T) {
	for body, want := range map[string]coretask.Nack{
		``:                                      {},
		`{}`:                                    {},
		`{"delaySeconds":45,"reason":"busy"}`:   {DelaySeconds: 45, Reason: "busy"},
		`{"retryable":true,"delaySeconds":5}`:   {DelaySeconds: 5},
		`{"retryable":null}`:                    {},
		`{"retryable":false,"reason":"no row"}`: {NotRetryable: true, Reason: "no row"},
		`{"backoff":true}`:                      {Backoff: true},
		`{"backoff":true,"delaySeconds":3}`:     {Backoff: true, DelaySeconds: 3},
	} {
		svc := &mockSchedulerService{}
		if rec := giveBack(t, svc, nackHandler, body); rec.Code != http.StatusOK || svc.nacked != want {
			t.Errorf("%s: %d, scheduler asked for %+v; want %+v", body, rec.Code, svc.nacked, want)
		}
	}
	expectCode(t, "retryable that is no boolean", giveBack(t, &mockSchedulerService{}, nackHandler, `{"retryable":"no"}`), domain.ErrInvalidRequest)
}

func TestDeferRefusesWhatNackRefuses(t *testing.T) {
	svc := &mockSchedulerService{leaseFunc: func(op, _, _, _ string) error {
		t.Errorf("a refused %s reached the scheduler", op)
		return nil
	}}
	for name, body := range map[string]string{"malformed": `{"delaySeconds":`, "a delay that is no number": `{"delaySeconds":"soon"}`} {
		for route, handle := range map[string]func(leaseHolder) gin.HandlerFunc{"defer": deferHandler, "nack": nackHandler} {
			expectCode(t, route+", "+name, giveBack(t, svc, handle, body), domain.ErrInvalidRequest)
		}
	}
	c, rec := newTestContext(t, bytes.NewBufferString(`{}`))
	NewDeferController(svc).Handle(c)
	expectError(t, "defer without worker claims", rec, domain.ErrUnauthorized)
}

// TestCreatePassesMaxDeferrals: alone and per item of a batch.
func TestCreatePassesMaxDeferrals(t *testing.T) {
	var seen []int
	svc := &mockSchedulerService{createFunc: func(ctx context.Context, _ domain.Command, _ string, _ int, _ string, _ int, _, _, _ string, _ time.Time, _ int, _ string) (*domain.Task, error) {
		seen = append(seen, coretask.RequestedMaxDeferrals(ctx))
		return &domain.Task{ID: "t"}, nil
	}}
	c, rec := newTestContext(t, bytes.NewBufferString(`{"command":"render","payload":1,"maxDeferrals":7}`))
	NewCreateTaskController(svc).Handle(c)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	c, rec = newTestContext(t, bytes.NewBufferString(`{"tasks":[{"command":"render","payload":1,"maxDeferrals":3},{"command":"render","payload":1}]}`))
	NewBatchCreateTaskController(svc, testLimits).Handle(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("batch create: %d %s", rec.Code, rec.Body.String())
	}
	if len(seen) != 3 || seen[0] != 7 || seen[1] != 3 || seen[2] != 0 {
		t.Fatalf("maxDeferrals seen %v, want [7 3 0]", seen)
	}
}
