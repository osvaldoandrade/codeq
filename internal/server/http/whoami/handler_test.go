package whoami

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
	"github.com/osvaldoandrade/codeq/pkg/auth"
)

// TestOpenAPIHasTheFieldsOfTheTypes: the document of the HTTP API has the fields
// that this handler answers.
func TestOpenAPIHasTheFieldsOfTheTypes(t *testing.T) {
	openapi.API(t).CheckTypes(t, map[string]any{"Identity": answer{}})
}

// oneToken accepts the token "t" with these claims.
type oneToken struct{ claims *auth.Claims }

func (v oneToken) Validate(token string) (*auth.Claims, error) {
	if v.claims == nil || token != "t" {
		return nil, errors.New("invalid token")
	}
	return v.claims, nil
}

func ask(t *testing.T, claims *auth.Claims, header http.Header) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.GET("/whoami", middleware.AnyTokenMiddleware(oneToken{claims}, nil), Handle)
	request := httptest.NewRequest(http.MethodGet, "/whoami", http.NoBody)
	request.Header = header
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, request)
	return recorder
}

func TestTheAnswerIsWhatTheTokenSays(t *testing.T) {
	bearer := http.Header{"Authorization": {"Bearer t"}}
	expires := time.Date(2026, 12, 25, 12, 0, 0, 0, time.FixedZone("BRT", -3*60*60))
	for _, tc := range []struct {
		name   string
		claims *auth.Claims
		header http.Header
		status int
		body   string
	}{
		{
			name: "everything a token can say",
			claims: &auth.Claims{
				Subject: "ana", Email: "ana@acme.example", Issuer: "https://issuer.example", ExpiresAt: expires,
				Scopes: []string{auth.ScopeQueuesRead, auth.ScopeDLQManage}, EventTypes: []string{"render"},
				Raw: map[string]any{"tid": "acme", "role": " admin ", "phone": "not repeated"},
			},
			header: bearer, status: http.StatusOK,
			body: `{"subject":"ana","email":"ana@acme.example","tenantId":"acme","role":"ADMIN",` +
				`"scopes":["codeq:queues:read","codeq:dlq:manage"],"eventTypes":["render"],"expiresAt":"2026-12-25T15:00:00Z"}`,
		},
		{
			name:   "a token of the static provider with nothing in it",
			claims: &auth.Claims{Subject: "static"},
			header: bearer, status: http.StatusOK,
			body: `{"subject":"static","tenantId":"static","scopes":[]}`,
		},
		{
			// The scopes of this token decide whether it works on tasks.
			name:   "worker scopes and no claim eventTypes",
			claims: &auth.Claims{Subject: "static", Scopes: []string{auth.ScopeClaim}},
			header: bearer, status: http.StatusOK,
			body: `{"subject":"static","tenantId":"static","scopes":["codeq:claim"]}`,
		},
		{
			// This one claims nothing, and the answer shows the difference.
			name:   "worker scopes and a claim eventTypes that is empty",
			claims: &auth.Claims{Subject: "static", Scopes: []string{auth.ScopeClaim}, EventTypes: []string{}},
			header: bearer, status: http.StatusOK,
			body: `{"subject":"static","tenantId":"static","scopes":["codeq:claim"],"eventTypes":[]}`,
		},
		{
			name:   "a role in a header is not in the token",
			claims: &auth.Claims{Subject: "static"},
			header: http.Header{"Authorization": {"Bearer t"}, "X-Role": {"ADMIN"}}, status: http.StatusOK,
			body: `{"subject":"static","tenantId":"static","scopes":[]}`,
		},
		{
			name:   "another token",
			claims: &auth.Claims{Subject: "static"},
			header: http.Header{"Authorization": {"Bearer other"}}, status: http.StatusUnauthorized,
			body: `{"error":"unauthorized","message":"invalid token"}`,
		},
	} {
		got := ask(t, tc.claims, tc.header)
		if got.Code != tc.status || got.Body.String() != tc.body {
			t.Errorf("%s: %d %s; want %d %s", tc.name, got.Code, got.Body.String(), tc.status, tc.body)
		}
	}
}

// Without the middleware nobody has looked at the token, so nothing is said.
func TestARouteWithoutTheMiddlewareSaysNothing(t *testing.T) {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.GET("/whoami", Handle)
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/whoami", http.NoBody))
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("%d %s, want 401", recorder.Code, recorder.Body.String())
	}
}
