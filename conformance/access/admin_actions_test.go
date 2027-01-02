package access

import (
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
)

// adminWrites returns the writes that are for the audit trail: all that the API has under the
// administrative prefix, and what docs/audit.md names besides.
func adminWrites(t *testing.T) (routes []string) {
	t.Helper()
	documented, _ := suite.DocumentedActions(t)
	for _, operation := range openapi.API(t).Operations {
		request := operation.Method + " " + operation.Path
		named := false
		for _, row := range documented {
			named = named || strings.Contains(row, "`"+request+"`")
		}
		if operation.Method != http.MethodGet && (named || strings.HasPrefix(operation.Path, "/v1/codeq/admin/")) {
			routes = append(routes, routeOf(operation))
		}
	}
	return routes
}

var inBraces = regexp.MustCompile(`\{(\w+)\}`)

// routeOf returns an operation as the tables of this package name it: GET /tasks/:id.
func routeOf(o *openapi.Operation) string {
	return o.Method + " " + inBraces.ReplaceAllString(o.Path, ":$1")
}
