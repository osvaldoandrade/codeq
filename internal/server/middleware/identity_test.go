package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/authclaims"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// identify sends the token x through AnyTokenMiddleware and returns the answer
// and what the handler learned.
func identify(t *testing.T, producer, worker auth.Validator) (*httptest.ResponseRecorder, Identity, bool) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	var identity Identity
	var reached bool
	engine.GET(routeWhoAmI, AnyTokenMiddleware(producer, worker), func(c *gin.Context) { identity, reached = GetIdentity(c) })
	request := httptest.NewRequest(http.MethodGet, routeWhoAmI, http.NoBody)
	request.Header.Set("Authorization", bearerX)
	request.Header.Set(roleHeader, roleAdmin)
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, request)
	return recorder, identity, reached
}

// TestEveryValidTokenIsIdentified: the tokens that every other route holds to a
// contract of their own are identified like the rest.
func TestEveryValidTokenIsIdentified(t *testing.T) {
	accepts := func(claims *auth.Claims) auth.Validator { return fakeValidator{"x": claims} }
	refuses := errValidator{err: errLeakyRefusal}
	down := errValidator{err: unavailable(time.Second)}
	controller := &auth.Claims{Subject: "controller", Scopes: []string{auth.ScopeTopicsManage}, Raw: map[string]any{testClaimTID: mwTenant}}
	publish := testBindingClaims(authclaims.PolicyPublish, "cflow-executar")
	subscribe := testBindingClaims(authclaims.PolicySubscribe, "cflow-executar")
	for name, tc := range map[string]struct {
		producer, worker auth.Validator
		want             *auth.Claims
		tenant, role     string
	}{
		"a producer":                         {accepts(legacyProducerClaims()), refuses, legacyProducerClaims(), "local-tenant", roleAdmin},
		"a worker":                           {refuses, accepts(legacyWorkerClaims()), legacyWorkerClaims(), "local-tenant", ""},
		"a worker, the other side is down":   {down, accepts(legacyWorkerClaims()), legacyWorkerClaims(), "local-tenant", ""},
		"a server without producers":         {nil, accepts(legacyWorkerClaims()), legacyWorkerClaims(), "local-tenant", ""},
		"one token with two sets of claims":  {accepts(legacyProducerClaims()), accepts(legacyWorkerClaims()), legacyProducerClaims(), "local-tenant", roleAdmin},
		"the topic controller":               {accepts(controller), refuses, controller, mwTenant, ""},
		"a binding-scoped token to publish":  {accepts(publish), refuses, publish, mwTenant, ""},
		"a binding-scoped token of a worker": {refuses, accepts(subscribe), subscribe, mwTenant, ""},
	} {
		recorder, got, reached := identify(t, tc.producer, tc.worker)
		if !reached || recorder.Code != http.StatusOK {
			t.Errorf("%s: %d %s", name, recorder.Code, recorder.Body.String())
			continue
		}
		if got.Claims.Subject != tc.want.Subject || got.TenantID != tc.tenant || got.Role != tc.role {
			t.Errorf("%s: subject %q, tenant %q, role %q; want %q, %q, %q", name, got.Claims.Subject, got.TenantID, got.Role, tc.want.Subject, tc.tenant, tc.role)
		}
	}
}

func TestATokenThatIsNotValidIsNotIdentified(t *testing.T) {
	refuses := errValidator{err: errLeakyRefusal}
	down := errValidator{err: unavailable(time.Second)}
	twoTenants := &auth.Claims{Subject: "s", Raw: map[string]any{testClaimTID: "a-tenant", testClaimTenantID: "another"}}
	broken := testBindingClaims(authclaims.PolicyPublish, "cflow-executar")
	broken.Raw[claimRole] = roleAdmin
	for name, tc := range map[string]struct {
		producer, worker auth.Validator
		want             *domain.Error
	}{
		"refused by both":                      {refuses, refuses, errInvalidToken},
		"refused by one and the other is down": {refuses, down, domain.ErrAuthUnavailable},
		"no validator at all":                  {nil, nil, errInvalidToken},
		"two tenants":                          {fakeValidator{"x": twoTenants}, refuses, errTenantClaims},
		"a binding that is not valid":          {fakeValidator{"x": broken}, refuses, domain.ErrBindingScopeDenied},
	} {
		recorder, _, reached := identify(t, tc.producer, tc.worker)
		if reached {
			t.Errorf("%s: the handler ran", name)
		}
		t.Run(name, func(t *testing.T) { expectRefusal(t, recorder, tc.want) })
	}
}
