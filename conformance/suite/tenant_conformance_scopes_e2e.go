package suite

import (
	"net/http"
	"slices"
	"strings"
	"time"
)

var RouteScopes = map[string][]string{
	// Creating, reading and canceling tasks, and what is not about a task at all,
	// asks for a valid token and no scope.
	"POST /v1/codeq/tasks":                     nil,
	"POST /v1/codeq/tasks/batch":               nil,
	"POST /v1/codeq/topics/:topicName/publish": nil,
	"POST /v1/codeq/tasks/:id/cancel":          nil,
	"GET /v1/codeq/tasks/:id":                  nil,
	"GET /v1/codeq/tasks/:id/result":           nil,
	"GET /v1/codeq/raft/status":                nil,
	"GET /v1/codeq/whoami":                     nil,

	"POST /v1/codeq/tasks/claim":         {"codeq:claim"},
	"POST /v1/codeq/tasks/claim/batch":   {"codeq:claim"},
	"POST /v1/codeq/tasks/:id/heartbeat": {"codeq:heartbeat"},
	"POST /v1/codeq/tasks/:id/progress":  {"codeq:heartbeat"},
	"POST /v1/codeq/tasks/:id/abandon":   {"codeq:abandon"},
	"POST /v1/codeq/tasks/:id/nack":      {"codeq:nack"},
	"POST /v1/codeq/tasks/:id/defer":     {"codeq:nack"},
	"POST /v1/codeq/tasks/:id/result":    {"codeq:result"},
	"POST /v1/codeq/tasks/batch/results": {"codeq:result"},

	"GET /v1/codeq/admin/topics":               {"codeq:queues:read", "codeq:topics:manage"},
	"PUT /v1/codeq/admin/topics/:topicName":    {"codeq:topics:manage"},
	"GET /v1/codeq/admin/topics/:topicName":    {"codeq:queues:read", "codeq:topics:manage"},
	"DELETE /v1/codeq/admin/topics/:topicName": {"codeq:topics:manage"},

	"GET /v1/codeq/admin/topics/:topicName/subscriptions":          {"codeq:queues:read", "codeq:topics:manage"},
	"PUT /v1/codeq/admin/topics/:topicName/subscriptions/:name":    {"codeq:topics:manage"},
	"GET /v1/codeq/admin/topics/:topicName/subscriptions/:name":    {"codeq:queues:read", "codeq:topics:manage"},
	"DELETE /v1/codeq/admin/topics/:topicName/subscriptions/:name": {"codeq:topics:manage"},

	"PUT /v1/codeq/admin/schedules/:name":      {"codeq:schedules:manage"},
	"GET /v1/codeq/admin/schedules/:name":      {"codeq:schedules:manage"},
	"GET /v1/codeq/admin/schedules":            {"codeq:schedules:manage"},
	"DELETE /v1/codeq/admin/schedules/:name":   {"codeq:schedules:manage"},
	"POST /v1/codeq/admin/schedules/:name/run": {"codeq:schedules:manage"},

	"GET /v1/codeq/admin/queues":                 {"codeq:queues:read"},
	"GET /v1/codeq/admin/queues?allTenants=true": {"codeq:operator"},
	"GET /v1/codeq/admin/queues/:command":        {"codeq:queues:read", "codeq:topics:manage"},
	"GET /v1/codeq/admin/queues/:command/tasks":  {"codeq:queues:read"},

	"GET /v1/codeq/admin/audit":                 {"codeq:queues:read"},
	"GET /v1/codeq/admin/audit?allTenants=true": {"codeq:operator"},

	"POST /v1/codeq/admin/queues/:command/pause":  {"codeq:queues:manage"},
	"POST /v1/codeq/admin/queues/:command/resume": {"codeq:queues:manage"},
	"POST /v1/codeq/admin/queues/:command/purge":  {"codeq:queues:manage"},

	"POST /v1/codeq/admin/queues/:command/dlq/requeue": {"codeq:dlq:manage"},
	"POST /v1/codeq/admin/tasks/:id/requeue":           {"codeq:dlq:manage"},
	"DELETE /v1/codeq/admin/tasks/:id":                 {"codeq:dlq:manage"},
	"POST /v1/codeq/admin/tasks/cleanup":               {"codeq:dlq:manage"},

	"GET /v1/codeq/admin/callbacks":                {"codeq:dlq:manage"},
	"POST /v1/codeq/admin/callbacks/:id/redeliver": {"codeq:dlq:manage"},

	"POST /v1/codeq/admin/cluster/backup":             {"codeq:operator"},
	"GET /v1/codeq/admin/cluster/members":             {"codeq:operator"},
	"POST /v1/codeq/admin/cluster/members":            {"codeq:operator"},
	"DELETE /v1/codeq/admin/cluster/members/:id":      {"codeq:operator"},
	"POST /v1/codeq/admin/cluster/transfer":           {"codeq:operator"},
	"GET /v1/codeq/admin/cluster/node":                {"codeq:operator"},
	"POST /v1/codeq/admin/cluster/node/welcome":       {"codeq:operator"},
	"POST /v1/codeq/admin/cluster/node/groups/:group": {"codeq:operator"},
	"POST /v1/codeq/admin/cluster/node/transferred":   {"codeq:operator"},
}

// ForOperators reports whether a row is about the installation and not about a
// tenant, so that only codeq:operator opens it.
func ForOperators(row string) bool {
	return slices.Equal(RouteScopes[row], []string{"codeq:operator"})
}

// WideningScopes open nothing by themselves: they let a token do more on a route
// that it may call without them. TestWhoMayCancelATask has what that is for a
// cancel. Only an administrator holds both scopes of a purge, so
// TestAConfirmedTopicControllerReachesItsRoutesAndNoOther and
// TestAPurgeNeedsTheScopeOfTheQueue have it, in the package of the middleware.
var WideningScopes = map[string]string{
	"codeq:tasks:cancel":  "POST /v1/codeq/tasks/:id/cancel",
	"codeq:queues:manage": "DELETE /v1/codeq/admin/topics/:topicName/subscriptions/:name?purge=true",
}

// ScopedToken mints a token of tenant for the audience of the producers, with
// scopes and with the grant for eventTypes. nil eventTypes are a token without
// that claim, and an empty list is a token whose claim is an empty list: the
// server tells the two apart (ADR 0030). mutate may edit its claims.
func (s *Suite) ScopedToken(tenant string, scopes, eventTypes []string, mutate ...func(map[string]any)) string {
	now := time.Now().Unix()
	claims := map[string]any{
		"iss": "https://identity.binding.test", "aud": "codeq-producer", "sub": "api-key-of-" + tenant, "tid": tenant,
		"scope": strings.Join(scopes, " "), "iat": now - 5, "exp": now + 295,
	}
	if eventTypes != nil {
		claims["eventTypes"] = eventTypes
	}
	for _, edit := range mutate {
		edit(claims)
	}
	return s.Sign(claims)
}

// Request calls the route of a row, about objects that do not exist.
func (s *Suite) Request(row, token string) ApiResult {
	s.T.Helper()
	method, path, _ := strings.Cut(row, " ")
	path = strings.NewReplacer(":id", "no-such-task", ":name", "no-such-schedule", ":topicName", "no-such-topic", ":command", "scopes", ":group", "0").Replace(path)
	return s.Call(method, path, token, map[string]any{})
}

// Opened reports whether an answer is one of the route itself, a success or
// not, and no refusal of the token.
func Opened(r ApiResult) bool {
	return r.Status != http.StatusUnauthorized && r.Status != http.StatusForbidden
}
