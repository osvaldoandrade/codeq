package server

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
)

// adminWrites returns the writes that are registered under the administrative
// prefix.
func adminWrites(routes gin.RoutesInfo) gin.RoutesInfo {
	return slices.DeleteFunc(slices.Clone(routes), func(route gin.RouteInfo) bool {
		return route.Method == http.MethodGet || !strings.HasPrefix(route.Path, adminPrefix)
	})
}

// auditProblems holds the registered routes to adminActions. It returns one
// line for each write without an action, for each line of the table without a
// route, and for each action that no route has.
func auditProblems(routes gin.RoutesInfo) []string {
	var problems []string
	registered := map[string]bool{}
	for _, route := range adminWrites(routes) {
		registered[route.Method+" "+route.Path] = true
		if adminActions[route.Path][route.Method] == "" {
			problems = append(problems, route.Method+" "+route.Path+" has no audit action: add it to adminActions, and its action to docs/audit.md")
		}
	}
	used := map[audit.Action]bool{}
	for path, actions := range adminActions {
		for method, action := range actions {
			used[action] = true
			if !registered[method+" "+path] {
				problems = append(problems, method+" "+path+" is in adminActions and is not a registered write")
			}
		}
	}
	for _, action := range audit.Actions() {
		if !used[action] {
			problems = append(problems, string(action)+" is an action that no route has")
		}
	}
	return problems
}

// TestEveryAdminWriteHasAnAuditAction reads the routes that the server
// registered, so a new write under /v1/codeq/admin fails here until somebody
// decides what the audit trail calls it.
func TestEveryAdminWriteHasAnAuditAction(t *testing.T) {
	s := newBindingSuite(t)
	if writes := adminWrites(s.engine.Routes()); len(writes) < 8 {
		t.Fatalf("found the writes %+v; there are at least 8", writes)
	}
	for _, problem := range auditProblems(s.engine.Routes()) {
		t.Error(problem)
	}

	s.engine.PATCH(adminPrefix+"things/:id", func(*gin.Context) {})
	if got := auditProblems(s.engine.Routes()); len(got) != 1 || !strings.HasPrefix(got[0], "PATCH /v1/codeq/admin/things/:id has no audit action") {
		t.Fatalf("a new write without an action gave %q, want one problem that names it", got)
	}
}
