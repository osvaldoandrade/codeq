package contract

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// leaseHolderRefusals is what every route of a lease holder answers, by the
// state of the task (#736).
func leaseHolderRefusals(s *suite.Suite, tasks suite.ContractTasks, action string, body any) []suite.Refusal {
	path := func(id string) string { return "/v1/codeq/tasks/" + id + "/" + action }
	return []suite.Refusal{
		{Name: "unknown task", Path: path("no-such-task"), Token: suite.StaticWorker, Body: body, Code: domain.ErrTaskNotFound},
		{Name: "task of another tenant", Path: path(tasks.Foreign), Token: suite.StaticWorker, Body: body, Code: domain.ErrTaskNotFound},
		{Name: "task nobody holds", Path: path(tasks.Pending), Token: suite.StaticWorker, Body: body, Code: domain.ErrTaskNotInProgress},
		{Name: "finished task", Path: path(tasks.Finished), Token: suite.StaticWorker, Body: body, Code: domain.ErrTaskNotInProgress},
		{Name: "task another worker holds", Path: path(tasks.Held), Token: s.WorkerToken("local-tenant", "another-worker"), Body: body, Code: domain.ErrNotLeaseOwner},
		{Name: "token without the scope", Path: path(tasks.Held), Token: scopelessWorkerToken(s), Body: body, Code: domain.ErrForbidden},
	}
}

// scopelessWorkerToken is a valid worker token with a scope no route asks for.
func scopelessWorkerToken(s *suite.Suite) string {
	now := time.Now().Unix()
	return s.Sign(map[string]any{
		"iss": "https://identity.binding.test", "aud": "codeq-worker", "sub": "no-scope", "tid": "local-tenant",
		"scope": "codeq:other", "eventTypes": []string{"*"}, "iat": now - 5, "exp": now + 295,
	})
}

// routeRefusals has at least one request each route must refuse, by method and
// registered path.
func routeRefusals(s *suite.Suite, tasks suite.ContractTasks) map[string][]suite.Refusal {
	const (
		topics    = "/v1/codeq/admin/topics"
		schedules = "/v1/codeq/admin/schedules"
	)
	producer, admin, worker := s.ProducerToken("tenant-a"), suite.StaticProducer, suite.StaticWorker
	operator := s.ScopedToken("platform", []string{"codeq:operator"}, nil)
	const cluster = "/v1/codeq/admin/cluster"
	// The cluster routes of a node without Raft. The tests of the handler and of
	// a cluster have the other refusals.
	noCluster := func(path string) []suite.Refusal {
		return []suite.Refusal{
			{Name: "no operator", Path: cluster + path, Token: admin, Code: domain.ErrForbidden},
			{Name: "no Raft", Path: cluster + path, Token: operator, Code: domain.ErrFeatureUnavailable},
		}
	}
	onlyRender := s.WorkerToken("local-tenant", "render-worker", "render")
	bearing := func(size int64) any {
		return suite.Sized(s.T, size, func(pad string) any { return map[string]any{"command": "c", "payload": pad} })
	}
	malformed := json.RawMessage(`[1]`)
	cancel := func(id string) string { return "/v1/codeq/tasks/" + id + "/cancel" }
	policy := map[string]any{"priorityTiers": []int{0}, "maxAttempts": 1, "deadLetterTopicRef": "dlq"}
	out := map[string][]suite.Refusal{
		"POST /v1/codeq/tasks": {
			{Name: "no command", Path: "/v1/codeq/tasks", Token: admin, Body: map[string]any{"payload": 1}, Code: domain.ErrInvalidRequest},
			{Name: "malformed runAt", Path: "/v1/codeq/tasks", Token: admin, Body: map[string]any{"command": "c", "payload": 1, "runAt": "soon"}, Code: domain.ErrInvalidRequest},
			{Name: "body over the limit", Path: "/v1/codeq/tasks", Token: admin, Body: bearing(1048576 + 1), Code: domain.ErrPayloadTooLarge},
			{Name: "reserved command", Path: "/v1/codeq/tasks", Token: producer, Body: map[string]any{"command": "cf-reserved", "payload": 1}, Code: domain.ErrEventTypeNotAllowed},
			{Name: "task ID of another tenant", Path: "/v1/codeq/tasks", Token: admin, Body: map[string]any{"command": "contract", "payload": 1, "taskId": tasks.Foreign}, Code: domain.ErrTaskIDConflict},
			{Name: "deadline without the policy", Path: "/v1/codeq/tasks", Token: admin, Body: map[string]any{"command": "c", "payload": 1, "expiresAt": "2999-01-01T00:00:00Z"}, Code: domain.ErrInvalidRequest},
		},
		"POST /v1/codeq/tasks/batch": {
			{Name: "no tasks", Path: "/v1/codeq/tasks/batch", Token: admin, Body: map[string]any{"tasks": []any{}}, Code: domain.ErrInvalidRequest},
			{Name: "one malformed item", Path: "/v1/codeq/tasks/batch", Token: admin, Body: map[string]any{"tasks": []any{map[string]any{"command": "c"}, 1}}, Code: domain.ErrInvalidRequest},
			{Name: "reserved command", Path: "/v1/codeq/tasks/batch", Token: producer, Body: map[string]any{"tasks": []any{map[string]any{"command": "cf-reserved"}}}, Code: domain.ErrEventTypeNotAllowed},
		},
		"POST /v1/codeq/topics/:topicName/publish": {
			{Name: "unknown topic", Path: suite.PublishPath("none"), Token: admin, Body: map[string]any{"payload": 1}, Code: domain.ErrNotFound},
			{Name: "no payload", Path: suite.PublishPath("none"), Token: admin, Body: map[string]any{}, Code: domain.ErrInvalidRequest},
			{Name: "a key of a create", Path: suite.PublishPath("none"), Token: admin, Body: map[string]any{"payload": 1, "idempotencyKey": "k"}, Code: domain.ErrInvalidRequest},
			{Name: "the ID of a task", Path: suite.PublishPath("none"), Token: admin, Body: map[string]any{"payload": 1, "taskId": "t"}, Code: domain.ErrInvalidRequest},
			{Name: "body over the limit", Path: suite.PublishPath("none"), Token: admin, Body: bearing(1048576 + 1), Code: domain.ErrPayloadTooLarge},
			{Name: "reserved topic", Path: suite.PublishPath("cf-reserved"), Token: producer, Body: map[string]any{"payload": 1}, Code: domain.ErrEventTypeNotAllowed},
		},
		"POST /v1/codeq/tasks/:id/cancel": {
			{Name: "unknown task", Path: cancel("no-such-task"), Token: admin, Code: domain.ErrTaskNotFound},
			{Name: "task of another tenant", Path: cancel(tasks.Foreign), Token: admin, Code: domain.ErrTaskNotFound},
			{Name: "finished task", Path: cancel(tasks.Finished), Token: admin, Code: domain.ErrTaskAlreadyFinished},
			{Name: "reserved command", Path: cancel(tasks.Reserved), Token: producer, Code: domain.ErrEventTypeNotAllowed},
			{Name: "malformed body", Path: cancel(tasks.Pending), Token: admin, Body: malformed, Code: domain.ErrInvalidRequest},
			{Name: "reason over its limit", Path: cancel(tasks.Pending), Token: admin, Body: map[string]any{"reason": strings.Repeat("r", 1024+1)}, Code: domain.ErrInvalidRequest},
		},
		"POST /v1/codeq/tasks/claim": {
			{Name: "malformed body", Path: "/v1/codeq/tasks/claim", Token: worker, Body: malformed, Code: domain.ErrInvalidRequest},
			{Name: "command outside the grant", Path: "/v1/codeq/tasks/claim", Token: onlyRender, Body: map[string]any{"commands": []string{"export"}}, Code: domain.ErrEventTypeNotAllowed},
			{Name: "token without the scope", Path: "/v1/codeq/tasks/claim", Token: scopelessWorkerToken(s), Body: map[string]any{}, Code: domain.ErrForbidden},
		},
		"POST /v1/codeq/tasks/claim/batch": {
			{Name: "no count", Path: "/v1/codeq/tasks/claim/batch", Token: worker, Body: map[string]any{}, Code: domain.ErrInvalidRequest},
			{Name: "command outside the grant", Path: "/v1/codeq/tasks/claim/batch", Token: onlyRender, Body: map[string]any{"count": 1, "commands": []string{"export"}}, Code: domain.ErrEventTypeNotAllowed},
		},
		"POST /v1/codeq/tasks/:id/heartbeat": leaseHolderRefusals(s, tasks, "heartbeat", map[string]any{}),
		"POST /v1/codeq/tasks/:id/progress":  leaseHolderRefusals(s, tasks, "progress", map[string]any{"progress": 1}),
		"POST /v1/codeq/tasks/:id/abandon":   leaseHolderRefusals(s, tasks, "abandon", nil),
		"POST /v1/codeq/tasks/:id/nack":      leaseHolderRefusals(s, tasks, "nack", map[string]any{}),
		"POST /v1/codeq/tasks/:id/defer":     leaseHolderRefusals(s, tasks, "defer", map[string]any{}),
		"POST /v1/codeq/tasks/:id/result":    leaseHolderRefusals(s, tasks, "result", map[string]any{"status": "COMPLETED", "result": suite.OkResult}),
		"POST /v1/codeq/tasks/batch/results": {
			{Name: "no results", Path: "/v1/codeq/tasks/batch/results", Token: worker, Body: map[string]any{"results": []any{}}, Code: domain.ErrInvalidRequest},
			{Name: "one malformed item", Path: "/v1/codeq/tasks/batch/results", Token: worker, Body: map[string]any{"results": []any{map[string]any{"taskId": tasks.Held, "status": "COMPLETED"}, 1}}, Code: domain.ErrInvalidRequest},
		},
		"GET /v1/codeq/tasks/:id": {
			{Name: "unknown task", Path: "/v1/codeq/tasks/no-such-task", Token: admin, Code: domain.ErrTaskNotFound},
			{Name: "task of another tenant", Path: "/v1/codeq/tasks/" + tasks.Foreign, Token: worker, Code: domain.ErrTaskNotFound},
		},
		"GET /v1/codeq/tasks/:id/result": {
			{Name: "unknown task", Path: "/v1/codeq/tasks/no-such-task/result", Token: admin, Code: domain.ErrTaskNotFound},
			{Name: "task without a result", Path: "/v1/codeq/tasks/" + tasks.Pending + "/result", Token: admin, Code: domain.ErrNotFound},
		},
		"GET /v1/codeq/raft/status": {
			{Name: "malformed token", Path: "/v1/codeq/raft/status", Token: "wrong", Code: domain.ErrUnauthorized},
		},
		"GET /v1/codeq/admin/topics": {
			{Name: "limit out of range", Path: topics + "?limit=501", Token: admin, Code: domain.ErrInvalidRequest},
			{Name: "malformed cursor", Path: topics + "?cursor=x", Token: admin, Code: domain.ErrInvalidRequest},
			{Name: "unknown parameter", Path: topics + "?allTenants=true", Token: admin, Code: domain.ErrInvalidRequest},
			{Name: "limit given twice", Path: topics + "?limit=1&limit=2", Token: admin, Code: domain.ErrInvalidRequest},
			{Name: "no administrator", Path: topics, Token: producer, Code: domain.ErrForbidden},
		},
		"GET /v1/codeq/whoami": {
			{Name: "malformed token", Path: "/v1/codeq/whoami", Token: "wrong", Code: domain.ErrUnauthorized},
			{Name: "token of two tenants", Path: "/v1/codeq/whoami", Token: s.ScopedToken("tenant-a", nil, nil, func(claims map[string]any) { claims["tenantId"] = "tenant-b" }), Code: domain.ErrForbidden},
		},
		"PUT /v1/codeq/admin/topics/:topicName": {
			{Name: "malformed body", Path: topics + "/events", Token: admin, Body: malformed, Code: domain.ErrInvalidRequest},
			{Name: "invalid name", Path: topics + "/Not_A_Topic", Token: admin, Body: policy, Code: domain.ErrValidationFailed},
		},
		"GET /v1/codeq/admin/topics/:topicName": {
			{Name: "unknown topic", Path: topics + "/none", Token: admin, Code: domain.ErrNotFound},
		},
		"DELETE /v1/codeq/admin/topics/:topicName": {
			{Name: "no deletion policy", Path: topics + "/none", Token: admin, Code: domain.ErrInvalidRequest},
		},
		"GET /v1/codeq/admin/topics/:topicName/subscriptions": {
			{Name: "unknown topic", Path: topics + "/none/subscriptions", Token: admin, Code: domain.ErrNotFound},
			{Name: "limit out of range", Path: topics + "/none/subscriptions?limit=501", Token: admin, Code: domain.ErrInvalidRequest},
			{Name: "malformed cursor", Path: topics + "/none/subscriptions?cursor=x", Token: admin, Code: domain.ErrInvalidRequest},
			{Name: "unknown parameter", Path: topics + "/none/subscriptions?name=billing", Token: admin, Code: domain.ErrInvalidRequest},
			{Name: "limit given twice", Path: topics + "/none/subscriptions?limit=1&limit=2", Token: admin, Code: domain.ErrInvalidRequest},
			{Name: "no administrator", Path: topics + "/none/subscriptions", Token: producer, Code: domain.ErrForbidden},
		},
		"PUT /v1/codeq/admin/topics/:topicName/subscriptions/:name": {
			{Name: "unknown topic", Path: suite.SubscriptionPath("none", "billing"), Token: admin, Body: policy, Code: domain.ErrNotFound},
			{Name: "malformed body", Path: suite.SubscriptionPath("none", "billing"), Token: admin, Body: malformed, Code: domain.ErrInvalidRequest},
			{Name: "invalid name", Path: suite.SubscriptionPath("none", "Not_A_Label"), Token: admin, Body: policy, Code: domain.ErrValidationFailed},
		},
		"GET /v1/codeq/admin/topics/:topicName/subscriptions/:name": {
			{Name: "unknown subscription", Path: suite.SubscriptionPath("none", "billing"), Token: admin, Code: domain.ErrNotFound},
		},
		"DELETE /v1/codeq/admin/topics/:topicName/subscriptions/:name": {
			{Name: "no deletion policy", Path: suite.SubscriptionPath("none", "billing"), Token: admin, Code: domain.ErrInvalidRequest},
		},
		"PUT /v1/codeq/admin/schedules/:name": {
			{Name: "malformed body", Path: schedules + "/nightly", Token: admin, Body: malformed, Code: domain.ErrInvalidRequest},
			{Name: "malformed cron", Path: schedules + "/nightly", Token: admin, Body: map[string]any{"cron": "never", "command": "c"}, Code: domain.ErrValidationFailed},
		},
		"GET /v1/codeq/admin/schedules/:name": {
			{Name: "unknown schedule", Path: schedules + "/none", Token: admin, Code: domain.ErrNotFound},
		},
		"GET /v1/codeq/admin/schedules": {
			{Name: "limit out of range", Path: schedules + "?limit=501", Token: admin, Code: domain.ErrInvalidRequest},
			{Name: "malformed cursor", Path: schedules + "?cursor=x", Token: admin, Code: domain.ErrInvalidRequest},
			{Name: "no administrator", Path: schedules, Token: producer, Code: domain.ErrForbidden},
		},
		"DELETE /v1/codeq/admin/schedules/:name": {{Name: "invalid name", Path: schedules + "/Not_A_Label", Token: admin, Code: domain.ErrValidationFailed}},
		"POST /v1/codeq/admin/schedules/:name/run": {
			{Name: "unknown schedule", Path: schedules + "/none/run", Token: admin, Code: domain.ErrNotFound},
			{Name: "invalid name", Path: schedules + "/Not_A_Label/run", Token: admin, Code: domain.ErrValidationFailed},
		},
		"GET /v1/codeq/admin/queues": {
			{Name: "no administrator", Path: "/v1/codeq/admin/queues", Token: producer, Code: domain.ErrForbidden},
			{Name: "malformed cursor", Path: "/v1/codeq/admin/queues?cursor=x", Token: admin, Code: domain.ErrInvalidRequest},
		},
		"GET /v1/codeq/admin/queues/:command": {{Name: "no administrator", Path: "/v1/codeq/admin/queues/contract", Token: producer, Code: domain.ErrForbidden}},
		"GET /v1/codeq/admin/queues/:command/tasks": {
			{Name: "unknown state", Path: "/v1/codeq/admin/queues/contract/tasks?state=lost", Token: admin, Code: domain.ErrInvalidRequest},
			{Name: "malformed cursor", Path: "/v1/codeq/admin/queues/contract/tasks?state=ready&cursor=x", Token: admin, Code: domain.ErrInvalidRequest},
		},
		"POST /v1/codeq/admin/queues/:command/pause": {
			{Name: "malformed body", Path: "/v1/codeq/admin/queues/contract/pause", Token: admin, Body: malformed, Code: domain.ErrInvalidRequest},
			{Name: "reason over the limit", Path: "/v1/codeq/admin/queues/contract/pause", Token: admin, Body: map[string]any{"reason": strings.Repeat("x", 501)}, Code: domain.ErrInvalidRequest},
		},
		"POST /v1/codeq/admin/queues/:command/resume": {
			{Name: "malformed body", Path: "/v1/codeq/admin/queues/contract/resume", Token: admin, Body: malformed, Code: domain.ErrInvalidRequest},
			{Name: "no administrator", Path: "/v1/codeq/admin/queues/contract/resume", Token: producer, Code: domain.ErrForbidden},
		},
		"POST /v1/codeq/admin/queues/:command/purge": {
			{Name: "no state", Path: "/v1/codeq/admin/queues/contract/purge", Token: admin, Code: domain.ErrInvalidRequest},
			{Name: "tasks in progress", Path: "/v1/codeq/admin/queues/contract/purge?state=inProgress", Token: admin, Code: domain.ErrInvalidRequest},
			{Name: "limit out of range", Path: "/v1/codeq/admin/queues/contract/purge?state=ready&limit=5000", Token: admin, Code: domain.ErrInvalidRequest},
		},
		"GET /v1/codeq/admin/audit": {
			{Name: "unknown action", Path: "/v1/codeq/admin/audit?action=topic.rename", Token: admin, Code: domain.ErrInvalidRequest},
			{Name: "malformed since", Path: "/v1/codeq/admin/audit?since=yesterday", Token: admin, Code: domain.ErrInvalidRequest},
			{Name: "malformed cursor", Path: "/v1/codeq/admin/audit?cursor=x", Token: admin, Code: domain.ErrInvalidRequest},
			{Name: "every tenant", Path: "/v1/codeq/admin/audit?allTenants=true", Token: admin, Code: domain.ErrForbidden},
		},
		"POST /v1/codeq/admin/queues/:command/dlq/requeue": {
			{Name: "limit out of range", Path: "/v1/codeq/admin/queues/contract/dlq/requeue?limit=5000", Token: admin, Code: domain.ErrInvalidRequest},
		},
		"POST /v1/codeq/admin/tasks/:id/requeue": {
			{Name: "unknown task", Path: suite.PathAdminTask("no-such-task") + "/requeue", Token: admin, Code: domain.ErrTaskNotFound},
			{Name: "task outside the dead-letter queue", Path: suite.PathAdminTask(tasks.Pending) + "/requeue", Token: admin, Code: domain.ErrTaskNotInDLQ},
		},
		"DELETE /v1/codeq/admin/tasks/:id": {
			{Name: "unknown task", Path: suite.PathAdminTask("no-such-task"), Token: admin, Code: domain.ErrTaskNotFound},
			{Name: "task in progress", Path: suite.PathAdminTask(tasks.Held), Token: admin, Code: domain.ErrTaskInProgress},
		},
		"GET /v1/codeq/admin/callbacks": {
			{Name: "no state", Path: "/v1/codeq/admin/callbacks", Token: admin, Code: domain.ErrInvalidRequest},
			{Name: "limit out of range", Path: "/v1/codeq/admin/callbacks?state=failed&limit=501", Token: admin, Code: domain.ErrInvalidRequest},
			{Name: "malformed cursor", Path: "/v1/codeq/admin/callbacks?state=pending&cursor=x", Token: admin, Code: domain.ErrInvalidRequest},
			{Name: "no administrator", Path: "/v1/codeq/admin/callbacks?state=failed", Token: producer, Code: domain.ErrForbidden},
		},
		"POST /v1/codeq/admin/callbacks/:id/redeliver": {
			{Name: "unknown callback", Path: "/v1/codeq/admin/callbacks/none/redeliver", Token: admin, Code: domain.ErrNotFound},
			{Name: "no administrator", Path: "/v1/codeq/admin/callbacks/none/redeliver", Token: producer, Code: domain.ErrForbidden},
		},
		"POST /v1/codeq/admin/tasks/cleanup": {
			{Name: "cutoff in the future", Path: "/v1/codeq/admin/tasks/cleanup", Token: admin, Body: map[string]any{"before": "2999-01-01T00:00:00Z"}, Code: domain.ErrInvalidRequest},
			{Name: "malformed body", Path: "/v1/codeq/admin/tasks/cleanup", Token: admin, Body: malformed, Code: domain.ErrInvalidRequest},
		},
		"GET /v1/codeq/admin/cluster/members":             noCluster("/members"),
		"POST /v1/codeq/admin/cluster/members":            noCluster("/members"),
		"DELETE /v1/codeq/admin/cluster/members/:id":      noCluster("/members/node-4"),
		"POST /v1/codeq/admin/cluster/transfer":           noCluster("/transfer"),
		"GET /v1/codeq/admin/cluster/node":                noCluster("/node"),
		"POST /v1/codeq/admin/cluster/node/welcome":       noCluster("/node/welcome"),
		"POST /v1/codeq/admin/cluster/node/groups/:group": noCluster("/node/groups/0"),
		"POST /v1/codeq/admin/cluster/node/transferred":   noCluster("/node/transferred"),
		"POST /v1/codeq/admin/cluster/backup": {
			{Name: "no operator", Path: "/v1/codeq/admin/cluster/backup", Token: admin, Code: domain.ErrForbidden},
			{Name: "a body", Path: "/v1/codeq/admin/cluster/backup", Token: operator, Body: bearing(1<<20 + 1), Code: domain.ErrPayloadTooLarge},
		},
		// Without Raft there is no quorum to verify, and the node drains.
		"GET /readyz/raft": {{Name: "no Raft", Path: "/readyz/raft", Code: domain.ErrNotReady}},
		"GET /readyz":      {{Name: "draining", Path: "/readyz", Code: domain.ErrNotReady}},
		"GET /healthz":     {{Name: "draining", Path: "/healthz", Code: domain.ErrNotReady}},
	}
	return out
}

// routesWithoutErrors have no request to refuse: they take no input and no
// token, and answer from the memory of the process.
var routesWithoutErrors = map[string]bool{
	"GET /livez":   true,
	"GET /version": true,
	"GET /metrics": true,
}

// whileDraining are the routes that a node without Raft refuses only while it stops.
var whileDraining = map[string]bool{"GET /readyz": true, "GET /healthz": true}

var inBraces = regexp.MustCompile(`\{(\w+)\}`)

// routes returns every route of the API, as the tables of this package name them, and those
// that the document leaves out for a reason.
func routes(t *testing.T) (all map[string]bool) {
	t.Helper()
	all = map[string]bool{}
	for route := range openapi.Excluded {
		if !strings.Contains(route, "/console") { // it is off
			all[route] = true
		}
	}
	for _, operation := range openapi.API(t).Operations {
		all[operation.Method+" "+inBraces.ReplaceAllString(operation.Path, ":$1")] = true
	}
	return all
}

// TestEveryRouteRefusesWithADocumentedCode walks the routes of the API. Each one refuses at
// least one request with the code expected of it, and callWith holds every answer to the
// contract. A new route fails here until the table has a request for it.
func TestEveryRouteRefusesWithADocumentedCode(t *testing.T) {
	t.Parallel()
	s := suite.New(t)
	refusals, known := routeRefusals(s, s.ContractTasks()), routes(t)
	refuse := func(key string) {
		method, path, _ := strings.Cut(key, " ")
		for _, tc := range refusals[key] {
			r := s.Call(method, tc.Path, tc.Token, tc.Body)
			s.Expect(r, suite.ErrorStatus(t, tc.Code.Code), tc.Code.Code, key+", "+tc.Name)
		}
		if strings.HasPrefix(path, "/v1/") {
			path = strings.NewReplacer(":id", "t-1", ":name", "n", ":topicName", "n", ":command", "c", ":group", "0").Replace(path)
			s.Expect(s.Call(method, path, "", nil), http.StatusUnauthorized, domain.ErrUnauthorized.Code, key+", without a token")
		}
	}
	for key := range known {
		switch {
		case routesWithoutErrors[key] || whileDraining[key]:
		case len(refusals[key]) == 0:
			t.Errorf("%s: no request that it must refuse; add one to routeRefusals", key)
		default:
			refuse(key)
		}
	}
	for key := range refusals {
		if !known[key] {
			t.Errorf("%s: the table has requests for a route the API does not have", key)
		}
	}
	s.BeginStop(t.Context())
	for key := range whileDraining {
		refuse(key)
	}
}

// TestTheHeadersOfAnAnswerE2E: a 401 says that it wants a bearer token, or that
// the one of the request is not good. The ID of a request is the one of its
// caller, as long as the log can take it.
func TestTheHeadersOfAnAnswerE2E(t *testing.T) {
	t.Parallel()
	s := suite.New(t)
	longest := strings.Repeat("r", 128)
	for what, tc := range map[string]struct {
		token, id string
		status    int
		challenge string
		another   bool // the server chooses an ID of its own
	}{
		"no token":            {"", "r-1", http.StatusUnauthorized, `Bearer realm="codeq"`, false},
		"a token of nobody":   {"Bearer nobody", "r-2", http.StatusUnauthorized, `Bearer realm="codeq", error="invalid_token"`, false},
		"the longest ID":      {"Bearer " + suite.StaticProducer, longest, http.StatusNotFound, "", false},
		"an ID over the size": {"Bearer " + suite.StaticProducer, longest + "r", http.StatusNotFound, "", true},
		"no ID":               {"Bearer " + suite.StaticProducer, "", http.StatusNotFound, "", true},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, s.Base+"/v1/codeq/tasks/no-task", http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		for name, value := range map[string]string{"Authorization": tc.token, "X-Request-Id": tc.id} {
			if value != "" {
				req.Header.Set(name, value)
			}
		}
		resp, err := s.Client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.Copy(io.Discard, resp.Body)
		if err = errors.Join(err, resp.Body.Close()); err != nil {
			t.Fatal(err)
		}
		if got := resp.Header.Get("WWW-Authenticate"); resp.StatusCode != tc.status || got != tc.challenge {
			t.Errorf("%s: %d with the challenge %q, want %d with %q", what, resp.StatusCode, got, tc.status, tc.challenge)
		}
		id := resp.Header.Get("X-Request-Id")
		if tc.another && (len(id) != 32 || id == tc.id) || !tc.another && id != tc.id {
			t.Errorf("%s: the request %q got the ID %q", what, tc.id, id)
		}
	}
}
