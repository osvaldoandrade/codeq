package access

import (
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// tableScopes are the scopes of the table that a token may carry next to
// others.
func tableScopes() []string {
	all := slices.Collect(maps.Keys(suite.WideningScopes))
	for _, scopes := range suite.RouteScopes {
		all = append(all, scopes...)
	}
	slices.Sort(all)
	return slices.DeleteFunc(slices.Compact(all), func(s string) bool { return s == "codeq:topics:manage" })
}

// TestEachScopeOpensItsRoutes calls every route with a token for each scope.
// The token gets the answer of the route where the table says so, and 403 on
// every other route that asks for a scope.
//
// It does so twice: with tokens whose eventTypes are the wildcard, and with
// tokens that have no eventTypes. The scopes of the second kind decide alone
// whether a token works on tasks (ADR 0030), and each route still asks for its
// own scope.
func TestEachScopeOpensItsRoutes(t *testing.T) {
	t.Parallel()
	s := suite.New(t)
	for grant, eventTypes := range map[string][]string{"the wildcard": {"*"}, "no eventTypes": nil} {
		t.Run(grant, func(t *testing.T) { eachScopeOpensItsRoutes(s, t, eventTypes) })
	}
}

// eachScopeOpensItsRoutes holds every route to the table, for tokens with these
// eventTypes. nil are tokens without the claim.
func eachScopeOpensItsRoutes(s *suite.Suite, t *testing.T, eventTypes []string) {
	t.Helper()
	s.T = t
	scopes := tableScopes()
	if len(scopes) < 11 {
		t.Fatalf("the table has %d scopes %q; there are 5 for a worker and 6 for administration", len(scopes), scopes)
	}
	single := map[string]string{}
	for _, scope := range scopes {
		single[scope] = s.ScopedToken("tenant-a", []string{scope}, eventTypes)
	}
	all, none := s.ScopedToken("tenant-a", scopes, eventTypes), s.ScopedToken("tenant-a", nil, eventTypes)
	// The topic controller is refused everywhere here but where it asks what
	// its token says, because this server has no authority to confirm its
	// requests. The tests of the middleware give it one.
	controllers := map[string]string{
		"a topic controller":                          s.ScopedToken("tenant-a", []string{"codeq:topics:manage"}, nil),
		"a topic controller that carries more scopes": s.ScopedToken("tenant-a", append(slices.Clone(scopes), "codeq:topics:manage", "codeq:admin"), eventTypes),
	}

	for _, row := range slices.Sorted(maps.Keys(suite.RouteScopes)) {
		t.Run(row, func(t *testing.T) {
			s.T = t
			opens := suite.RouteScopes[row]
			asksForNone := len(opens) == 0
			forbidden := func(token, label string) suite.ApiResult {
				t.Helper()
				r := s.Request(row, token)
				s.Expect(r, http.StatusForbidden, domain.ErrForbidden.Code, label)
				return r
			}
			for name, token := range controllers {
				if row == "GET /v1/codeq/whoami" {
					s.Expect(s.Request(row, token), http.StatusOK, "", name)
					continue
				}
				forbidden(token, name)
			}

			// A token with every scope shows the answer of the route itself.
			want := s.Request(row, all)
			if reachable := asksForNone || slices.ContainsFunc(opens, func(scope string) bool { return single[scope] != "" }); reachable && !suite.Opened(want) {
				t.Fatalf("a token with every scope: %d %s", want.Status, want.Raw)
			}
			for scope, token := range single {
				if !asksForNone && !slices.Contains(opens, scope) {
					forbidden(token, scope+" alone")
				} else if got := s.Request(row, token); got.Status != want.Status || got.Body["error"] != want.Body["error"] {
					t.Errorf("%s alone: %d %s; want the answer with every scope, %d %s", scope, got.Status, got.Raw, want.Status, want.Raw)
				}
			}
			if asksForNone {
				return
			}

			// The refusal names what is missing.
			var refused suite.ApiResult
			if strings.Contains(row, "/v1/codeq/admin/") {
				refused = forbidden(none, "without a scope")
			} else {
				// A token without any scope is no worker's.
				s.Expect(s.Request(row, none), http.StatusForbidden, domain.ErrForbidden.Code, "without a scope")
				others := slices.DeleteFunc(slices.Clone(scopes), func(scope string) bool { return slices.Contains(opens, scope) })
				refused = forbidden(s.ScopedToken("tenant-a", others, eventTypes), "every scope but the one it needs")
			}
			if want := "the token lacks the scope " + strings.Join(opens, " or "); refused.Body["message"] != want {
				t.Errorf("refused with %s; want the message %q", refused.Raw, want)
			}
		})
	}
}

// TestAnAdministratorOpensEveryRouteOfItsTenant: codeq:admin and the role
// ADMIN hold every administrative scope, and codeq:operator is not one of them.
func TestAnAdministratorOpensEveryRouteOfItsTenant(t *testing.T) {
	t.Parallel()
	s := suite.New(t)
	for name, token := range map[string]string{
		"codeq:admin":    s.AdminToken("tenant-a"),
		"the role ADMIN": s.ScopedToken("tenant-a", nil, nil, func(claims map[string]any) { claims["role"] = "admin" }),
	} {
		for _, row := range slices.Sorted(maps.Keys(suite.RouteScopes)) {
			got := s.Request(row, token)
			switch {
			case suite.ForOperators(row):
				s.Expect(got, http.StatusForbidden, domain.ErrForbidden.Code, name+", "+row)
			case strings.Contains(row, "/v1/codeq/admin/") || len(suite.RouteScopes[row]) == 0:
				if !suite.Opened(got) {
					t.Errorf("%s, %s: %d %s", name, row, got.Status, got.Raw)
				}
			default:
				// Administering a tenant does not make a worker.
				s.Expect(got, http.StatusForbidden, domain.ErrForbidden.Code, name+", "+row)
			}
		}
	}
}
