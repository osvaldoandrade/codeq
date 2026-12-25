package tasks

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// fakeQueueControl returns err from every operation and remembers what it was
// asked for.
type fakeQueueControl struct {
	err    error
	cmd    domain.Command
	tenant string
	by     string
	reason string
	state  domain.QueueState
	limit  int
	calls  int
}

func (f *fakeQueueControl) asked(cmd domain.Command, tenantID, by string) {
	f.calls++
	f.cmd, f.tenant, f.by = cmd, tenantID, by
}

func (f *fakeQueueControl) Available() error { return f.err }

func (f *fakeQueueControl) Pause(_ context.Context, cmd domain.Command, tenantID, by, reason string) (domain.QueuePause, error) {
	f.asked(cmd, tenantID, by)
	f.reason = reason
	at := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	return domain.QueuePause{Paused: true, PausedAt: &at, PausedBy: "the first one", PauseReason: "bad deploy"}, f.err
}

func (f *fakeQueueControl) Resume(_ context.Context, cmd domain.Command, tenantID, by, reason string) error {
	f.asked(cmd, tenantID, by)
	f.reason = reason
	return f.err
}

func (f *fakeQueueControl) Purge(_ context.Context, cmd domain.Command, tenantID, by string, state domain.QueueState, limit int) (*domain.QueuePurge, error) {
	f.asked(cmd, tenantID, by)
	f.state, f.limit = state, limit
	if f.err != nil {
		return nil, f.err
	}
	return &domain.QueuePurge{Purged: 7, Remaining: true}, nil
}

// askQueue sends one request of alice, of dlqAdminTenant, for the queue command.
func askQueue(t *testing.T, handle gin.HandlerFunc, command, query, body string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/"+query, strings.NewReader(body))
	c.Params = gin.Params{{Key: keyCommand, Value: command}}
	c.Set("tenantID", dlqAdminTenant)
	c.Set("userClaims", &auth.Claims{Subject: "alice"})
	handle(c)
	return rec
}

func TestPauseAndResumeQueueControllers(t *testing.T) {
	for name, tc := range map[string]struct {
		handle func(queueController) gin.HandlerFunc
		answer string
	}{
		"pause": {
			func(svc queueController) gin.HandlerFunc { return NewPauseQueueController(svc).Handle },
			`{"command":"SYNC","paused":true,"pausedAt":"2026-12-25T10:00:00Z","pausedBy":"the first one","pauseReason":"bad deploy"}`,
		},
		"resume": {
			func(svc queueController) gin.HandlerFunc { return NewResumeQueueController(svc).Handle },
			`{"command":"SYNC","paused":false}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			for body, reason := range map[string]string{"": "", "{}": "", `{"reason":"fixed"}`: "fixed"} {
				svc := &fakeQueueControl{}
				rec := askQueue(t, tc.handle(svc), " SYNC ", "", body)
				if rec.Code != http.StatusOK || rec.Body.String() != tc.answer {
					t.Errorf("body %q: %d %s, want %s", body, rec.Code, rec.Body.String(), tc.answer)
				}
				if svc.cmd != "SYNC" || svc.tenant != dlqAdminTenant || svc.by != "alice" || svc.reason != reason {
					t.Errorf("body %q: the service was asked for %+v", body, svc)
				}
			}
			for what, req := range map[string]struct{ command, body string }{
				"no command":               {" ", ""},
				"a body that is not JSON":  {"SYNC", "reason"},
				"a reason that is no text": {"SYNC", `{"reason":5}`},
			} {
				svc := &fakeQueueControl{}
				rec := askQueue(t, tc.handle(svc), req.command, "", req.body)
				if rec.Code != http.StatusBadRequest || errorBody(t, rec) != domain.ErrInvalidRequest.Code || svc.calls != 0 {
					t.Errorf("%s: %d %s after %d calls", what, rec.Code, rec.Body.String(), svc.calls)
				}
			}
			expectQueueErrors(t, tc.handle, "")
		})
	}
}

func TestPurgeQueueController(t *testing.T) {
	handle := func(svc queueController) gin.HandlerFunc { return NewPurgeQueueController(svc).Handle }
	for query, limit := range map[string]int{"?state=dlq": 0, "?state=dlq&limit=": 0, "?state=dlq&limit=25": 25, "?state=dlq&limit=-1": -1} {
		svc := &fakeQueueControl{}
		rec := askQueue(t, handle(svc), " SYNC ", query, "")
		if rec.Code != http.StatusOK || rec.Body.String() != `{"purged":7,"remaining":true}` {
			t.Errorf("%s: %d %s", query, rec.Code, rec.Body.String())
		}
		if svc.cmd != "SYNC" || svc.tenant != dlqAdminTenant || svc.by != "alice" || svc.state != domain.QueueStateDLQ || svc.limit != limit {
			t.Errorf("%s: the service was asked for %+v", query, svc)
		}
	}
	for what, req := range map[string]struct{ command, query string }{
		"no command":           {" ", "?state=ready"},
		"a limit of zero":      {"SYNC", "?state=ready&limit=0"},
		"a limit in words":     {"SYNC", "?state=ready&limit=all"},
		"a limit out of range": {"SYNC", "?state=ready&limit=99999999999999999999"},
	} {
		svc := &fakeQueueControl{}
		rec := askQueue(t, handle(svc), req.command, req.query, "")
		if rec.Code != http.StatusBadRequest || errorBody(t, rec) != domain.ErrInvalidRequest.Code || svc.calls != 0 {
			t.Errorf("%s: %d %s after %d calls", what, rec.Code, rec.Body.String(), svc.calls)
		}
	}
	expectQueueErrors(t, handle, "?state=ready")
}

// expectQueueErrors checks how an operation reports what the service returns.
func expectQueueErrors(t *testing.T, handle func(queueController) gin.HandlerFunc, query string) {
	t.Helper()
	for want, err := range map[*domain.Error]error{
		domain.ErrInvalidPurgeState:  domain.ErrInvalidPurgeState,
		domain.ErrFeatureUnavailable: domain.ErrFeatureUnavailable,
		domain.ErrLeaderUnavailable:  &fakeLeaderHint{url: "http://leader"},
		domain.ErrInternal:           errors.New("disk"),
	} {
		expectError(t, want.Code, askQueue(t, handle(&fakeQueueControl{err: err}), "SYNC", query, ""), want)
	}
}

// The requests of a cluster that is not ready end before the next handler, which
// is the one that sends them to the leader.
func TestRequireQueueControl(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		passed bool
	}{
		{nil, http.StatusNoContent, true},
		{domain.ErrFeatureUnavailable, http.StatusServiceUnavailable, false},
	} {
		gin.SetMode(gin.TestMode)
		engine, passed := gin.New(), false
		engine.POST("/", RequireQueueControl(&fakeQueueControl{err: tc.err}), func(c *gin.Context) {
			passed = true
			c.Status(http.StatusNoContent)
		})
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", nil))
		if rec.Code != tc.status || passed != tc.passed {
			t.Errorf("%v: %d, passed on: %v; want %d and %v", tc.err, rec.Code, passed, tc.status, tc.passed)
		}
	}
}
