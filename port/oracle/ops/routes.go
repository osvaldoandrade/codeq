package ops

import (
	"cmp"
	"slices"
	"strings"
	"time"
)

// Route is a method and a path of the HTTP API, with its parameters after a colon.
type Route struct{ Method, Path string }

// Routes returns the routes whose answers do not depend on the machine: all under
// /v1/codeq but the backup, which is a copy of the store.
func Routes() []Route {
	app := bareApplication(newConfig(), validators{}, nil, time.Now)
	newServer(app)
	var routes []Route
	for _, route := range app.Engine.Routes() {
		if strings.HasPrefix(route.Path, "/v1/codeq/") && !strings.HasSuffix(route.Path, "/cluster/backup") {
			routes = append(routes, Route{route.Method, route.Path})
		}
	}
	slices.SortFunc(routes, func(a, b Route) int { return cmp.Or(cmp.Compare(a.Path, b.Path), cmp.Compare(a.Method, b.Method)) })
	return routes
}
