package access

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/osvaldoandrade/codeq/conformance/suite"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
)

// longestWait is the most that ?waitSeconds gives a request, in seconds.
const longestWait = 60

func TestBindingScopeE2E(t *testing.T) {
	t.Parallel()
	s := suite.New(t)
	publish := s.BindingToken("Publish", "acme", "orders", "pod-1", nil)
	subscribe := s.BindingToken("Subscribe", "acme", "orders", "pod-1", nil)
	t.Run("publish", func(t *testing.T) { s.T = t; publishRules(s, publish) })
	t.Run("batch", func(t *testing.T) { s.T = t; batchAllOrNothing(s, publish) })
	t.Run("read isolation", func(t *testing.T) { s.T = t; readIsolation(s, publish, subscribe) })
	t.Run("worker ownership", func(t *testing.T) { s.T = t; workerOwnership(s, publish, subscribe) })
	t.Run("route allow-list", func(t *testing.T) { s.T = t; routeAllowList(s, publish, subscribe) })
	t.Run("invalid binding tokens", func(t *testing.T) { s.T = t; invalidTokens(s) })
	t.Run("legacy unchanged", func(t *testing.T) { s.T = t; legacyUnchanged(s) })
	t.Run("grpc streams", func(t *testing.T) { s.T = t; grpcStreams(s, publish, subscribe) })
}

func publishRules(s *suite.Suite, publish string) {
	id := s.CreateTask(publish, "orders")
	task := s.Call(http.MethodGet, "/v1/codeq/tasks/"+id, publish, nil)
	s.Expect(task, http.StatusOK, "", "own task")
	if task.Body["tenantId"] != "acme" || task.Body["command"] != "orders" {
		s.T.Fatalf("task not bound to tid/command: %s", task.Raw)
	}
	r := s.Call(http.MethodPost, "/v1/codeq/tasks", publish, map[string]any{"command": "other-topic", "payload": 1})
	s.Expect(r, http.StatusForbidden, "event_type_not_allowed", "other command")
	r = s.Call(http.MethodPost, "/v1/codeq/tasks", publish, map[string]any{"command": "acme.orders", "payload": 1})
	s.Expect(r, http.StatusForbidden, "event_type_not_allowed", "topicId as command")
	r = s.Call(http.MethodPost, "/v1/codeq/tasks", publish, map[string]any{"command": "orders", "payload": 1, "webhook": "http://169.254.169.254/latest"})
	s.Expect(r, http.StatusForbidden, "webhook_not_allowed", "webhook")
}

func batchAllOrNothing(s *suite.Suite, publish string) {
	admin := s.AdminToken("acme")
	before := s.ReadyDepth(admin, "orders")
	item := func(command, webhook string) map[string]any {
		return map[string]any{"command": command, "payload": 1, "webhook": webhook}
	}
	r := s.Call(http.MethodPost, "/v1/codeq/tasks/batch", publish, map[string]any{"tasks": []any{item("orders", ""), item("orders", "https://example.com/hook")}})
	s.Expect(r, http.StatusForbidden, "webhook_not_allowed", "batch webhook")
	if r.Body["index"] != float64(1) {
		s.T.Fatalf("batch index = %v, want 1", r.Body["index"])
	}
	r = s.Call(http.MethodPost, "/v1/codeq/tasks/batch", publish, map[string]any{"tasks": []any{item("orders", ""), item("orders", ""), item("other", "")}})
	s.Expect(r, http.StatusForbidden, "event_type_not_allowed", "batch command")
	if r.Body["index"] != float64(2) {
		s.T.Fatalf("batch index = %v, want 2", r.Body["index"])
	}
	if after := s.ReadyDepth(admin, "orders"); after != before {
		s.T.Fatalf("refused batch enqueued tasks: ready %v -> %v", before, after)
	}
	r = s.Call(http.MethodPost, "/v1/codeq/tasks/batch", publish, map[string]any{"tasks": []any{
		item("orders", ""), map[string]any{"command": "orders", "payload": 1, "runAt": "not-a-time"},
	}})
	s.Expect(r, http.StatusOK, "", "batch per-item validation")
	results, _ := r.Body["results"].([]any)
	if len(results) != 2 || results[1].(map[string]any)["error"] == nil {
		s.T.Fatalf("per-item validation changed: %s", r.Raw)
	}
	if after := s.ReadyDepth(admin, "orders"); after != before+1 {
		s.T.Fatalf("authorized batch enqueued %v, want 1", after-before)
	}
}

// readIsolation: who may read a task and its result.
func readIsolation(s *suite.Suite, publish, subscribe string) {
	id := s.CreateTask(publish, "orders")
	localID := s.CreateTask(suite.StaticProducer, "orders")
	allowed := map[string]string{
		"binding publish": publish, "binding subscribe": subscribe, "acme admin": s.AdminToken("acme"),
	}
	denied := map[string]string{
		"static producer (local-tenant)": suite.StaticProducer,
		"static worker (local-tenant)":   suite.StaticWorker,
		"platform admin (local-tenant)":  s.AdminToken("local-tenant"),
		"cross-tenant binding":           s.BindingToken("Publish", "other", "orders", "pod-9", nil),
		"same tenant other topic":        s.BindingToken("Publish", "acme", "other-topic", "pod-8", nil),
	}
	for name, token := range allowed {
		s.Expect(s.Call(http.MethodGet, "/v1/codeq/tasks/"+id, token, nil), http.StatusOK, "", name+" GET task")
		s.Expect(s.Call(http.MethodGet, "/v1/codeq/tasks/"+id+"/result", token, nil), http.StatusNotFound, "not_found", name+" GET result")
	}
	missingTask := s.Call(http.MethodGet, "/v1/codeq/tasks/does-not-exist", publish, nil)
	missingResult := s.Call(http.MethodGet, "/v1/codeq/tasks/does-not-exist/result?waitSeconds=5", publish, nil)
	for name, token := range denied {
		got := s.Call(http.MethodGet, "/v1/codeq/tasks/"+id, token, nil)
		if got.Status != http.StatusNotFound || got.Raw != missingTask.Raw {
			s.T.Fatalf("%s GET task: %d %s, want the missing-task response %s", name, got.Status, got.Raw, missingTask.Raw)
		}
		// The answer comes as fast as the one for a task that is not there, so that its
		// time does not tell that the task exists: the server holds nothing. The request
		// names the longest wait, and half of it is a bound that only a request that was
		// held to its end passes.
		start := time.Now()
		got = s.Call(http.MethodGet, "/v1/codeq/tasks/"+id+"/result?waitSeconds="+strconv.Itoa(longestWait), token, nil)
		took := time.Since(start)
		if got.Status != http.StatusNotFound || got.Raw != missingResult.Raw || took > longestWait*time.Second/2 {
			s.T.Fatalf("%s GET result: %d %s after %s, want %s from the first look", name, got.Status, got.Raw, took, missingResult.Raw)
		}
	}
	// Legacy static tokens keep reading their own tenant.
	s.Expect(s.Call(http.MethodGet, "/v1/codeq/tasks/"+localID, suite.StaticProducer, nil), http.StatusOK, "", "static own tenant")
	s.Expect(s.Call(http.MethodGet, "/v1/codeq/tasks/"+localID, suite.StaticWorker, nil), http.StatusOK, "", "static worker own tenant")
	s.Expect(s.Call(http.MethodGet, "/v1/codeq/tasks/"+localID, publish, nil), http.StatusNotFound, "task_not_found", "binding reads local-tenant")
}

func workerOwnership(s *suite.Suite, publish, subscribe string) {
	s.Drain(subscribe)
	id := s.CreateTask(publish, "orders")
	r := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", subscribe, map[string]any{"commands": []string{"other-topic"}})
	s.Expect(r, http.StatusForbidden, "event_type_not_allowed", "claim other command")
	// A binding works for its subject, whatever name its requests carry.
	r = s.CallWith(http.MethodPost, "/v1/codeq/tasks/claim", subscribe, map[string]any{"leaseSeconds": 60}, "X-Worker-Id", "somebody-else")
	s.Expect(r, http.StatusOK, "", "claim")
	owner, _ := r.Body[keyWorkerID].(string)
	if r.Body["id"] != id || r.Body["tenantId"] != "acme" || !strings.HasSuffix(owner, ":pod-1") {
		s.T.Fatalf("claimed unexpected task: %s", r.Raw)
	}
	otherPod := s.BindingToken("Subscribe", "acme", "orders", "pod-2", nil)
	otherTenant := s.BindingToken("Subscribe", "other", "orders", "pod-1", nil)
	for name, token := range map[string]string{"other pod": otherPod, "other tenant": otherTenant} {
		for _, header := range [][]string{nil, {"X-Worker-Id", owner}} {
			for _, action := range []string{"heartbeat", "progress", "abandon", "nack", "defer", "result"} {
				call := leaseRouteCalls(id)[action]
				r = s.CallWith(http.MethodPost, call.path, token, call.body, header...)
				s.Expect(r, http.StatusForbidden, "not_lease_owner", name+" "+action)
			}
			batch := leaseRouteCalls(id)["batch results"]
			r = s.CallWith(http.MethodPost, batch.path, token, batch.body, header...)
			s.Expect(r, http.StatusOK, "", name+" batch results")
			if items, _ := r.Body["results"].([]any); len(items) != 1 || items[0].(map[string]any)["error"] != "not_lease_owner" {
				s.T.Fatalf("%s batch results: %s", name, r.Raw)
			}
			r = s.CallWith(http.MethodPost, "/v1/codeq/tasks/does-not-exist/heartbeat", token, map[string]any{}, header...)
			s.Expect(r, http.StatusForbidden, "not_lease_owner", name+" missing task")
		}
	}
	s.Expect(s.CallWith(http.MethodPost, "/v1/codeq/tasks/"+id+"/heartbeat", subscribe, map[string]any{"extendSeconds": 30}, "X-Worker-Id", "somebody-else"), http.StatusOK, "", "owner heartbeat")
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/abandon", subscribe, nil), http.StatusOK, "", "owner abandon")
	r = s.Claim(subscribe)
	s.Expect(r, http.StatusOK, "", "re-claim")
	if r.Body["id"] != id {
		s.T.Fatalf("re-claim returned %v, want %s", r.Body["id"], id)
	}
	second := s.CreateTask(publish, "orders")
	r = s.Call(http.MethodPost, "/v1/codeq/tasks/batch/results", subscribe, map[string]any{"results": []any{
		map[string]any{"taskId": second, "status": "COMPLETED", "result": suite.OkResult},
		map[string]any{"taskId": id, "status": "COMPLETED", "result": suite.OkResult},
	}})
	s.Expect(r, http.StatusOK, "", "batch results")
	results, _ := r.Body["results"].([]any)
	if len(results) != 2 || results[0].(map[string]any)["error"] != "not_lease_owner" || results[1].(map[string]any)["error"] != nil {
		s.T.Fatalf("batch results not per-item owner checked: %s", r.Raw)
	}
	s.Expect(s.Call(http.MethodGet, "/v1/codeq/tasks/"+id+"/result", publish, nil), http.StatusOK, "", "publisher reads result")
	// The unclaimed task cannot be completed by a binding worker (strict owner).
	r = s.Call(http.MethodPost, "/v1/codeq/tasks/"+second+"/result", subscribe, map[string]any{"status": "COMPLETED", "result": suite.OkResult})
	s.Expect(r, http.StatusForbidden, "not_lease_owner", "unclaimed result")
	r = s.Claim(subscribe)
	s.Expect(r, http.StatusOK, "", "claim second")
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+second+"/defer", subscribe, map[string]any{"delaySeconds": 0}), http.StatusOK, "", "owner defer")
	s.Expect(s.Claim(subscribe), http.StatusOK, "", "claim the deferred task")
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+second+"/nack", subscribe, map[string]any{"delaySeconds": 5}), http.StatusOK, "", "owner nack")
}

func routeAllowList(s *suite.Suite, publish, subscribe string) {
	refused := []struct{ method, path string }{
		{http.MethodGet, "/v1/codeq/admin/queues"},
		{http.MethodGet, "/v1/codeq/admin/queues/orders"},
		{http.MethodPost, "/v1/codeq/admin/tasks/cleanup"},
		{http.MethodGet, "/v1/codeq/admin/callbacks?state=failed"},
		{http.MethodPost, "/v1/codeq/admin/callbacks/x/redeliver"},
		{http.MethodPut, "/v1/codeq/admin/topics/orders"},
		{http.MethodGet, "/v1/codeq/admin/topics/orders"},
		{http.MethodDelete, "/v1/codeq/admin/topics/orders"},
	}
	for _, rc := range refused {
		s.Expect(s.Call(rc.method, rc.path, publish, map[string]any{}), http.StatusForbidden, "route_not_allowed", "publish "+rc.path)
		s.Expect(s.Call(rc.method, rc.path, subscribe, map[string]any{}), http.StatusUnauthorized, "", "subscribe "+rc.path)
	}
	for _, path := range []string{"/v1/codeq/tasks/claim", "/v1/codeq/tasks/claim/batch", "/v1/codeq/tasks/x/heartbeat", "/v1/codeq/tasks/batch/results"} {
		s.Expect(s.Call(http.MethodPost, path, publish, map[string]any{}), http.StatusUnauthorized, "", "publish "+path)
	}
	for _, path := range []string{"/v1/codeq/tasks", "/v1/codeq/tasks/batch"} {
		s.Expect(s.Call(http.MethodPost, path, subscribe, map[string]any{}), http.StatusUnauthorized, "", "subscribe "+path)
	}
	for _, token := range []string{publish, subscribe} {
		if r := s.Call(http.MethodGet, "/v1/codeq/raft/status", token, nil); r.Status != http.StatusOK {
			s.T.Fatalf("raft status refused: %d %s", r.Status, r.Raw)
		}
		if r := s.Call(http.MethodGet, "/v1/codeq/whoami", token, nil); r.Status != http.StatusOK || r.Body["tenantId"] != "acme" {
			s.T.Fatalf("whoami of a binding-scoped token: %d %s", r.Status, r.Raw)
		}
	}
}

func invalidTokens(s *suite.Suite) {
	cases := map[string]struct {
		policy string
		mutate func(map[string]any)
		status int
	}{
		"wildcard event type": {"Subscribe", func(c map[string]any) {
			c["eventTypes"] = []string{"*"}
			c["codeq_binding"].(map[string]any)["topicId"] = "acme.*"
		}, http.StatusForbidden},
		"role claim":  {"Publish", func(c map[string]any) { c["role"] = "ADMIN" }, http.StatusForbidden},
		"admin scope": {"Publish", func(c map[string]any) { c["scope"] = "codeq:publish codeq:admin" }, http.StatusForbidden},
		"subscribe scope": {"Subscribe", func(c map[string]any) {
			c["scope"] = "codeq:abandon codeq:claim codeq:heartbeat codeq:nack codeq:result codeq:subscribe"
		}, http.StatusForbidden},
		"tenant alias":       {"Publish", func(c map[string]any) { c["tenantId"] = "acme" }, http.StatusForbidden},
		"topic mismatch":     {"Publish", func(c map[string]any) { c["codeq_binding"].(map[string]any)["topicId"] = "other.orders" }, http.StatusForbidden},
		"lifetime over 300s": {"Publish", func(c map[string]any) { c["exp"] = c["iat"].(int64) + 400 }, http.StatusForbidden},
		"expired": {"Publish", func(c map[string]any) {
			c["iat"], c["exp"] = time.Now().Unix()-400, time.Now().Unix()-120
		}, http.StatusUnauthorized},
		"publish w/o binding": {"Publish", func(c map[string]any) { delete(c, "codeq_binding") }, http.StatusForbidden},
	}
	for name, tc := range cases {
		token := s.BindingToken(tc.policy, "acme", "orders", "pod-x", tc.mutate)
		path, body := "/v1/codeq/tasks", any(map[string]any{"command": "orders", "payload": 1})
		if tc.policy == "Subscribe" {
			path, body = "/v1/codeq/tasks/claim", map[string]any{}
		}
		code := ""
		if tc.status == http.StatusForbidden {
			code = "binding_scope_denied"
		}
		s.Expect(s.Call(http.MethodPost, path, token, body), tc.status, code, name)
		s.Expect(s.Call(http.MethodGet, "/v1/codeq/admin/queues", token, nil), map[bool]int{true: http.StatusUnauthorized, false: tc.status}[tc.policy == "Subscribe"], "", name+" admin")
	}
}

func legacyUnchanged(s *suite.Suite) {
	s.Expect(s.Call(http.MethodGet, "/v1/codeq/admin/queues", suite.StaticProducer, nil), http.StatusOK, "", "static admin queues")
	s.Expect(s.Call(http.MethodGet, "/v1/codeq/admin/queues", s.AdminToken("local-tenant"), nil), http.StatusOK, "", "platform admin queues")
	id := s.CreateTask(suite.StaticProducer, "legacy-command")
	r := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", suite.StaticWorker, map[string]any{"commands": []string{"legacy-command"}})
	s.Expect(r, http.StatusOK, "", "static worker claim")
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/result", suite.StaticWorker, map[string]any{"status": "COMPLETED", "result": suite.OkResult}), http.StatusOK, "", "static worker result")
	r = s.Call(http.MethodPost, "/v1/codeq/tasks", suite.StaticProducer, map[string]any{"command": "legacy-command", "payload": 1, "webhook": "https://example.com/hook"})
	s.Expect(r, http.StatusAccepted, "", "static producer webhook unchanged")
}

func grpcStreams(s *suite.Suite, publish, subscribe string) {
	// The streams answer at once. Their time only ends a test that hangs: a stream that
	// ran out of it would be refused with another code than the one that is compared.
	ctx, cancel := context.WithTimeout(context.Background(), suite.WakeupTimeout)
	defer cancel()
	workerConn := s.WorkerStreams()
	for name, token := range map[string]string{"subscribe": subscribe, "publish": publish} {
		stream, err := workerv1.NewWorkerStreamClient(workerConn).Stream(ctx)
		if err != nil {
			s.T.Fatalf("worker stream: %v", err)
		}
		_ = stream.Send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: token}}})
		_, err = stream.Recv()
		if status.Code(err) == codes.OK || (name == "subscribe" && status.Code(err) != codes.PermissionDenied) {
			s.T.Fatalf("worker stream accepted %s token: %v", name, err)
		}
	}
	stream, err := workerv1.NewWorkerStreamClient(workerConn).Stream(ctx)
	if err != nil {
		s.T.Fatalf("worker stream: %v", err)
	}
	_ = stream.Send(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: suite.StaticWorker}}})
	if _, err := stream.Recv(); err != nil {
		s.T.Fatalf("static worker stream refused: %v", err)
	}
	pstream, err := producerv1.NewProducerStreamClient(s.ProducerStreams()).Stream(ctx)
	if err != nil {
		s.T.Fatalf("producer stream: %v", err)
	}
	_ = pstream.Send(&producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Hello{Hello: &producerv1.Hello{Token: publish}}})
	if _, err := pstream.Recv(); status.Code(err) != codes.PermissionDenied || !strings.Contains(err.Error(), "route_not_allowed") {
		s.T.Fatalf("producer stream accepted a binding token: %v", err)
	}
}
