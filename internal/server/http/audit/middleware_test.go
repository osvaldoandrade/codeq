package audit

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/core/leadership"
	"github.com/osvaldoandrade/codeq/internal/leaderforward"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	testTenant = "acme"
	thingRoute = "/admin/things/:id"
)

// fakeTrail keeps what every action was closed with.
type fakeTrail struct {
	opened   int
	finished []finished
	query    audit.Query
	page     audit.Page
	err      error
}

type finished struct {
	record  audit.Record
	verdict audit.Verdict
	answer  audit.Answer
}

func (f *fakeTrail) Open(subject audit.Subject) *audit.Entry {
	f.opened++
	return audit.Open(subject, true, time.Now)
}

func (f *fakeTrail) Finish(_ context.Context, entry *audit.Entry, answer audit.Answer) {
	record, verdict := entry.Close(answer)
	f.finished = append(f.finished, finished{record, verdict, answer})
}

func (f *fakeTrail) List(_ context.Context, query audit.Query) (audit.Page, error) {
	f.query = query
	return f.page, f.err
}

// engineWith registers handlers for a write of thingRoute behind the trail, for
// a caller whose token was accepted.
func engineWith(trail Trail, handlers ...gin.HandlerFunc) *gin.Engine {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(gin.CustomRecoveryWithWriter(io.Discard, func(c *gin.Context, _ any) { c.AbortWithStatus(http.StatusInternalServerError) }))
	engine.Use(middleware.RequestIDMiddleware(), func(c *gin.Context) {
		c.Set("tenantID", testTenant)
		c.Set("userClaims", &auth.Claims{Subject: "ops@acme"})
	})
	actions := Actions{thingRoute: {http.MethodDelete: audit.TaskDelete}}
	behind := append([]gin.HandlerFunc{Record(trail, actions)}, handlers...)
	engine.DELETE(thingRoute, behind...)
	engine.GET(thingRoute, behind...)
	engine.POST("/admin/unnamed", behind...)
	engine.POST("/admin/unnamed/:id/parts/:part", behind...)
	return engine
}

func send(engine *gin.Engine, method, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, http.NoBody)
	req.Header.Set("X-Request-Id", "req-7")
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	return rec
}

func TestTheTrailLearnsWhoDidWhatToWhat(t *testing.T) {
	trail := &fakeTrail{}
	engine := engineWith(trail, func(c *gin.Context) {
		audit.FromContext(c.Request.Context()).Text("command", "SEND_INVOICE")
		c.Status(http.StatusNoContent)
	})
	if rec := send(engine, http.MethodDelete, "/admin/things/%20t-1"); rec.Code != http.StatusNoContent {
		t.Fatalf("status %d", rec.Code)
	}
	if len(trail.finished) != 1 {
		t.Fatalf("%d actions were finished, want 1", len(trail.finished))
	}
	got := trail.finished[0]
	want := audit.Record{TenantID: testTenant, Actor: "ops@acme", Action: audit.TaskDelete, Target: "t-1", RequestID: "req-7", Outcome: audit.Succeeded}
	want.ID, want.At, want.Detail = got.record.ID, got.record.At, got.record.Detail
	if got.verdict != audit.Owed || got.record.Detail["command"] != "SEND_INVOICE" || !sameRecord(got.record, want) {
		t.Fatalf("closed with %+v, verdict %d; want %+v", got.record, got.verdict, want)
	}
}

func sameRecord(a, b audit.Record) bool {
	a.Detail, b.Detail = nil, nil
	return a.ID == b.ID && a.At.Equal(b.At) && a.TenantID == b.TenantID && a.Actor == b.Actor && a.Action == b.Action &&
		a.Target == b.Target && a.RequestID == b.RequestID && a.Outcome == b.Outcome && a.Code == b.Code
}

func TestAReadIsNoAction(t *testing.T) {
	trail := &fakeTrail{}
	engine := engineWith(trail, func(c *gin.Context) {
		if audit.FromContext(c.Request.Context()) != nil {
			t.Error("a read has an audit entry")
		}
		c.Status(http.StatusOK)
	})
	if rec := send(engine, http.MethodGet, "/admin/things/t-1"); rec.Code != http.StatusOK || trail.opened != 0 {
		t.Fatalf("status %d, %d entries opened; want 200 and none", rec.Code, trail.opened)
	}
}

// A write that nobody named still leaves a record, under its method and path.
// Every parameter of a path is part of the target, and a path without one is
// an action on the whole tenant.
func TestAnUnnamedWriteIsRecordedByItsRoute(t *testing.T) {
	for path, want := range map[string]audit.Record{
		"/admin/unnamed":           {Action: "POST /admin/unnamed"},
		"/admin/unnamed/7/parts/b": {Action: "POST /admin/unnamed/:id/parts/:part", Target: "7/b"},
	} {
		trail := &fakeTrail{}
		send(engineWith(trail, func(c *gin.Context) { c.Status(http.StatusOK) }), http.MethodPost, path)
		if len(trail.finished) != 1 || trail.finished[0].record.Action != want.Action || trail.finished[0].record.Target != want.Target {
			t.Errorf("%s: finished %+v, want %+v", path, trail.finished, want)
		}
	}
}

func TestTheAnswerDecides(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	for name, tc := range map[string]struct {
		handler gin.HandlerFunc
		want    audit.Answer
	}{
		"success":         {func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{}) }, audit.Answer{}},
		"refusal":         {func(c *gin.Context) { apierror.Write(c, domain.ErrTaskInProgress) }, audit.Answer{Code: "task_in_progress"}},
		"unknown outcome": {func(c *gin.Context) { leaderforward.WriteError(c, domain.ErrOutcomeUnknown) }, audit.Answer{Code: "outcome_unknown"}},
		"the client left": {func(c *gin.Context) {
			c.Request = c.Request.WithContext(canceled)
			apierror.Write(c, canceled.Err())
		}, audit.Answer{Cut: true}},
		"a panic":                      {func(*gin.Context) { panic("a bug") }, audit.Answer{Cut: true}},
		"an error without a code":      {func(c *gin.Context) { c.Status(http.StatusConflict) }, audit.Answer{Code: "internal"}},
		"a refusal after half a reply": {func(c *gin.Context) { c.Writer.WriteHeaderNow(); apierror.Write(c, domain.ErrTaskNotFound) }, audit.Answer{Code: "task_not_found"}},
	} {
		t.Run(name, func(t *testing.T) {
			trail := &fakeTrail{}
			send(engineWith(trail, tc.handler), http.MethodDelete, "/admin/things/t-1")
			if len(trail.finished) != 1 || trail.finished[0].answer != tc.want {
				t.Fatalf("finished %+v, want the answer %+v", trail.finished, tc.want)
			}
		})
	}
}

type notLeader struct{ url string }

func (e notLeader) Error() string          { return "not the leader" }
func (e notLeader) LeaderHTTPAddr() string { return e.url }

func (e notLeader) RequireWriteLeader() error                  { return e }
func (e notLeader) RequireCurrentLeader(context.Context) error { return e }
func (e notLeader) LeadershipMark() leadership.Mark            { return leadership.Mark{} }

func (e notLeader) ConfirmLeadership(context.Context, leadership.Mark) error { return e }

// The leader runs a forwarded request itself, so it has the record, whatever it
// answers. A follower that could not forward it has nothing to record either.
func TestAForwardedActionIsTheLeadersToRecord(t *testing.T) {
	status := http.StatusNoContent
	leader := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
	defer leader.Close()
	forwarder := func(url string) *leaderforward.Forwarder {
		return leaderforward.New(leaderforward.Config{
			Peers: func() map[string]string { return map[string]string{"codeq-1": leader.URL} }, SelfID: "codeq-0",
			Groups: []leaderforward.Leadership{notLeader{url}},
		})
	}
	for _, tc := range []struct {
		name, leader string
		status       int
		want         audit.Answer
	}{
		{"done", leader.URL, http.StatusNoContent, audit.Answer{Relayed: true}},
		{"refused", leader.URL, http.StatusConflict, audit.Answer{Relayed: true}},
		{"no leader is known", "", http.StatusServiceUnavailable, audit.Answer{Code: "leader_unavailable"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status = tc.status
			trail := &fakeTrail{}
			gate := forwarder(tc.leader)
			rec := send(engineWith(trail, gate.Single(), func(c *gin.Context) { leaderforward.WriteError(c, notLeader{tc.leader}) }), http.MethodDelete, "/admin/things/t-1")
			if rec.Code != tc.status || len(trail.finished) != 1 {
				t.Fatalf("status %d, finished %+v", rec.Code, trail.finished)
			}
			if got := trail.finished[0]; got.answer != tc.want || got.verdict != audit.Silent {
				t.Fatalf("answer %+v, verdict %d; want %+v and nothing to tell", got.answer, got.verdict, tc.want)
			}
		})
	}
}

// A long name in the path is cut in the record and reaches the handler whole.
func TestAPathCannotFillTheTrail(t *testing.T) {
	trail := &fakeTrail{}
	long := strings.Repeat("x", 5000)
	send(engineWith(trail, func(c *gin.Context) {
		if c.Param("id") != long {
			t.Error("the handler got another target than the client sent")
		}
		apierror.Write(c, domain.ErrValidationFailed)
	}), http.MethodDelete, "/admin/things/"+long)
	if got := trail.finished[0].record; len(got.Target) > 300 || got.Code != "validation_failed" || got.Outcome != audit.Refused {
		t.Fatalf("record %+v, want a refusal with a bounded target", got)
	}
}
