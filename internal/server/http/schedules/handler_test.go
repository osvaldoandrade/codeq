package schedules

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	"github.com/osvaldoandrade/codeq/internal/webhookpolicy"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const testTenant = "acme"

// methodList and methodRun stand for the two routes that share their method
// with another one.
const (
	methodList = "LIST"
	methodRun  = "RUN"
)

type fakeService struct {
	spec    schedule.Spec
	created bool
	err     error
	listed  []schedule.Schedule
	asked   string // the last listing that was asked for
	// command is the one of the schedule a run finds.
	command domain.Command
	ran     string
}

func (f *fakeService) Upsert(_ context.Context, tenant, name string, spec schedule.Spec) (schedule.Schedule, bool, error) {
	f.spec = spec
	return schedule.Schedule{ScheduleID: tenant + "." + name, TenantID: tenant, Name: name, Spec: spec}, f.created, f.err
}

func (f *fakeService) Get(_ context.Context, tenant, name string) (schedule.Schedule, error) {
	return schedule.Schedule{ScheduleID: tenant + "." + name}, f.err
}

func (f *fakeService) List(_ context.Context, tenant string) ([]schedule.Schedule, error) {
	f.asked = "every one of " + tenant
	return append([]schedule.Schedule{}, f.listed...), f.err
}

func (f *fakeService) ListPage(_ context.Context, tenant string, limit int, cursor string) (schedule.Page, error) {
	f.asked = fmt.Sprintf("%d of %s behind %q", limit, tenant, cursor)
	return schedule.Page{Schedules: append([]schedule.Schedule{}, f.listed...), NextCursor: "next"}, f.err
}

func (f *fakeService) Delete(context.Context, string, string) error { return f.err }

func (f *fakeService) Run(_ context.Context, tenant, name string, grant schedule.CommandGrant) (*domain.Task, error) {
	if f.err != nil {
		return nil, f.err
	}
	if !grant.MayCreate(f.command) {
		return nil, fmt.Errorf("run: %w", &schedule.CommandDeniedError{Command: f.command})
	}
	f.ran = tenant + "." + name
	return &domain.Task{ID: "task-1", Command: f.command, Status: domain.StatusPending, TenantID: tenant}, nil
}

func serve(t *testing.T, svc Service, method, body string) *httptest.ResponseRecorder {
	t.Helper()
	path := "/schedules/nightly"
	switch method {
	case methodList:
		method, path = http.MethodGet, "/schedules"
	case methodRun:
		method, path = http.MethodPost, path+"/run"
	}
	return serveAt(t, svc, method, path, body)
}

func serveAt(t *testing.T, svc Service, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	h := NewHandler(svc)
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("tenantID", testTenant) })
	r.PUT("/schedules/:name", h.Upsert)
	r.GET("/schedules/:name", h.Get)
	r.GET("/schedules", h.List)
	r.DELETE("/schedules/:name", h.Delete)
	r.POST("/schedules/:name/run", h.Run)
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func TestUpsertStatusAndStrictDecoding(t *testing.T) {
	svc := &fakeService{created: true}
	rec := serve(t, svc, http.MethodPut, `{"cron":"@hourly","command":"SYNC","payload":{"a":1}}`)
	if rec.Code != http.StatusCreated || svc.spec.Command != "SYNC" || string(svc.spec.Payload) != `{"a":1}` {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	svc.created = false
	if rec := serve(t, svc, http.MethodPut, `{"cron":"@hourly","command":"SYNC"}`); rec.Code != http.StatusOK {
		t.Fatalf("update: %d", rec.Code)
	}
	for _, body := range []string{`{`, `{"cron":"@hourly","bogus":1}`, `{"cron":"@hourly"}{"cron":"@daily"}`} {
		if rec := serve(t, svc, http.MethodPut, body); rec.Code != http.StatusBadRequest || codeOf(t, rec) != "invalid_request" {
			t.Fatalf("body %s: %d %s, want 400 invalid_request", body, rec.Code, rec.Body.String())
		}
	}
	tooLarge := `{"command":"` + strings.Repeat("x", maxRequestBytes) + `"}`
	if rec := serve(t, svc, http.MethodPut, tooLarge); rec.Code != http.StatusRequestEntityTooLarge || codeOf(t, rec) != "payload_too_large" {
		t.Fatalf("oversized body: %d %s, want 413 payload_too_large", rec.Code, rec.Body.String())
	}
}

// codeOf returns the code of an error response, which always has a message.
func codeOf(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body domain.Error
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Message == "" {
		t.Fatalf("status %d body %s (%v); want a code and a message", rec.Code, rec.Body.String(), err)
	}
	return body.Code
}

func TestErrorMapping(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{&schedule.ValidationError{Field: "cron", Message: "bad"}, http.StatusUnprocessableEntity, "validation_failed"},
		{&schedule.NotFoundError{ScheduleID: "acme.nightly"}, http.StatusNotFound, "not_found"},
		{&schedule.UnavailableError{Reason: "schedule service not configured"}, http.StatusServiceUnavailable, "feature_unavailable"},
		{errors.New("disk"), http.StatusInternalServerError, "internal"},
	} {
		svc := &fakeService{err: tc.err}
		for _, method := range []string{http.MethodGet, http.MethodDelete, methodList, methodRun} {
			if rec := serve(t, svc, method, ""); rec.Code != tc.status || codeOf(t, rec) != tc.code {
				t.Fatalf("%s with %T: %d %s, want %d %s", method, tc.err, rec.Code, rec.Body.String(), tc.status, tc.code)
			}
		}
	}
	rec := serve(t, &fakeService{err: &schedule.ValidationError{Field: "timezone", Message: "bad"}}, http.MethodPut, `{"cron":"@hourly","command":"S"}`)
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body["field"] != "timezone" {
		t.Fatalf("422 body %s must name the field", rec.Body.String())
	}
}

func TestListAndDeleteShapes(t *testing.T) {
	rec := serve(t, &fakeService{}, methodList, "")
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"schedules":[]}` {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	if rec := serve(t, &fakeService{}, http.MethodDelete, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d", rec.Code)
	}
}

// A client from before the pages names neither a limit nor a cursor. It gets every
// schedule, in the answer that it knows.
func TestListWithoutAPageIsWhatItWas(t *testing.T) {
	svc := &fakeService{listed: []schedule.Schedule{{ScheduleID: "acme.a", Spec: schedule.Spec{Payload: []byte(`"<&>"`)}}, {ScheduleID: "acme.b"}}}
	before, err := json.Marshal(gin.H{"schedules": svc.listed})
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"", "?", "?limit=&cursor=", "?page=2", "?page=2&page=3", "?Limit=1", "?page=%zz", "?page=1;limit=1"} {
		svc.asked = ""
		if rec := serveAt(t, svc, http.MethodGet, "/schedules"+query, ""); rec.Code != http.StatusOK || rec.Body.String() != string(before) || svc.asked != "every one of acme" {
			t.Errorf("%q: %d %s (asked for %s), want %s", query, rec.Code, rec.Body, svc.asked, before)
		}
	}
}

func TestListWithALimitOrACursorAnswersOnePage(t *testing.T) {
	svc := &fakeService{listed: []schedule.Schedule{{ScheduleID: "acme.a", Version: 2}}}
	for query, asked := range map[string]string{
		"limit=2":              `2 of acme behind ""`,
		"limit=0":              `0 of acme behind ""`,
		"cursor=bGFzdA":        `0 of acme behind "bGFzdA"`,
		"limit=1&cursor=bGF":   `1 of acme behind "bGF"`,
		"limit=1&page=2&page=": `1 of acme behind ""`,
		"page=%zz&limit=1":     `1 of acme behind ""`,
	} {
		rec := serveAt(t, svc, http.MethodGet, "/schedules?"+query, "")
		var page schedule.Page
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || rec.Code != http.StatusOK || svc.asked != asked {
			t.Fatalf("%s: %d %s (asked for %s), %v; want %s", query, rec.Code, rec.Body, svc.asked, err, asked)
		}
		if len(page.Schedules) != 1 || page.Schedules[0].Version != 2 || page.NextCursor != "next" {
			t.Errorf("%s: %s, want the page", query, rec.Body)
		}
	}
	// A limit or a cursor that was dropped would answer with other schedules.
	for query, hint := range map[string]string{
		"limit=ten":         "invalid 'limit' (use 1 to 500)",
		"limit=1&limit=2":   "'limit' is given more than once",
		"cursor=a&cursor=b": "'cursor' is given more than once",
		"cursor=%zz":        "percent-encode",
	} {
		svc.asked = ""
		rec := serveAt(t, svc, http.MethodGet, "/schedules?"+query, "")
		if rec.Code != http.StatusBadRequest || codeOf(t, rec) != "invalid_request" || !strings.Contains(rec.Body.String(), hint) || svc.asked != "" {
			t.Errorf("%s: %d %s (asked for %q), want 400 with %q", query, rec.Code, rec.Body, svc.asked, hint)
		}
	}
	svc.err = domain.ErrInvalidCursor
	if rec := serveAt(t, svc, http.MethodGet, "/schedules?cursor=a", ""); rec.Code != http.StatusBadRequest || codeOf(t, rec) != "invalid_request" {
		t.Errorf("a cursor that the store refuses: %d %s", rec.Code, rec.Body)
	}
}

// TestUpsertPassesTheFiringFieldsOn: the fields of how slots fire reach the
// service as the client wrote them, and the ones they hold are checked as
// strictly as the rest.
func TestUpsertPassesTheFiringFieldsOn(t *testing.T) {
	svc := &fakeService{created: true}
	rec := serve(t, svc, http.MethodPut, `{"cron":"@hourly","command":"SYNC","jitterSeconds":60,"catchUp":{"policy":"all","max":5},"overlap":"skip"}`)
	if rec.Code != http.StatusCreated || svc.spec.JitterSeconds != 60 || svc.spec.Overlap != schedule.OverlapSkip ||
		svc.spec.CatchUp == nil || *svc.spec.CatchUp != (schedule.CatchUp{Policy: schedule.CatchUpAll, Max: 5}) {
		t.Fatalf("%d %s: stored %+v", rec.Code, rec.Body.String(), svc.spec)
	}
	if !strings.Contains(rec.Body.String(), `"jitterSeconds":60,"catchUp":{"policy":"all","max":5},"overlap":"skip"`) {
		t.Fatalf("the answer does not show the spec: %s", rec.Body.String())
	}
	if rec := serve(t, svc, http.MethodPut, `{"cron":"@hourly","command":"SYNC","catchUp":{"policy":"all","maximum":5}}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("an unknown field of catchUp: %d %s", rec.Code, rec.Body.String())
	}
}

func TestRunAnswersWithTheTask(t *testing.T) {
	svc := &fakeService{command: "SYNC"}
	rec := serve(t, svc, methodRun, "")
	var task domain.Task
	if err := json.Unmarshal(rec.Body.Bytes(), &task); err != nil || rec.Code != http.StatusAccepted || task.ID != "task-1" || task.Command != "SYNC" {
		t.Fatalf("run: %d %s", rec.Code, rec.Body.String())
	}
	if svc.ran != testTenant+".nightly" {
		t.Fatalf("ran %q; the tenant comes from the token and the name from the path", svc.ran)
	}
}

// TestUpsertAnswers400ForAWebhookTheOutboundPolicyRefuses: a webhook that is
// well formed but not allowed by the operator's policy is a bad request,
// answered with the rule that refused it and nothing of the URL's path.
func TestUpsertAnswers400ForAWebhookTheOutboundPolicyRefuses(t *testing.T) {
	policy, err := webhookpolicy.New(webhookpolicy.Config{DenyPrivateNetworks: true})
	if err != nil {
		t.Fatal(err)
	}
	denied := policy.Check("http://10.0.0.5/private-path")
	if denied == nil {
		t.Fatal("the policy allowed a private address")
	}
	svc := &fakeService{err: fmt.Errorf("upsert: %w", denied)}
	rec := serve(t, svc, http.MethodPut, `{"cron":"@hourly","command":"SYNC","webhook":"http://10.0.0.5/private-path"}`)
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %s: %v", rec.Body.String(), err)
	}
	if rec.Code != http.StatusBadRequest || body["field"] != "webhook" || body["error"] != "invalid_request" || !strings.HasPrefix(body["message"], "destination not allowed: ") {
		t.Fatalf("status %d body %s; want 400 naming the webhook field", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "private-path") {
		t.Fatalf("the answer repeats the path of the webhook: %s", rec.Body.String())
	}
}
