package schedules

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/pkg/auth"
)

// Access-security finding 7 (CFP-122 contracts §8): a schedule is a deferred
// create. An admin whose grant does not name a reserved cf- command exactly
// never schedules it; codeq:admin is held by tenant workloads (Tikti's legacy
// producer exchange), so it is not a platform grant.

func serveAs(t *testing.T, svc Service, claims *auth.Claims, body string) *httptest.ResponseRecorder {
	t.Helper()
	return serveRoute(t, svc, claims, http.MethodPut, "/schedules/nightly", body)
}

func serveRoute(t *testing.T, svc Service, claims *auth.Claims, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("tenantID", testTenant)
		if claims != nil {
			c.Set("userClaims", claims)
		}
	})
	r.PUT("/schedules/:name", NewHandler(svc).Upsert)
	r.POST("/schedules/:name/run", NewHandler(svc).Run)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec
}

func TestUpsertRefusesReservedCommandWithoutNamingGrant(t *testing.T) {
	grants := map[string]*auth.Claims{
		"no claims":    nil,
		"legacy admin": {Subject: "codefoundry:workload:x", Scopes: []string{"codeq:admin"}},
		"role admin":   {Subject: "producer-dev", Raw: map[string]any{"role": "ADMIN"}},
		"wildcard":     {Subject: "legacy", EventTypes: []string{"*"}},
		"other name":   {Subject: "logs", EventTypes: []string{"cf-logs"}},
	}
	for name, claims := range grants {
		for _, cmd := range []string{"cf-communications", "CF-Communications", " cf-communications"} {
			svc := &fakeService{created: true}
			rec := serveAs(t, svc, claims, `{"cron":"@hourly","command":"`+cmd+`"}`)
			if rec.Code != http.StatusForbidden || svc.spec.Command != "" || !strings.Contains(rec.Body.String(), "event_type_not_allowed") {
				t.Fatalf("%s %q: status=%d body=%s stored=%q, want 403 and nothing stored", name, cmd, rec.Code, rec.Body.String(), svc.spec.Command)
			}
		}
	}
}

func TestUpsertKeepsOrdinaryAndNamedCommands(t *testing.T) {
	admin := &auth.Claims{Subject: "codefoundry:workload:x", Scopes: []string{"codeq:admin"}}
	svc := &fakeService{created: true}
	if rec := serveAs(t, svc, admin, `{"cron":"@hourly","command":"SYNC"}`); rec.Code != http.StatusCreated || svc.spec.Command != "SYNC" {
		t.Fatalf("ordinary: status=%d", rec.Code)
	}
	named := &auth.Claims{Subject: "platform", EventTypes: []string{"cf-communications"}}
	svc = &fakeService{created: true}
	if rec := serveAs(t, svc, named, `{"cron":"@hourly","command":"cf-communications"}`); rec.Code != http.StatusCreated || svc.spec.Command != "cf-communications" {
		t.Fatalf("named: status=%d", rec.Code)
	}
}

// The platform stores a schedule of a reserved command under a tenant, and an
// admin of the tenant sees it. Running it would forge a platform task all the
// same.
func TestRunNeedsAGrantThatNamesAReservedCommand(t *testing.T) {
	const path = "/schedules/nightly/run"
	for name, claims := range map[string]*auth.Claims{
		"no claims":    nil,
		"legacy admin": {Subject: "codefoundry:workload:x", Scopes: []string{"codeq:admin"}},
		"wildcard":     {Subject: "legacy", EventTypes: []string{"*"}},
	} {
		svc := &fakeService{command: "cf-communications"}
		rec := serveRoute(t, svc, claims, http.MethodPost, path, "")
		if rec.Code != http.StatusForbidden || svc.ran != "" || !strings.Contains(rec.Body.String(), "event_type_not_allowed") {
			t.Fatalf("%s: %d %s, ran %q; want 403 and no run", name, rec.Code, rec.Body.String(), svc.ran)
		}
	}
	svc := &fakeService{command: "cf-communications"}
	named := &auth.Claims{Subject: "platform", EventTypes: []string{"cf-communications"}}
	if rec := serveRoute(t, svc, named, http.MethodPost, path, ""); rec.Code != http.StatusAccepted || svc.ran == "" {
		t.Fatalf("a grant that names the command: %d %s", rec.Code, rec.Body.String())
	}
}
