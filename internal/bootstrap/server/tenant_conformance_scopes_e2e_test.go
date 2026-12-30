package server

import (
	"maps"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The scope table of the conformance suite (ADR 0018 rules 4 to 6).
//
// routeScopes says which scopes open each route under /v1. The suite calls
// every registered route with one token per scope and holds the answers to the
// table, and it holds docs/security/scopes.md to the same table. A route
// without a row fails, so none can be added without deciding who may call it.

const (
	adminPrefix  = "/v1/codeq/admin/"
	workerPrefix = "/v1/codeq/workers/"

	// allTenants ends the row of a request that is opened by another scope
	// than its route is otherwise.
	allTenants = "?allTenants=true"
	// withPurge ends the row of a request that needs one more scope than its
	// route does otherwise.
	withPurge = "?purge=true"

	// whoAmIRow is the one route that answers every valid token, the one of a
	// topic controller included.
	whoAmIRow  = "GET " + pathWhoAmI
	pathWhoAmI = "/v1/codeq/whoami"
)

var routeScopes = map[string][]string{
	// Creating, reading and canceling tasks, and what is not about a task at all,
	// asks for a valid token and no scope.
	"POST /v1/codeq/tasks":                     nil,
	"POST /v1/codeq/tasks/batch":               nil,
	"POST /v1/codeq/topics/:topicName/publish": nil,
	"POST /v1/codeq/tasks/:id/cancel":          nil,
	"GET /v1/codeq/tasks/:id":                  nil,
	"GET /v1/codeq/tasks/:id/result":           nil,
	"GET /v1/codeq/raft/status":                nil,
	whoAmIRow:                                  nil,

	"POST /v1/codeq/tasks/claim":         {auth.ScopeClaim},
	"POST /v1/codeq/tasks/claim/batch":   {auth.ScopeClaim},
	"POST /v1/codeq/tasks/:id/heartbeat": {auth.ScopeHeartbeat},
	"POST /v1/codeq/tasks/:id/progress":  {auth.ScopeHeartbeat},
	"POST /v1/codeq/tasks/:id/abandon":   {auth.ScopeAbandon},
	"POST /v1/codeq/tasks/:id/nack":      {auth.ScopeNack},
	"POST /v1/codeq/tasks/:id/defer":     {auth.ScopeNack},
	"POST /v1/codeq/tasks/:id/result":    {auth.ScopeResult},
	"POST /v1/codeq/tasks/batch/results": {auth.ScopeResult},

	"GET /v1/codeq/admin/topics":               {auth.ScopeQueuesRead, auth.ScopeTopicsManage},
	"PUT /v1/codeq/admin/topics/:topicName":    {auth.ScopeTopicsManage},
	"GET /v1/codeq/admin/topics/:topicName":    {auth.ScopeQueuesRead, auth.ScopeTopicsManage},
	"DELETE /v1/codeq/admin/topics/:topicName": {auth.ScopeTopicsManage},

	"GET /v1/codeq/admin/topics/:topicName/subscriptions":          {auth.ScopeQueuesRead, auth.ScopeTopicsManage},
	"PUT /v1/codeq/admin/topics/:topicName/subscriptions/:name":    {auth.ScopeTopicsManage},
	"GET /v1/codeq/admin/topics/:topicName/subscriptions/:name":    {auth.ScopeQueuesRead, auth.ScopeTopicsManage},
	"DELETE /v1/codeq/admin/topics/:topicName/subscriptions/:name": {auth.ScopeTopicsManage},

	"PUT /v1/codeq/admin/schedules/:name":      {auth.ScopeSchedulesManage},
	"GET /v1/codeq/admin/schedules/:name":      {auth.ScopeSchedulesManage},
	"GET /v1/codeq/admin/schedules":            {auth.ScopeSchedulesManage},
	"DELETE /v1/codeq/admin/schedules/:name":   {auth.ScopeSchedulesManage},
	"POST /v1/codeq/admin/schedules/:name/run": {auth.ScopeSchedulesManage},

	"GET /v1/codeq/admin/queues":                {auth.ScopeQueuesRead},
	"GET /v1/codeq/admin/queues" + allTenants:   {auth.ScopeOperator},
	"GET /v1/codeq/admin/queues/:command":       {auth.ScopeQueuesRead, auth.ScopeTopicsManage},
	"GET /v1/codeq/admin/queues/:command/tasks": {auth.ScopeQueuesRead},

	"GET /v1/codeq/admin/audit":              {auth.ScopeQueuesRead},
	"GET /v1/codeq/admin/audit" + allTenants: {auth.ScopeOperator},

	"POST /v1/codeq/admin/queues/:command/pause":  {auth.ScopeQueuesManage},
	"POST /v1/codeq/admin/queues/:command/resume": {auth.ScopeQueuesManage},
	"POST /v1/codeq/admin/queues/:command/purge":  {auth.ScopeQueuesManage},

	"POST /v1/codeq/admin/queues/:command/dlq/requeue": {auth.ScopeDLQManage},
	"POST /v1/codeq/admin/tasks/:id/requeue":           {auth.ScopeDLQManage},
	"DELETE /v1/codeq/admin/tasks/:id":                 {auth.ScopeDLQManage},
	"POST /v1/codeq/admin/tasks/cleanup":               {auth.ScopeDLQManage},

	"GET /v1/codeq/admin/callbacks":                {auth.ScopeDLQManage},
	"POST /v1/codeq/admin/callbacks/:id/redeliver": {auth.ScopeDLQManage},

	takesBackup:                                       {auth.ScopeOperator},
	"GET /v1/codeq/admin/cluster/members":             {auth.ScopeOperator},
	"POST /v1/codeq/admin/cluster/members":            {auth.ScopeOperator},
	"DELETE /v1/codeq/admin/cluster/members/:id":      {auth.ScopeOperator},
	"POST /v1/codeq/admin/cluster/transfer":           {auth.ScopeOperator},
	"GET /v1/codeq/admin/cluster/node":                {auth.ScopeOperator},
	"POST /v1/codeq/admin/cluster/node/welcome":       {auth.ScopeOperator},
	"POST /v1/codeq/admin/cluster/node/groups/:group": {auth.ScopeOperator},
	"POST /v1/codeq/admin/cluster/node/transferred":   {auth.ScopeOperator},
}

// forOperators reports whether a row is about the installation and not about a
// tenant, so that only codeq:operator opens it.
func forOperators(row string) bool {
	return slices.Equal(routeScopes[row], []string{auth.ScopeOperator})
}

// wideningScopes open nothing by themselves: they let a token do more on a route
// that it may call without them. TestWhoMayCancelATask has what that is for a
// cancel. Only an administrator holds both scopes of a purge, so
// TestAConfirmedTopicControllerReachesItsRoutesAndNoOther and
// TestAPurgeNeedsTheScopeOfTheQueue have it, in the package of the middleware.
var wideningScopes = map[string]string{
	auth.ScopeTasksCancel:  "POST /v1/codeq/tasks/:id/cancel",
	auth.ScopeQueuesManage: "DELETE /v1/codeq/admin/topics/:topicName/subscriptions/:name" + withPurge,
}

// tableScopes are the scopes of the table that a token may carry next to
// others.
func tableScopes() []string {
	all := slices.Collect(maps.Keys(wideningScopes))
	for _, scopes := range routeScopes {
		all = append(all, scopes...)
	}
	slices.Sort(all)
	return slices.DeleteFunc(slices.Compact(all), func(s string) bool { return s == auth.ScopeTopicsManage })
}

// scopedToken mints a token of tenant for the audience of the producers, with
// scopes and with the grant for eventTypes. nil eventTypes are a token without
// that claim, and an empty list is a token whose claim is an empty list: the
// server tells the two apart (ADR 0030). mutate may edit its claims.
func (s *bindingSuite) scopedToken(tenant string, scopes, eventTypes []string, mutate ...func(map[string]any)) string {
	now := time.Now().Unix()
	claims := map[string]any{
		claimIssuer: bindingIssuer, claimAudience: producerAudience, claimSubject: "api-key-of-" + tenant, "tid": tenant,
		claimScope: strings.Join(scopes, " "), claimIssuedAt: now - 5, claimExpiry: now + 295,
	}
	if eventTypes != nil {
		claims[claimEventTypes] = eventTypes
	}
	for _, edit := range mutate {
		edit(claims)
	}
	return s.sign(claims)
}

// request calls the route of a row, about objects that do not exist.
func (s *bindingSuite) request(row, token string) apiResult {
	s.t.Helper()
	method, path, _ := strings.Cut(row, " ")
	path = strings.NewReplacer(":id", "no-such-task", ":name", "no-such-schedule", ":topicName", "no-such-topic", ":command", "scopes", ":group", "0").Replace(path)
	return s.call(method, path, token, map[string]any{})
}

// opened reports whether an answer is one of the route itself, a success or
// not, and no refusal of the token.
func opened(r apiResult) bool {
	return r.status != http.StatusUnauthorized && r.status != http.StatusForbidden
}

func TestScopeTableNamesEveryRoute(t *testing.T) {
	s := newBindingSuite(t)
	registered := map[string]bool{}
	for _, route := range s.engine.Routes() {
		if !strings.HasPrefix(route.Path, "/v1/") {
			continue // the probes, the version and the metrics take no token
		}
		row := route.Method + " " + route.Path
		registered[row] = true
		scopes, listed := routeScopes[row]
		if !listed {
			t.Errorf("%s has no row: add it to routeScopes and to docs/security/scopes.md with the scopes that open it (ADR 0018 rule 5)", row)
		}
		if asksForOne := strings.HasPrefix(route.Path, adminPrefix) || strings.HasPrefix(route.Path, workerPrefix); asksForOne && len(scopes) == 0 {
			t.Errorf("%s is open to every token", row)
		}
	}
	for row := range routeScopes {
		if !registered[strings.TrimSuffix(row, allTenants)] {
			t.Errorf("routeScopes names %s, which is not a registered route", row)
		}
	}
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
	s := newBindingSuite(t)
	for grant, eventTypes := range map[string][]string{"the wildcard": {"*"}, "no eventTypes": nil} {
		t.Run(grant, func(t *testing.T) { s.eachScopeOpensItsRoutes(t, eventTypes) })
	}
}

// eachScopeOpensItsRoutes holds every route to the table, for tokens with these
// eventTypes. nil are tokens without the claim.
func (s *bindingSuite) eachScopeOpensItsRoutes(t *testing.T, eventTypes []string) {
	t.Helper()
	s.t = t
	scopes := tableScopes()
	if len(scopes) < 11 {
		t.Fatalf("the table has %d scopes %q; there are 5 for a worker and 6 for administration", len(scopes), scopes)
	}
	single := map[string]string{}
	for _, scope := range scopes {
		single[scope] = s.scopedToken(isoTenantA, []string{scope}, eventTypes)
	}
	all, none := s.scopedToken(isoTenantA, scopes, eventTypes), s.scopedToken(isoTenantA, nil, eventTypes)
	// The topic controller is refused everywhere here but where it asks what
	// its token says, because this server has no authority to confirm its
	// requests. The tests of the middleware give it one.
	controllers := map[string]string{
		"a topic controller":                          s.scopedToken(isoTenantA, []string{auth.ScopeTopicsManage}, nil),
		"a topic controller that carries more scopes": s.scopedToken(isoTenantA, append(slices.Clone(scopes), auth.ScopeTopicsManage, auth.ScopeAdmin), eventTypes),
	}

	for _, row := range slices.Sorted(maps.Keys(routeScopes)) {
		t.Run(row, func(t *testing.T) {
			s.t = t
			opens := routeScopes[row]
			asksForNone := len(opens) == 0
			forbidden := func(token, label string) apiResult {
				t.Helper()
				r := s.request(row, token)
				s.expect(r, http.StatusForbidden, domain.ErrForbidden.Code, label)
				return r
			}
			for name, token := range controllers {
				if row == whoAmIRow {
					s.expect(s.request(row, token), http.StatusOK, "", name)
					continue
				}
				forbidden(token, name)
			}

			// A token with every scope shows the answer of the route itself.
			want := s.request(row, all)
			if reachable := asksForNone || slices.ContainsFunc(opens, func(scope string) bool { return single[scope] != "" }); reachable && !opened(want) {
				t.Fatalf("a token with every scope: %d %s", want.status, want.raw)
			}
			for scope, token := range single {
				if !asksForNone && !slices.Contains(opens, scope) {
					forbidden(token, scope+" alone")
				} else if got := s.request(row, token); got.status != want.status || got.body["error"] != want.body["error"] {
					t.Errorf("%s alone: %d %s; want the answer with every scope, %d %s", scope, got.status, got.raw, want.status, want.raw)
				}
			}
			if asksForNone {
				return
			}

			// The refusal names what is missing.
			var refused apiResult
			if strings.Contains(row, adminPrefix) {
				refused = forbidden(none, "without a scope")
			} else {
				// A token without any scope is no worker's.
				s.expect(s.request(row, none), http.StatusForbidden, domain.ErrForbidden.Code, "without a scope")
				others := slices.DeleteFunc(slices.Clone(scopes), func(scope string) bool { return slices.Contains(opens, scope) })
				refused = forbidden(s.scopedToken(isoTenantA, others, eventTypes), "every scope but the one it needs")
			}
			if want := "the token lacks the scope " + strings.Join(opens, " or "); refused.body["message"] != want {
				t.Errorf("refused with %s; want the message %q", refused.raw, want)
			}
		})
	}
}

// TestAnAdministratorOpensEveryRouteOfItsTenant: codeq:admin and the role
// ADMIN hold every administrative scope, and codeq:operator is not one of them.
func TestAnAdministratorOpensEveryRouteOfItsTenant(t *testing.T) {
	s := newBindingSuite(t)
	for name, token := range map[string]string{
		"codeq:admin":    s.adminToken(isoTenantA),
		"the role ADMIN": s.scopedToken(isoTenantA, nil, nil, func(claims map[string]any) { claims["role"] = "admin" }),
	} {
		for _, row := range slices.Sorted(maps.Keys(routeScopes)) {
			got := s.request(row, token)
			switch {
			case forOperators(row):
				s.expect(got, http.StatusForbidden, domain.ErrForbidden.Code, name+", "+row)
			case strings.Contains(row, adminPrefix) || len(routeScopes[row]) == 0:
				if !opened(got) {
					t.Errorf("%s, %s: %d %s", name, row, got.status, got.raw)
				}
			default:
				// Administering a tenant does not make a worker.
				s.expect(got, http.StatusForbidden, domain.ErrForbidden.Code, name+", "+row)
			}
		}
	}
}

// TestDocumentedScopes holds docs/security/scopes.md to the table: the same
// scopes, each with the same routes, and the same routes that ask for none.
func TestDocumentedScopes(t *testing.T) {
	const path = "../../../docs/security/scopes.md"
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	param := regexp.MustCompile(`:(\w+)`)
	want := map[string][]string{}
	for scope, row := range wideningScopes {
		want[scope] = []string{param.ReplaceAllString(row, "{$1}")}
	}
	for row, scopes := range routeScopes {
		if len(scopes) == 0 {
			scopes = []string{"no scope"}
		}
		for _, scope := range scopes {
			want[scope] = append(want[scope], param.ReplaceAllString(row, "{$1}"))
		}
	}

	route := regexp.MustCompile("`((?:GET|PUT|POST|DELETE) /v1/[^`]+)`")
	routesIn := func(text string) []string {
		var routes []string
		for _, match := range route.FindAllStringSubmatch(text, -1) {
			routes = append(routes, match[1])
		}
		return routes
	}
	got := map[string][]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "- `") {
			got["no scope"] = append(got["no scope"], routesIn(line)...)
		}
		if cells := strings.Split(line, "|"); len(cells) > 3 && strings.HasPrefix(cells[1], " `codeq:") {
			scope := strings.Trim(cells[1], " `")
			if _, twice := got[scope]; twice {
				t.Errorf("%s has two rows for %s", path, scope)
			}
			got[scope] = routesIn(cells[2])
		}
	}
	for _, scope := range slices.Sorted(maps.Keys(want)) {
		if _, listed := got[scope]; !listed {
			t.Errorf("%s does not list %s", path, scope)
		}
		slices.Sort(want[scope])
		slices.Sort(got[scope])
		if !slices.Equal(got[scope], want[scope]) {
			t.Errorf("%s lists for %s\n  %q\nthe server has\n  %q", path, scope, got[scope], want[scope])
		}
	}
	for scope := range got {
		if _, exists := want[scope]; !exists {
			t.Errorf("%s has a row for %s, which opens nothing", path, scope)
		}
	}
	for _, scope := range []string{auth.ScopeAdmin, "codeq:publish"} {
		if !strings.Contains(string(raw), "`"+scope+"`") {
			t.Errorf("%s does not mention %s", path, scope)
		}
	}
}
