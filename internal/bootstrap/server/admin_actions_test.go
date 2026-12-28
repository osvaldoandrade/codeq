package server

import (
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
)

// nodePrefix has the routes on which a node asks another one for its part in a
// change of the cluster. The action is the request of the operator behind that.
const nodePrefix = adminPrefix + "cluster/node"

// adminWrites returns the registered writes that are for the audit trail: all of
// them under the administrative prefix but not under nodePrefix, and there and
// elsewhere what adminActions names.
func adminWrites(routes gin.RoutesInfo) gin.RoutesInfo {
	return slices.DeleteFunc(slices.Clone(routes), func(route gin.RouteInfo) bool {
		named := adminActions[route.Path][route.Method] != ""
		ofAdministrators := strings.HasPrefix(route.Path, adminPrefix) && !strings.HasPrefix(route.Path, nodePrefix)
		return route.Method == http.MethodGet || !named && !ofAdministrators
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

// documentedActions reads the table of docs/audit.md. It returns the row of
// each action, and the actions in the order of the table.
func documentedActions(t *testing.T) (map[audit.Action]string, []audit.Action) {
	t.Helper()
	raw, err := os.ReadFile("../../../docs/audit.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range auditFields {
		if !strings.Contains(string(raw), "`"+field+"`") {
			t.Errorf("docs/audit.md does not name the field %q of a record", field)
		}
	}
	rows, order := map[audit.Action]string{}, []audit.Action{}
	for _, row := range regexp.MustCompile("(?m)^\\| `([a-z._]+)` \\| `[A-Z]+ /.*$").FindAllStringSubmatch(string(raw), -1) {
		rows[audit.Action(row[1])], order = row[0], append(order, audit.Action(row[1]))
	}
	return rows, order
}

// TestDocumentedActions holds the table of docs/audit.md to the code: the same
// actions in the same order, each with the request that leaves it.
func TestDocumentedActions(t *testing.T) {
	rows, order := documentedActions(t)
	if !slices.Equal(order, audit.Actions()) {
		t.Errorf("docs/audit.md lists %q, the server has %q", order, audit.Actions())
	}
	param := regexp.MustCompile(`:(\w+)`)
	for path, actions := range adminActions {
		if strings.HasPrefix(path, nodePrefix) {
			continue // no request of a client
		}
		for method, action := range actions {
			if request := "`" + method + " " + param.ReplaceAllString(path, "{$1}") + "`"; !strings.Contains(rows[action], request) {
				t.Errorf("docs/audit.md does not say that %s is %s: %s", action, request, rows[action])
			}
		}
	}
}
