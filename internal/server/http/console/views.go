package console

import (
	"slices"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/pkg/auth"
)

// view is one entry of the navigation.
type view struct {
	// Path is the address of the view below /console/ and the name under which
	// the script knows it.
	Path string
	// Title is its name for people.
	Title string
	// Scope opens the view. With several of them, separated by spaces, each one
	// does. The script hides the entry from a token that holds none, and an empty
	// one shows it to every token. It decides what is offered and nothing else:
	// the API checks each request by itself.
	Scope string
	// route is the request of the API the view cannot do without. A server
	// that does not have it does not offer the view.
	route string
}

// allViews is the navigation, in its order.
func allViews() []view {
	return []view{
		{Path: "queues", Title: "Queues", Scope: auth.ScopeQueuesRead, route: "GET /v1/codeq/admin/queues"},
		{Path: "tasks", Title: "Tasks", route: "GET /v1/codeq/tasks/:id"},
		{Path: "dead-letters", Title: "Dead letters", Scope: auth.ScopeQueuesRead, route: "GET /v1/codeq/admin/queues/:command/tasks"},
		{Path: "callbacks", Title: "Callbacks", Scope: auth.ScopeDLQManage, route: "GET /v1/codeq/admin/callbacks"},
		{Path: "schedules", Title: "Schedules", Scope: auth.ScopeSchedulesManage, route: "GET /v1/codeq/admin/schedules"},
		{Path: "topics", Title: "Topics", Scope: auth.ScopeQueuesRead, route: "GET /v1/codeq/admin/topics"},
		// An operator reads the trail of all tenants, and no queue of a tenant.
		{Path: "audit", Title: "Audit", Scope: auth.ScopeQueuesRead + " " + auth.ScopeOperator, route: "GET /v1/codeq/admin/audit"},
		{Path: "cluster", Title: "Cluster", Scope: auth.ScopeOperator, route: "GET /v1/codeq/admin/cluster/members"},
	}
}

// offered returns the views a server with these routes can show.
func offered(routes gin.RoutesInfo) []view {
	registered := make(map[string]bool, len(routes))
	for _, route := range routes {
		registered[route.Method+" "+route.Path] = true
	}
	return slices.DeleteFunc(allViews(), func(v view) bool { return !registered[v.route] })
}
