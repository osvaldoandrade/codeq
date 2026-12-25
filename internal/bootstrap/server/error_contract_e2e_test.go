package server

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// expectDocumentedError holds an answer that is no success to the error
// contract (docs/errors.md): a code whose status is the one answered, and a
// message. The end-to-end suites pass every answer they get through it.
func expectDocumentedError(t *testing.T, status int, body map[string]any, raw, label string) {
	t.Helper()
	if status < http.StatusBadRequest {
		return
	}
	code, _ := body["error"].(string)
	message, _ := body["message"].(string)
	if !slices.Contains(domain.ErrorCodes(), code) || apierror.Status(code) != status || message == "" {
		t.Fatalf("%s: %d %s is no documented error: want a code of that status and a message", label, status, raw)
	}
}

// TestUnknownRouteAndPanicAnswerWithACode: the answers no handler writes, for
// a path the API does not have and for a handler that panics, keep the shape
// of every other error.
func TestUnknownRouteAndPanicAnswerWithACode(t *testing.T) {
	engine := (&pebbleRuntime{cfg: &config.Config{}, logger: slog.New(slog.DiscardHandler)}).httpEngine()
	engine.GET("/panics", func(*gin.Context) { panic("secret detail") })
	engine.GET("/panics-late", func(c *gin.Context) {
		c.String(http.StatusOK, "written")
		panic("secret detail")
	})
	for _, tc := range []struct {
		method, path string
		status       int
		body         string
	}{
		{http.MethodGet, "/v1/codeq/no-such-route", http.StatusNotFound, `{"error":"not_found","message":"no such route"}`},
		{http.MethodPost, "/panics", http.StatusNotFound, `{"error":"not_found","message":"no such route"}`},
		{http.MethodGet, "/panics", http.StatusInternalServerError, `{"error":"internal","message":"the server failed to handle the request"}`},
		{http.MethodGet, "/panics-late", http.StatusOK, "written"},
	} {
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, http.NoBody))
		if rec.Code != tc.status || rec.Body.String() != tc.body {
			t.Errorf("%s %s: %d %s, want %d %s", tc.method, tc.path, rec.Code, rec.Body.String(), tc.status, tc.body)
		}
	}
}

// refusal is a request that a route must refuse, and the code it must give.
type refusal struct {
	name  string
	path  string
	token string
	body  any
	code  *domain.Error
}

// contractTasks are the tasks the walk sends requests about, one per state
// that decides an answer. All of them belong to the tenant of the static
// tokens but foreign and reserved, whose command takes a grant.
type contractTasks struct{ pending, held, finished, foreign, reserved string }

func (s *bindingSuite) contractTasks() contractTasks {
	s.t.Helper()
	const command = "contract"
	var out contractTasks
	out.finished = s.createTask(staticProducerTok, command)
	s.claimAll(command, 1)
	done := s.call(http.MethodPost, pathTasks+"/"+out.finished+"/result", staticWorkerTok, map[string]any{keyStatus: statusCompleted, keyResult: okResult})
	s.expect(done, http.StatusOK, "", "finish a task")
	out.held = s.createTask(staticProducerTok, command)
	s.claimAll(command, 1)
	out.pending = s.createTask(staticProducerTok, command)
	named := s.call(http.MethodPost, pathTasks, s.producerToken(isoTenantA), map[string]any{keyCommand: command, keyPayload: 1, fwdTaskID: "taken-by-another-tenant"})
	s.expect(named, http.StatusAccepted, "", "a named task of another tenant")
	out.foreign, _ = named.body[keyID].(string)
	out.reserved = s.createTask(s.scopedToken(isoTenantA, nil, []string{"cf-contract"}), "cf-contract")
	return out
}

// leaseHolderRefusals is what every route of a lease holder answers, by the
// state of the task (#736).
func (s *bindingSuite) leaseHolderRefusals(tasks contractTasks, action string, body any) []refusal {
	path := func(id string) string { return pathTasks + "/" + id + "/" + action }
	return []refusal{
		{name: "unknown task", path: path("no-such-task"), token: staticWorkerTok, body: body, code: domain.ErrTaskNotFound},
		{name: "task of another tenant", path: path(tasks.foreign), token: staticWorkerTok, body: body, code: domain.ErrTaskNotFound},
		{name: "task nobody holds", path: path(tasks.pending), token: staticWorkerTok, body: body, code: domain.ErrTaskNotInProgress},
		{name: "finished task", path: path(tasks.finished), token: staticWorkerTok, body: body, code: domain.ErrTaskNotInProgress},
		{name: "task another worker holds", path: path(tasks.held), token: s.workerToken("local-tenant", "another-worker"), body: body, code: domain.ErrNotLeaseOwner},
		{name: "token without the scope", path: path(tasks.held), token: s.scopelessWorkerToken(), body: body, code: domain.ErrForbidden},
	}
}

// scopelessWorkerToken is a valid worker token with a scope no route asks for.
func (s *bindingSuite) scopelessWorkerToken() string {
	now := time.Now().Unix()
	return s.sign(map[string]any{
		claimIssuer: bindingIssuer, claimAudience: topicTestWorkerAudience, claimSubject: "no-scope", "tid": "local-tenant",
		claimScope: "codeq:other", claimEventTypes: []string{"*"}, claimIssuedAt: now - 5, claimExpiry: now + 295,
	})
}

// routeRefusals has at least one request each route must refuse, by method and
// registered path.
func (s *bindingSuite) routeRefusals(tasks contractTasks) map[string][]refusal {
	const (
		topics    = pathAdmin + "/topics"
		schedules = pathAdmin + "/schedules"
	)
	producer, admin, worker := s.producerToken(isoTenantA), staticProducerTok, staticWorkerTok
	operator := s.scopedToken("platform", []string{auth.ScopeOperator}, nil)
	const cluster = pathAdmin + "/cluster"
	// The cluster routes of a node without Raft. The tests of the handler and of
	// a cluster have the other refusals.
	noCluster := func(path string) []refusal {
		return []refusal{
			{name: "no operator", path: cluster + path, token: admin, code: domain.ErrForbidden},
			{name: "no Raft", path: cluster + path, token: operator, code: domain.ErrFeatureUnavailable},
		}
	}
	onlyRender := s.workerToken("local-tenant", "render-worker", "render")
	bearing := func(size int64) any {
		return sized(s.t, size, func(pad string) any { return map[string]any{keyCommand: "c", keyPayload: pad} })
	}
	malformed := json.RawMessage(`[1]`)
	cancel := func(id string) string { return pathTasks + "/" + id + "/cancel" }
	policy := map[string]any{"priorityTiers": []int{0}, "maxAttempts": 1, "deadLetterTopicRef": "dlq"}
	out := map[string][]refusal{
		"POST /v1/codeq/tasks": {
			{name: "no command", path: pathTasks, token: admin, body: map[string]any{keyPayload: 1}, code: domain.ErrInvalidRequest},
			{name: "malformed runAt", path: pathTasks, token: admin, body: map[string]any{keyCommand: "c", keyPayload: 1, "runAt": "soon"}, code: domain.ErrInvalidRequest},
			{name: "body over the limit", path: pathTasks, token: admin, body: bearing(config.DefaultMaxBodyBytes + 1), code: domain.ErrPayloadTooLarge},
			{name: "reserved command", path: pathTasks, token: producer, body: map[string]any{keyCommand: "cf-reserved", keyPayload: 1}, code: domain.ErrEventTypeNotAllowed},
			{name: "task ID of another tenant", path: pathTasks, token: admin, body: map[string]any{keyCommand: "contract", keyPayload: 1, fwdTaskID: tasks.foreign}, code: domain.ErrTaskIDConflict},
			{name: "deadline without the policy", path: pathTasks, token: admin, body: map[string]any{keyCommand: "c", keyPayload: 1, "expiresAt": "2999-01-01T00:00:00Z"}, code: domain.ErrInvalidRequest},
		},
		"POST /v1/codeq/tasks/batch": {
			{name: "no tasks", path: pathTasksBatch, token: admin, body: map[string]any{keyTasks: []any{}}, code: domain.ErrInvalidRequest},
			{name: "one malformed item", path: pathTasksBatch, token: admin, body: map[string]any{keyTasks: []any{map[string]any{keyCommand: "c"}, 1}}, code: domain.ErrInvalidRequest},
			{name: "reserved command", path: pathTasksBatch, token: producer, body: map[string]any{keyTasks: []any{map[string]any{keyCommand: "cf-reserved"}}}, code: domain.ErrEventTypeNotAllowed},
		},
		"POST /v1/codeq/topics/:topicName/publish": {
			{name: "unknown topic", path: publishPath("none"), token: admin, body: map[string]any{keyPayload: 1}, code: domain.ErrNotFound},
			{name: "no payload", path: publishPath("none"), token: admin, body: map[string]any{}, code: domain.ErrInvalidRequest},
			{name: "a key of a create", path: publishPath("none"), token: admin, body: map[string]any{keyPayload: 1, keyIdempotency: "k"}, code: domain.ErrInvalidRequest},
			{name: "the ID of a task", path: publishPath("none"), token: admin, body: map[string]any{keyPayload: 1, fwdTaskID: "t"}, code: domain.ErrInvalidRequest},
			{name: "body over the limit", path: publishPath("none"), token: admin, body: bearing(config.DefaultMaxBodyBytes + 1), code: domain.ErrPayloadTooLarge},
			{name: "reserved topic", path: publishPath("cf-reserved"), token: producer, body: map[string]any{keyPayload: 1}, code: domain.ErrEventTypeNotAllowed},
		},
		"POST /v1/codeq/tasks/:id/cancel": {
			{name: "unknown task", path: cancel("no-such-task"), token: admin, code: domain.ErrTaskNotFound},
			{name: "task of another tenant", path: cancel(tasks.foreign), token: admin, code: domain.ErrTaskNotFound},
			{name: "finished task", path: cancel(tasks.finished), token: admin, code: domain.ErrTaskAlreadyFinished},
			{name: "reserved command", path: cancel(tasks.reserved), token: producer, code: domain.ErrEventTypeNotAllowed},
			{name: "malformed body", path: cancel(tasks.pending), token: admin, body: malformed, code: domain.ErrInvalidRequest},
			{name: "reason over its limit", path: cancel(tasks.pending), token: admin, body: map[string]any{"reason": strings.Repeat("r", coretask.MaxCancelReason+1)}, code: domain.ErrInvalidRequest},
		},
		"POST /v1/codeq/tasks/claim": {
			{name: "malformed body", path: pathClaim, token: worker, body: malformed, code: domain.ErrInvalidRequest},
			{name: "command outside the grant", path: pathClaim, token: onlyRender, body: map[string]any{keyCommands: []string{"export"}}, code: domain.ErrEventTypeNotAllowed},
			{name: "token without the scope", path: pathClaim, token: s.scopelessWorkerToken(), body: map[string]any{}, code: domain.ErrForbidden},
		},
		"POST /v1/codeq/tasks/claim/batch": {
			{name: "no count", path: pathClaim + "/batch", token: worker, body: map[string]any{}, code: domain.ErrInvalidRequest},
			{name: "command outside the grant", path: pathClaim + "/batch", token: onlyRender, body: map[string]any{"count": 1, keyCommands: []string{"export"}}, code: domain.ErrEventTypeNotAllowed},
		},
		"POST /v1/codeq/tasks/:id/heartbeat": s.leaseHolderRefusals(tasks, "heartbeat", map[string]any{}),
		"POST /v1/codeq/tasks/:id/progress":  s.leaseHolderRefusals(tasks, "progress", map[string]any{keyProgress: 1}),
		"POST /v1/codeq/tasks/:id/abandon":   s.leaseHolderRefusals(tasks, "abandon", nil),
		"POST /v1/codeq/tasks/:id/nack":      s.leaseHolderRefusals(tasks, "nack", map[string]any{}),
		"POST /v1/codeq/tasks/:id/defer":     s.leaseHolderRefusals(tasks, "defer", map[string]any{}),
		"POST /v1/codeq/tasks/:id/result":    s.leaseHolderRefusals(tasks, "result", map[string]any{keyStatus: statusCompleted, keyResult: okResult}),
		"POST /v1/codeq/tasks/batch/results": {
			{name: "no results", path: pathTasks + "/batch/results", token: worker, body: map[string]any{keyResults: []any{}}, code: domain.ErrInvalidRequest},
			{name: "one malformed item", path: pathTasks + "/batch/results", token: worker, body: map[string]any{keyResults: []any{map[string]any{fwdTaskID: tasks.held, keyStatus: statusCompleted}, 1}}, code: domain.ErrInvalidRequest},
		},
		"GET /v1/codeq/tasks/:id": {
			{name: "unknown task", path: pathTasks + "/no-such-task", token: admin, code: domain.ErrTaskNotFound},
			{name: "task of another tenant", path: pathTasks + "/" + tasks.foreign, token: worker, code: domain.ErrTaskNotFound},
		},
		"GET /v1/codeq/tasks/:id/result": {
			{name: "unknown task", path: pathTasks + "/no-such-task/result", token: admin, code: domain.ErrTaskNotFound},
			{name: "task without a result", path: pathTasks + "/" + tasks.pending + "/result", token: admin, code: domain.ErrNotFound},
		},
		"GET /v1/codeq/raft/status": {
			{name: "malformed token", path: "/v1/codeq/raft/status", token: "wrong", code: domain.ErrUnauthorized},
		},
		"GET /v1/codeq/admin/topics": {
			{name: "limit out of range", path: topics + "?limit=501", token: admin, code: domain.ErrInvalidRequest},
			{name: "malformed cursor", path: topics + "?cursor=x", token: admin, code: domain.ErrInvalidRequest},
			{name: "unknown parameter", path: topics + "?allTenants=true", token: admin, code: domain.ErrInvalidRequest},
			{name: "limit given twice", path: topics + "?limit=1&limit=2", token: admin, code: domain.ErrInvalidRequest},
			{name: "no administrator", path: topics, token: producer, code: domain.ErrForbidden},
		},
		whoAmIRow: {
			{name: "malformed token", path: pathWhoAmI, token: "wrong", code: domain.ErrUnauthorized},
			{name: "token of two tenants", path: pathWhoAmI, token: s.scopedToken(isoTenantA, nil, nil, func(claims map[string]any) { claims[keyTenantID] = isoTenantB }), code: domain.ErrForbidden},
		},
		"PUT /v1/codeq/admin/topics/:topicName": {
			{name: "malformed body", path: topics + "/events", token: admin, body: malformed, code: domain.ErrInvalidRequest},
			{name: "invalid name", path: topics + "/Not_A_Topic", token: admin, body: policy, code: domain.ErrValidationFailed},
		},
		"GET /v1/codeq/admin/topics/:topicName": {
			{name: "unknown topic", path: topics + "/none", token: admin, code: domain.ErrNotFound},
		},
		"DELETE /v1/codeq/admin/topics/:topicName": {
			{name: "no deletion policy", path: topics + "/none", token: admin, code: domain.ErrInvalidRequest},
		},
		"GET /v1/codeq/admin/topics/:topicName/subscriptions": {
			{name: "unknown topic", path: topics + "/none/subscriptions", token: admin, code: domain.ErrNotFound},
			{name: "limit out of range", path: topics + "/none/subscriptions?limit=501", token: admin, code: domain.ErrInvalidRequest},
			{name: "malformed cursor", path: topics + "/none/subscriptions?cursor=x", token: admin, code: domain.ErrInvalidRequest},
			{name: "unknown parameter", path: topics + "/none/subscriptions?name=billing", token: admin, code: domain.ErrInvalidRequest},
			{name: "limit given twice", path: topics + "/none/subscriptions?limit=1&limit=2", token: admin, code: domain.ErrInvalidRequest},
			{name: "no administrator", path: topics + "/none/subscriptions", token: producer, code: domain.ErrForbidden},
		},
		"PUT /v1/codeq/admin/topics/:topicName/subscriptions/:name": {
			{name: "unknown topic", path: subscriptionPath("none", "billing"), token: admin, body: policy, code: domain.ErrNotFound},
			{name: "malformed body", path: subscriptionPath("none", "billing"), token: admin, body: malformed, code: domain.ErrInvalidRequest},
			{name: "invalid name", path: subscriptionPath("none", "Not_A_Label"), token: admin, body: policy, code: domain.ErrValidationFailed},
		},
		"GET /v1/codeq/admin/topics/:topicName/subscriptions/:name": {
			{name: "unknown subscription", path: subscriptionPath("none", "billing"), token: admin, code: domain.ErrNotFound},
		},
		"DELETE /v1/codeq/admin/topics/:topicName/subscriptions/:name": {
			{name: "no deletion policy", path: subscriptionPath("none", "billing"), token: admin, code: domain.ErrInvalidRequest},
		},
		"PUT /v1/codeq/admin/schedules/:name": {
			{name: "malformed body", path: schedules + "/nightly", token: admin, body: malformed, code: domain.ErrInvalidRequest},
			{name: "malformed cron", path: schedules + "/nightly", token: admin, body: map[string]any{"cron": "never", keyCommand: "c"}, code: domain.ErrValidationFailed},
		},
		"GET /v1/codeq/admin/schedules/:name": {
			{name: "unknown schedule", path: schedules + "/none", token: admin, code: domain.ErrNotFound},
		},
		"GET /v1/codeq/admin/schedules": {
			{name: "limit out of range", path: schedules + "?limit=501", token: admin, code: domain.ErrInvalidRequest},
			{name: "malformed cursor", path: schedules + "?cursor=x", token: admin, code: domain.ErrInvalidRequest},
			{name: "no administrator", path: schedules, token: producer, code: domain.ErrForbidden},
		},
		"DELETE /v1/codeq/admin/schedules/:name": {{name: "invalid name", path: schedules + "/Not_A_Label", token: admin, code: domain.ErrValidationFailed}},
		"POST /v1/codeq/admin/schedules/:name/run": {
			{name: "unknown schedule", path: schedules + "/none/run", token: admin, code: domain.ErrNotFound},
			{name: "invalid name", path: schedules + "/Not_A_Label/run", token: admin, code: domain.ErrValidationFailed},
		},
		"GET /v1/codeq/admin/queues": {
			{name: "no administrator", path: pathAdminQueues, token: producer, code: domain.ErrForbidden},
			{name: "malformed cursor", path: pathAdminQueues + "?cursor=x", token: admin, code: domain.ErrInvalidRequest},
		},
		"GET /v1/codeq/admin/queues/:command": {{name: "no administrator", path: pathAdminQueues + "/contract", token: producer, code: domain.ErrForbidden}},
		"GET /v1/codeq/admin/queues/:command/tasks": {
			{name: "unknown state", path: pathAdminQueues + "/contract/tasks?state=lost", token: admin, code: domain.ErrInvalidRequest},
			{name: "malformed cursor", path: pathAdminQueues + "/contract/tasks?state=ready&cursor=x", token: admin, code: domain.ErrInvalidRequest},
		},
		"POST /v1/codeq/admin/queues/:command/pause": {
			{name: "malformed body", path: pathAdminQueues + "/contract/pause", token: admin, body: malformed, code: domain.ErrInvalidRequest},
			{name: "reason over the limit", path: pathAdminQueues + "/contract/pause", token: admin, body: map[string]any{keyReason: strings.Repeat("x", 501)}, code: domain.ErrInvalidRequest},
		},
		"POST /v1/codeq/admin/queues/:command/resume": {
			{name: "malformed body", path: pathAdminQueues + "/contract/resume", token: admin, body: malformed, code: domain.ErrInvalidRequest},
			{name: "no administrator", path: pathAdminQueues + "/contract/resume", token: producer, code: domain.ErrForbidden},
		},
		"POST /v1/codeq/admin/queues/:command/purge": {
			{name: "no state", path: pathAdminQueues + "/contract/purge", token: admin, code: domain.ErrInvalidRequest},
			{name: "tasks in progress", path: pathAdminQueues + "/contract/purge?state=inProgress", token: admin, code: domain.ErrInvalidRequest},
			{name: "limit out of range", path: pathAdminQueues + "/contract/purge?state=ready&limit=5000", token: admin, code: domain.ErrInvalidRequest},
		},
		"GET /v1/codeq/admin/audit": {
			{name: "unknown action", path: pathAudit + "?action=topic.rename", token: admin, code: domain.ErrInvalidRequest},
			{name: "malformed since", path: pathAudit + "?since=yesterday", token: admin, code: domain.ErrInvalidRequest},
			{name: "malformed cursor", path: pathAudit + "?cursor=x", token: admin, code: domain.ErrInvalidRequest},
			{name: "every tenant", path: pathAudit + "?allTenants=true", token: admin, code: domain.ErrForbidden},
		},
		"POST /v1/codeq/admin/queues/:command/dlq/requeue": {
			{name: "limit out of range", path: pathAdminQueues + "/contract/dlq/requeue?limit=5000", token: admin, code: domain.ErrInvalidRequest},
		},
		"POST /v1/codeq/admin/tasks/:id/requeue": {
			{name: "unknown task", path: pathAdminTask("no-such-task") + "/requeue", token: admin, code: domain.ErrTaskNotFound},
			{name: "task outside the dead-letter queue", path: pathAdminTask(tasks.pending) + "/requeue", token: admin, code: domain.ErrTaskNotInDLQ},
		},
		"DELETE /v1/codeq/admin/tasks/:id": {
			{name: "unknown task", path: pathAdminTask("no-such-task"), token: admin, code: domain.ErrTaskNotFound},
			{name: "task in progress", path: pathAdminTask(tasks.held), token: admin, code: domain.ErrTaskInProgress},
		},
		"GET /v1/codeq/admin/callbacks": {
			{name: "no state", path: pathCallbacks, token: admin, code: domain.ErrInvalidRequest},
			{name: "limit out of range", path: pathCallbacks + "?state=failed&limit=501", token: admin, code: domain.ErrInvalidRequest},
			{name: "malformed cursor", path: pathCallbacks + "?state=pending&cursor=x", token: admin, code: domain.ErrInvalidRequest},
			{name: "no administrator", path: pathCallbacks + "?state=failed", token: producer, code: domain.ErrForbidden},
		},
		"POST /v1/codeq/admin/callbacks/:id/redeliver": {
			{name: "unknown callback", path: pathCallbacks + "/none/redeliver", token: admin, code: domain.ErrNotFound},
			{name: "no administrator", path: pathCallbacks + "/none/redeliver", token: producer, code: domain.ErrForbidden},
		},
		"POST /v1/codeq/admin/tasks/cleanup": {
			{name: "cutoff in the future", path: pathCleanup, token: admin, body: map[string]any{keyBefore: "2999-01-01T00:00:00Z"}, code: domain.ErrInvalidRequest},
			{name: "malformed body", path: pathCleanup, token: admin, body: malformed, code: domain.ErrInvalidRequest},
		},
		"GET /v1/codeq/admin/cluster/members":             noCluster("/members"),
		"POST /v1/codeq/admin/cluster/members":            noCluster("/members"),
		"DELETE /v1/codeq/admin/cluster/members/:id":      noCluster("/members/node-4"),
		"POST /v1/codeq/admin/cluster/transfer":           noCluster("/transfer"),
		"GET /v1/codeq/admin/cluster/node":                noCluster("/node"),
		"POST /v1/codeq/admin/cluster/node/welcome":       noCluster("/node/welcome"),
		"POST /v1/codeq/admin/cluster/node/groups/:group": noCluster("/node/groups/0"),
		"POST /v1/codeq/admin/cluster/node/transferred":   noCluster("/node/transferred"),
		takesBackup: {
			{name: "no operator", path: pathBackup, token: admin, code: domain.ErrForbidden},
			{name: "a body", path: pathBackup, token: operator, body: bearing(maxControlBodyBytes + 1), code: domain.ErrPayloadTooLarge},
		},
		// Without Raft there is no quorum to verify, and the node drains.
		"GET /readyz/raft": {{name: "no Raft", path: "/readyz/raft", code: domain.ErrNotReady}},
		"GET /readyz":      {{name: "draining", path: "/readyz", code: domain.ErrNotReady}},
		"GET /healthz":     {{name: "draining", path: "/healthz", code: domain.ErrNotReady}},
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

// TestEveryRouteRefusesWithADocumentedCode walks the routes the server has
// registered. Each one refuses at least one request with the code expected of
// it, and callWith holds every answer to the contract. A new route fails here
// until the table has a request for it.
func TestEveryRouteRefusesWithADocumentedCode(t *testing.T) {
	s := newBindingSuite(t)
	refusals := s.routeRefusals(s.contractTasks())
	s.app.Readiness.SetDraining(true)

	registered := map[string]bool{}
	for _, route := range s.engine.Routes() {
		key := route.Method + " " + route.Path
		registered[key] = true
		if routesWithoutErrors[key] {
			continue
		}
		if len(refusals[key]) == 0 {
			t.Errorf("%s: no request that it must refuse; add one to routeRefusals", key)
		}
		for _, tc := range refusals[key] {
			r := s.call(route.Method, tc.path, tc.token, tc.body)
			s.expect(r, apierror.Status(tc.code.Code), tc.code.Code, key+", "+tc.name)
		}
		if strings.HasPrefix(route.Path, "/v1/") {
			path := strings.NewReplacer(":id", "t-1", ":name", "n", ":topicName", "n", ":command", "c", ":group", "0").Replace(route.Path)
			s.expect(s.call(route.Method, path, "", nil), http.StatusUnauthorized, domain.ErrUnauthorized.Code, key+", without a token")
		}
	}
	for key := range refusals {
		if !registered[key] {
			t.Errorf("%s: the table has requests for a route the server does not have", key)
		}
	}
}

// TestTheHeadersOfAnAnswerE2E: a 401 says that it wants a bearer token, or that
// the one of the request is not good. The ID of a request is the one of its
// caller, as long as the log can take it.
func TestTheHeadersOfAnAnswerE2E(t *testing.T) {
	s := newBindingSuite(t)
	longest := strings.Repeat("r", 128)
	for what, tc := range map[string]struct {
		token, id string
		status    int
		challenge string
		another   bool // the server chooses an ID of its own
	}{
		"no token":            {"", "r-1", http.StatusUnauthorized, `Bearer realm="codeq"`, false},
		"a token of nobody":   {"Bearer nobody", "r-2", http.StatusUnauthorized, `Bearer realm="codeq", error="invalid_token"`, false},
		"the longest ID":      {"Bearer " + staticProducerTok, longest, http.StatusNotFound, "", false},
		"an ID over the size": {"Bearer " + staticProducerTok, longest + "r", http.StatusNotFound, "", true},
		"no ID":               {"Bearer " + staticProducerTok, "", http.StatusNotFound, "", true},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, s.base+pathTasks+"/no-task", http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		for name, value := range map[string]string{"Authorization": tc.token, "X-Request-Id": tc.id} {
			if value != "" {
				req.Header.Set(name, value)
			}
		}
		resp, err := s.client.Do(req)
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
