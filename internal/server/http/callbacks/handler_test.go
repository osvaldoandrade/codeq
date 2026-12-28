package callbacks

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	testTenant = "acme"
	testEvent  = "evt-00112233445566ff-t-1"
)

// fakeService remembers the last call and answers with page or err.
type fakeService struct {
	page  *callback.Page
	err   error
	asked map[string]any
}

func (f *fakeService) List(_ context.Context, tenantID string, state callback.State, limit int, cursor string) (*callback.Page, error) {
	f.asked = map[string]any{"tenant": tenantID, "state": state, "limit": limit, "cursor": cursor}
	return f.page, f.err
}

func (f *fakeService) Redeliver(_ context.Context, tenantID, eventID string) error {
	f.asked = map[string]any{"tenant": tenantID, "id": eventID}
	return f.err
}

// serve sends one request of testTenant.
func serve(t *testing.T, service Service, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	h := NewHandler(service)
	engine := gin.New()
	engine.Use(func(c *gin.Context) { c.Set("tenantID", testTenant) })
	engine.GET("/callbacks", h.List)
	engine.POST("/callbacks/:id/redeliver", h.Redeliver)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec
}

func expectAsked(t *testing.T, f *fakeService, want map[string]any) {
	t.Helper()
	if len(f.asked) != len(want) {
		t.Fatalf("the service was asked for %v, want %v", f.asked, want)
	}
	for field, value := range want {
		if f.asked[field] != value {
			t.Errorf("the service was asked for %v, want %v", f.asked, want)
		}
	}
}

func TestListShowsWhereTheCallbacksStand(t *testing.T) {
	at := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	refused := callback.Delivery{
		ID: testEvent, Type: callback.TaskDeadLettered, TenantID: testTenant, TaskID: "t-1", Command: "render",
		Webhook: "https://hooks.example.com/render?key=k", TraceParent: "00-trace", OccurredAt: at, DueAt: at.Add(time.Hour),
		Attempts: 5, LastAttemptAt: at.Add(time.Minute), LastError: "answered 500", RoundStartedAt: at,
	}
	untried := callback.Delivery{
		ID: "evt-0123456789abcdef-t-2", Type: callback.TaskCompleted, TaskID: "t-2", Command: "render", Webhook: "https://hooks.example.com/render", OccurredAt: at, DueAt: at,
	}
	for state, tc := range map[callback.State]struct {
		page callback.Page
		want string
	}{
		callback.StateFailed: {
			callback.Page{Deliveries: []callback.Delivery{refused}},
			`{"callbacks":[{"id":"` + testEvent + `","type":"task.dead_lettered","state":"failed","taskId":"t-1","command":"render",` +
				`"webhook":"https://hooks.example.com/render?key=k","occurredAt":"2026-12-25T10:00:00Z","attempts":5,` +
				`"lastAttemptAt":"2026-12-25T10:01:00Z","lastError":"answered 500"}]}`,
		},
		callback.StatePending: {
			callback.Page{Deliveries: []callback.Delivery{untried}, NextCursor: "more"},
			`{"callbacks":[{"id":"evt-0123456789abcdef-t-2","type":"task.completed","state":"pending","taskId":"t-2","command":"render",` +
				`"webhook":"https://hooks.example.com/render","occurredAt":"2026-12-25T10:00:00Z","attempts":0,` +
				`"nextAttemptAt":"2026-12-25T10:00:00Z"}],"nextCursor":"more"}`,
		},
	} {
		service := &fakeService{page: &tc.page}
		rec := serve(t, service, http.MethodGet, "/callbacks?state="+string(state)+"&limit=20&cursor=from-here")
		if rec.Code != http.StatusOK || rec.Body.String() != tc.want {
			t.Errorf("%s: %d\n%s\nwant\n%s", state, rec.Code, rec.Body.String(), tc.want)
		}
		expectAsked(t, service, map[string]any{"tenant": testTenant, "state": state, "limit": 20, "cursor": "from-here"})
	}
}

func TestOpenAPIHasTheFieldsOfTheTypes(t *testing.T) {
	openapi.API(t).CheckTypes(t, map[string]any{
		"CallbackPage":        listing{},
		"Callback":            view{},
		"RedeliveredCallback": redelivery{},
	})
}

func TestListWithoutCallbacks(t *testing.T) {
	service := &fakeService{page: &callback.Page{}}
	rec := serve(t, service, http.MethodGet, "/callbacks?state=pending")
	if rec.Code != http.StatusOK || rec.Body.String() != `{"callbacks":[]}` {
		t.Errorf("%d %s", rec.Code, rec.Body.String())
	}
	expectAsked(t, service, map[string]any{"tenant": testTenant, "state": callback.StatePending, "limit": 0, "cursor": ""})
}

func TestRedeliver(t *testing.T) {
	service := &fakeService{}
	rec := serve(t, service, http.MethodPost, "/callbacks/"+testEvent+"/redeliver")
	if rec.Code != http.StatusAccepted || rec.Body.String() != `{"id":"`+testEvent+`","state":"pending"}` {
		t.Errorf("%d %s", rec.Code, rec.Body.String())
	}
	expectAsked(t, service, map[string]any{"tenant": testTenant, "id": testEvent})
}

func TestRefusals(t *testing.T) {
	const (
		listed      = "/callbacks?state=failed"
		redelivered = "/callbacks/" + testEvent + "/redeliver"
	)
	for name, tc := range map[string]struct {
		method, path string
		err          error
		status       int
		code         *domain.Error
	}{
		"no state":              {http.MethodGet, "/callbacks", nil, http.StatusBadRequest, domain.ErrInvalidRequest},
		"unknown state":         {http.MethodGet, "/callbacks?state=delivered", nil, http.StatusBadRequest, domain.ErrInvalidRequest},
		"a limit in words":      {http.MethodGet, listed + "&limit=all", nil, http.StatusBadRequest, domain.ErrInvalidRequest},
		"a limit of zero":       {http.MethodGet, listed + "&limit=0", nil, http.StatusBadRequest, domain.ErrInvalidRequest},
		"a cursor that is none": {http.MethodGet, listed, domain.ErrInvalidCursor, http.StatusBadRequest, domain.ErrInvalidRequest},
		"the store fails":       {http.MethodGet, listed, errors.New("disk"), http.StatusInternalServerError, domain.ErrInternal},
		"no such callback":      {http.MethodPost, redelivered, domain.ErrNotFound, http.StatusNotFound, domain.ErrNotFound},
		"not available yet":     {http.MethodPost, redelivered, domain.ErrFeatureUnavailable, http.StatusServiceUnavailable, domain.ErrFeatureUnavailable},
	} {
		rec := serve(t, &fakeService{err: tc.err}, tc.method, tc.path)
		var body domain.Error
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != tc.status || body.Code != tc.code.Code || body.Message == "" {
			t.Errorf("%s: %d %s, want %d %s", name, rec.Code, rec.Body.String(), tc.status, tc.code.Code)
		}
	}
}
