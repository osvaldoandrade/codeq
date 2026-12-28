package audit

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const listRoute = "/admin/audit"

// listEngine serves the listing to a caller whose token holds scopes.
func listEngine(trail Trail, scopes ...string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set("tenantID", testTenant)
		c.Set("userClaims", &auth.Claims{Subject: "ops@acme", Scopes: scopes})
	})
	scope := middleware.OperatorForAllTenants(middleware.RequireScope(auth.ScopeQueuesRead))
	engine.GET(listRoute, scope, Record(trail, nil), NewHandler(trail).List)
	return engine
}

func TestListAsksForWhatTheRequestNames(t *testing.T) {
	at := time.Date(2026, 7, 1, 12, 30, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		query url.Values
		want  audit.Query
	}{
		"nothing": {nil, audit.Query{TenantID: testTenant}},
		"everything": {url.Values{
			"since": {"2026-07-01T14:30:00+02:00"}, "until": {"2026-07-01T12:30:00.000000005Z"}, "action": {"topic.delete"},
			"actor": {"jane@acme"}, "target": {"billing/events"}, "limit": {"7"}, "cursor": {"abc"},
		}, audit.Query{
			TenantID: testTenant, Since: at, Until: at.Add(5), Action: audit.TopicDelete, Actor: "jane@acme",
			Target: "billing/events", Limit: 7, Cursor: "abc",
		}},
		"every tenant": {url.Values{"allTenants": {"true"}}, audit.Query{TenantID: testTenant, AllTenants: true}},
		"empty values": {url.Values{"since": {""}, "limit": {""}, "action": {""}}, audit.Query{TenantID: testTenant}},
	} {
		trail := &fakeTrail{page: audit.Page{Records: []audit.Record{{ID: "r-1"}}, NextCursor: "next"}}
		rec := send(listEngine(trail, auth.ScopeQueuesRead, auth.ScopeOperator), http.MethodGet, listRoute+"?"+tc.query.Encode())
		if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Body.String(), `{"records":[{"id":"r-1"`) || !strings.HasSuffix(rec.Body.String(), `"nextCursor":"next"}`) {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
		got := trail.query
		if !got.Since.Equal(tc.want.Since) || !got.Until.Equal(tc.want.Until) {
			t.Errorf("%s: read from %s to %s, want %s to %s", name, got.Since, got.Until, tc.want.Since, tc.want.Until)
		}
		got.Since, got.Until, tc.want.Since, tc.want.Until = time.Time{}, time.Time{}, time.Time{}, time.Time{}
		if got != tc.want {
			t.Errorf("%s: asked for %+v, want %+v", name, got, tc.want)
		}
		if trail.opened != 0 {
			t.Errorf("%s: reading the trail is an action", name)
		}
	}
}

// A parameter that cannot be taken as it was meant is refused. A dropped or
// misread one would show other records than the caller asked for.
func TestListRefusesWhatItWouldMisread(t *testing.T) {
	for query, hint := range map[string]string{
		"since=yesterday":                       "invalid 'since' (use RFC3339",
		"until=2026-07-01T14:30:00+02:00":       "write a + in it as %2B",
		"limit=ten":                             "invalid 'limit'",
		"action=topic.purge":                    "topic.upsert, topic.delete",
		"action=topic.upsert&action=task.queue": "'action' is given more than once",
		"target=billing&user=jane":              "unknown parameter 'user' (use one of since, until, action, actor, target, limit, cursor, allTenants)",
		"Actor=jane":                            "unknown parameter 'Actor'",
		"since=%zz":                             "percent-encode",
	} {
		trail := &fakeTrail{}
		rec := send(listEngine(trail, auth.ScopeQueuesRead), http.MethodGet, listRoute+"?"+query)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), hint) || !strings.Contains(rec.Body.String(), `"invalid_request"`) {
			t.Errorf("%s: %d %s, want 400 with %q", query, rec.Code, rec.Body, hint)
		}
	}
}

func TestListAnswersTheErrorOfTheTrail(t *testing.T) {
	for err, status := range map[error]int{
		domain.ErrInvalidCursor:      http.StatusBadRequest,
		domain.ErrFeatureUnavailable: http.StatusServiceUnavailable,
		errors.New("disk"):           http.StatusInternalServerError,
	} {
		if rec := send(listEngine(&fakeTrail{err: err}, auth.ScopeQueuesRead), http.MethodGet, listRoute); rec.Code != status {
			t.Errorf("%v: %d %s, want %d", err, rec.Code, rec.Body, status)
		}
	}
}

func TestListNeedsItsScope(t *testing.T) {
	for _, tc := range []struct {
		scope, query string
		status       int
	}{
		{auth.ScopeQueuesRead, "", http.StatusOK},
		{auth.ScopeAdmin, "", http.StatusOK},
		{auth.ScopeDLQManage, "", http.StatusForbidden},
		{auth.ScopeOperator, "", http.StatusForbidden},
		{auth.ScopeAdmin, "?allTenants=true", http.StatusForbidden},
		{auth.ScopeOperator, "?allTenants=true", http.StatusOK},
	} {
		if rec := send(listEngine(&fakeTrail{}, tc.scope), http.MethodGet, listRoute+tc.query); rec.Code != tc.status {
			t.Errorf("%s with %q: %d, want %d", tc.scope, tc.query, rec.Code, tc.status)
		}
	}
}
