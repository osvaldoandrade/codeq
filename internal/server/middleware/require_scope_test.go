package middleware

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/authclaims"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// ordinaryScopes are the scopes of the administrative routes that an
// administrator holds and that a token may combine.
var ordinaryScopes = []string{
	auth.ScopeSchedulesManage, auth.ScopeQueuesRead, auth.ScopeQueuesManage,
	auth.ScopeDLQManage, auth.ScopeTasksCancel,
}

// producerWith is a producer token that carries scopes and nothing else.
func producerWith(scopes ...string) *auth.Claims {
	return &auth.Claims{Subject: "someone", Scopes: scopes, Raw: map[string]any{testClaimTID: mwTenant}}
}

// behind sends one request with claims through the producer authentication and
// guard, and returns the answer and whether the handler ran.
func behind(t *testing.T, guard gin.HandlerFunc, cfg *config.Config, claims *auth.Claims, target string, handler gin.HandlerFunc) (*httptest.ResponseRecorder, bool) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	reached := false
	engine.GET("/v1/codeq/admin/thing", AuthMiddleware(fakeValidator{"x": claims}, cfg), guard, func(c *gin.Context) {
		reached = true
		if handler != nil {
			handler(c)
		}
		c.Status(http.StatusNoContent)
	})
	req := httptest.NewRequest(http.MethodGet, "/v1/codeq/admin/thing"+target, http.NoBody)
	req.Header.Set("Authorization", bearerX)
	req.Header.Set(roleHeader, roleAdmin)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	if reached != (rec.Code == http.StatusNoContent) {
		t.Fatalf("handler ran: %v, status %d", reached, rec.Code)
	}
	return rec, reached
}

// TestEachScopeOpensItsOwnGuard: a guard asks for one scope. The token that
// has it and an administrator pass, and no other scope does, alone or with all
// the others. It covers the scopes that no route asks for yet.
func TestEachScopeOpensItsOwnGuard(t *testing.T) {
	for _, scope := range ordinaryScopes {
		others := slices.DeleteFunc(slices.Clone(ordinaryScopes), func(s string) bool { return s == scope })
		others = append(others, auth.ScopeOperator, "codeq:schedules", "codeq:admins", scope+":more", strings.ToUpper(scope))
		role := producerWith()
		role.Raw[claimRole] = " admin "
		for name, tc := range map[string]struct {
			claims *auth.Claims
			passes bool
		}{
			"the scope alone":       {producerWith(scope), true},
			"the scope with others": {producerWith(append(slices.Clone(others), scope)...), true},
			"codeq:admin":           {producerWith(auth.ScopeAdmin), true},
			"the role ADMIN":        {role, true},
			"no scope":              {producerWith(), false},
			"every other scope":     {producerWith(others...), false},
		} {
			t.Run(scope+", token with "+name, func(t *testing.T) {
				rec, reached := behind(t, RequireScope(scope), &config.Config{}, tc.claims, "", nil)
				if !tc.passes {
					expectRefusal(t, rec, domain.ErrForbidden.Withf("the token lacks the scope %s", scope))
				} else if !reached {
					t.Fatalf("%d %s", rec.Code, rec.Body)
				}
			})
		}
	}
}

func TestAGuardWithSeveralScopesAsksForOne(t *testing.T) {
	guard := RequireScope(auth.ScopeQueuesRead, auth.ScopeDLQManage)
	for _, scope := range []string{auth.ScopeQueuesRead, auth.ScopeDLQManage, auth.ScopeAdmin} {
		if rec, reached := behind(t, guard, &config.Config{}, producerWith(scope), "", nil); !reached {
			t.Errorf("token with %s: %d %s", scope, rec.Code, rec.Body)
		}
	}
	rec, _ := behind(t, guard, &config.Config{}, producerWith(auth.ScopeSchedulesManage), "", nil)
	expectRefusal(t, rec, domain.ErrForbidden.Withf("the token lacks the scope codeq:queues:read or codeq:dlq:manage"))

	// A guard that asks for nothing is a mistake, and lets nobody in.
	if rec, _ := behind(t, RequireScope(), &config.Config{}, producerWith(auth.ScopeAdmin), "", nil); rec.Code != http.StatusForbidden {
		t.Errorf("a guard without a scope: %d %s", rec.Code, rec.Body)
	}
}

// TestIfScopeTellsTheHoldersApart: every token reaches the handler, and what
// belongs to a scope runs only for those that hold it.
func TestIfScopeTellsTheHoldersApart(t *testing.T) {
	for name, tc := range map[string]struct {
		claims *auth.Claims
		holds  bool
	}{
		"the scope":     {producerWith(auth.ScopeTasksCancel), true},
		"codeq:admin":   {producerWith(auth.ScopeAdmin), true},
		"another scope": {producerWith(auth.ScopeDLQManage), false},
		"no scope":      {producerWith(), false},
	} {
		ran := false
		guard := IfScope(auth.ScopeTasksCancel, func(*gin.Context) { ran = true })
		if rec, reached := behind(t, guard, &config.Config{}, tc.claims, "", nil); !reached || ran != tc.holds {
			t.Errorf("%s: %d, and it ran: %v; want the handler reached and %v", name, rec.Code, ran, tc.holds)
		}
	}
}

// The handler learns who asks from the token.
func TestSubjectIsTheOneOfTheToken(t *testing.T) {
	var got string
	behind(t, RequireScope(auth.ScopeQueuesManage), &config.Config{}, producerWith(auth.ScopeQueuesManage), "", func(c *gin.Context) { got = Subject(c) })
	if got != "someone" {
		t.Fatalf("subject %q", got)
	}
	if got := Subject(&gin.Context{}); got != "" {
		t.Fatalf("subject %q without a token", got)
	}
}

// TestNothingImpliesTheOperator is ADR 0018 rule 4: codeq:operator is held
// only by a token that names it.
func TestNothingImpliesTheOperator(t *testing.T) {
	guard := RequireScope(auth.ScopeOperator)
	admin := producerWith(append(slices.Clone(ordinaryScopes), auth.ScopeAdmin)...)
	admin.Raw[claimRole] = roleAdmin
	role := producerWith()
	role.Raw[claimRole] = "OPERATOR"
	for name, tc := range map[string]struct {
		claims *auth.Claims
		cfg    config.Config
	}{
		"an administrator with every other scope":         {claims: admin},
		"a role of that name":                             {claims: role},
		"an administrator by the development role header": {claims: producerWith(), cfg: config.Config{DevAllowRoleHeader: true}},
	} {
		t.Run(name, func(t *testing.T) {
			rec, _ := behind(t, guard, &tc.cfg, tc.claims, "", nil)
			expectRefusal(t, rec, domain.ErrForbidden.Withf("the token lacks the scope codeq:operator"))
		})
	}
	if rec, reached := behind(t, guard, &config.Config{}, producerWith(auth.ScopeOperator), "", nil); !reached {
		t.Fatalf("an operator: %d %s", rec.Code, rec.Body)
	}
}

// TestTheTopicScopeNeedsItsAuthority: codeq:topics:manage in a token is only a
// claim. The guard goes by what the authority said about the request, and that
// opens nothing but the topic routes.
func TestTheTopicScopeNeedsItsAuthority(t *testing.T) {
	run := func(scope string, confirmed bool) *httptest.ResponseRecorder {
		return runAuth(t, func(c *gin.Context) {
			c.Set("userClaims", producerWith(auth.ScopeTopicsManage))
			if confirmed {
				c.Set(topicControllerKey, true)
			}
			RequireScope(scope)(c)
		}, "")
	}
	if rec := run(auth.ScopeTopicsManage, true); rec.Code != http.StatusOK {
		t.Fatalf("a confirmed controller: %d %s", rec.Code, rec.Body)
	}
	expectRefusal(t, run(auth.ScopeTopicsManage, false), missingScope(auth.ScopeTopicsManage))
	for _, scope := range append(slices.Clone(ordinaryScopes), auth.ScopeOperator) {
		expectRefusal(t, run(scope, true), missingScope(scope))
	}
}

// TestAllTenantsNeedsTheOperator: the parameter decides which scope the route
// asks for, and the handler looks past the tenant only for an operator who
// asked for it.
func TestAllTenantsNeedsTheOperator(t *testing.T) {
	guard := OperatorForAllTenants(RequireScope(auth.ScopeQueuesRead))
	reader, admin, operator := producerWith(auth.ScopeQueuesRead), producerWith(auth.ScopeAdmin), producerWith(auth.ScopeOperator)
	both := producerWith(auth.ScopeQueuesRead, auth.ScopeOperator)
	notOperator := domain.ErrForbidden.Withf("the token lacks the scope codeq:operator")
	notReader := domain.ErrForbidden.Withf("the token lacks the scope codeq:queues:read")
	for _, tc := range []struct {
		name, query string
		claims      *auth.Claims
		all         bool
		refusal     *domain.Error
	}{
		{name: "own tenant, reader", claims: reader},
		{name: "own tenant, administrator", claims: admin},
		{name: "own tenant, operator who is a reader too", claims: both},
		{name: "own tenant, operator", claims: operator, refusal: notReader},
		{name: "own tenant, nobody", claims: producerWith(), refusal: notReader},
		{name: "false is the default", query: "?allTenants=false", claims: reader},
		{name: "false, operator", query: "?allTenants=false", claims: operator, refusal: notReader},
		{name: "all tenants, operator", query: "?allTenants=true", claims: operator, all: true},
		{name: "all tenants, operator who is a reader too", query: "?allTenants=true", claims: both, all: true},
		{name: "all tenants, reader", query: "?allTenants=true", claims: reader, refusal: notOperator},
		{name: "all tenants, administrator", query: "?allTenants=true", claims: admin, refusal: notOperator},
		{name: "all tenants, nobody", query: "?allTenants=true", claims: producerWith(), refusal: notOperator},
		// The first value counts, for the check and for the handler alike.
		{name: "false and then true, reader", query: "?allTenants=false&allTenants=true", claims: reader},
		{name: "true and then false, reader", query: "?allTenants=true&allTenants=false", claims: reader, refusal: notOperator},
		// Nobody gets one tenant's queues who asked for all, however spelled.
		{name: "another spelling", query: "?allTenants=TRUE", claims: both, refusal: errInvalidAllTenants},
		{name: "a number", query: "?allTenants=1", claims: both, refusal: errInvalidAllTenants},
		{name: "no value", query: "?allTenants", claims: both, refusal: errInvalidAllTenants},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var all bool
			rec, reached := behind(t, guard, &config.Config{}, tc.claims, tc.query, func(c *gin.Context) { all = AllTenants(c) })
			if tc.refusal != nil {
				expectRefusal(t, rec, tc.refusal)
				return
			}
			if !reached || all != tc.all {
				t.Fatalf("status %d, handler told all tenants: %v, want %v (%s)", rec.Code, all, tc.all, rec.Body)
			}
		})
	}
	// A handler on a route without the guard is never told so.
	if rec, _ := behind(t, RequireScope(auth.ScopeOperator), &config.Config{}, both, "?allTenants=true", func(c *gin.Context) {
		if AllTenants(c) {
			t.Error("a route without the guard answers for every tenant")
		}
	}); rec.Code != http.StatusNoContent {
		t.Fatalf("status %d %s", rec.Code, rec.Body)
	}
}

// TestAPurgeNeedsTheScopeOfTheQueue: the parameter asks for one more scope, and
// the handler deletes tasks only for a request that has it.
func TestAPurgeNeedsTheScopeOfTheQueue(t *testing.T) {
	notManager := domain.ErrForbidden.Withf("the token lacks the scope codeq:queues:manage")
	manager, admin, role := producerWith(auth.ScopeQueuesManage), producerWith(auth.ScopeAdmin), producerWith()
	role.Raw[claimRole] = roleAdmin
	others := slices.DeleteFunc(slices.Clone(ordinaryScopes), func(s string) bool { return s == auth.ScopeQueuesManage })
	nearly := producerWith(append(others, auth.ScopeOperator)...)
	for _, tc := range []struct {
		name, query string
		claims      *auth.Claims
		purges      bool
		refusal     *domain.Error
	}{
		{name: "no purge, nobody", claims: producerWith()},
		{name: "no purge, manager", claims: manager},
		{name: "false is the default", query: "?purge=false", claims: producerWith()},
		{name: "purge, manager", query: "?purge=true", claims: manager, purges: true},
		{name: "purge, administrator", query: "?purge=true", claims: admin, purges: true},
		{name: "purge, administrator by role", query: "?purge=true", claims: role, purges: true},
		{name: "purge, every other scope", query: "?purge=true", claims: nearly, refusal: notManager},
		{name: "purge, nobody", query: "?purge=true", claims: producerWith(), refusal: notManager},
		// The first value counts, for the check and for the handler alike.
		{name: "false and then true, nobody", query: "?purge=false&purge=true", claims: producerWith()},
		{name: "true and then false, nobody", query: "?purge=true&purge=false", claims: producerWith(), refusal: notManager},
		{name: "another spelling", query: "?purge=TRUE", claims: admin, refusal: errInvalidPurge},
		{name: "no value", query: "?purge", claims: admin, refusal: errInvalidPurge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var purges bool
			rec, reached := behind(t, QueueScopeToPurge(), &config.Config{}, tc.claims, tc.query, func(c *gin.Context) { purges = Purges(c) })
			if tc.refusal != nil {
				expectRefusal(t, rec, tc.refusal)
				return
			}
			if !reached || purges != tc.purges {
				t.Fatalf("status %d, handler told to purge: %v, want %v (%s)", rec.Code, purges, tc.purges, rec.Body)
			}
		})
	}
	// A handler on a route without the guard deletes no tasks.
	behind(t, RequireScope(auth.ScopeQueuesManage), &config.Config{}, admin, "?purge=true", func(c *gin.Context) {
		if Purges(c) {
			t.Error("a route without the guard purges")
		}
	})
}

// TestNoScopeWidensABindingToken: a binding-scoped token names every scope it
// may carry (ADR 0003). One that carries another is refused as a whole, on the
// routes it had and on the ones it wants.
func TestNoScopeWidensABindingToken(t *testing.T) {
	f := newBindingRouter(&config.Config{Env: envTest})
	extra := append(slices.Clone(ordinaryScopes), auth.ScopeOperator, auth.ScopeAdmin, auth.ScopeTopicsManage)
	for _, policy := range []authclaims.BindingPolicy{authclaims.PolicyPublish, authclaims.PolicySubscribe} {
		for _, scope := range extra {
			claims := testBindingClaims(policy, "cflow-executar")
			claims.Scopes = append(claims.Scopes, scope)
			claims.Raw[claimScope] = strings.Join(claims.Scopes, " ")
			token := string(policy) + " with " + scope
			f.producer[token], f.worker[token] = claims, claims
			for _, rc := range bindingRouteMatrix {
				code, body := f.do(t, rc.method, rc.path, token)
				if code != http.StatusForbidden {
					raw, _ := json.Marshal(body)
					t.Fatalf("%s %s with a %s token: %d %s, want 403", rc.method, rc.path, token, code, raw)
				}
			}
		}
	}
}
