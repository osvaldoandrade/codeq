package tasks

import (
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/suite"
)

const progressCommand = "progress-export"

// TestTaskProgressE2E drives worker progress through the production router:
// the lease holder writes it, readers of the task see it, it survives a
// nack and re-claim, and every refusal maps to its documented status.
func TestTaskProgressE2E(t *testing.T) {
	t.Parallel()
	s := suite.New(t)
	t.Run("static worker", func(t *testing.T) { s.T = t; progressLifecycle(s) })
	t.Run("binding worker", func(t *testing.T) { s.T = t; progressBindingOwnership(s) })
}

func postProgress(s *suite.Suite, id, token string, body any) suite.ApiResult {
	s.T.Helper()
	return s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/progress", token, body)
}

func expectProgress(s *suite.Suite, id, token string, want any, label string) {
	s.T.Helper()
	r := s.Call(http.MethodGet, "/v1/codeq/tasks/"+id, token, nil)
	s.Expect(r, http.StatusOK, "", label)
	if !reflect.DeepEqual(r.Body["progress"], want) {
		s.T.Fatalf("%s: progress %v, want %v (body %s)", label, r.Body["progress"], want, r.Raw)
	}
}

func claimProgressTask(s *suite.Suite) string {
	s.T.Helper()
	r := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", suite.StaticWorker, map[string]any{"commands": []string{progressCommand}})
	s.Expect(r, http.StatusOK, "", "static worker claim")
	id, _ := r.Body["id"].(string)
	return id
}

func progressLifecycle(s *suite.Suite) {
	id := s.CreateTask(suite.StaticProducer, progressCommand)
	expectProgress(s, id, suite.StaticProducer, nil, "no progress before the first report")
	if got := claimProgressTask(s); got != id {
		s.T.Fatalf("claimed %s, want %s", got, id)
	}
	report := map[string]any{"processed": float64(250), "total": float64(1000)}
	s.Expect(postProgress(s, id, suite.StaticWorker, map[string]any{"progress": report}), http.StatusOK, "", "owner progress")
	expectProgress(s, id, suite.StaticProducer, report, "producer reads progress")
	expectProgress(s, id, suite.StaticWorker, report, "worker reads progress")

	s.Expect(postProgress(s, id, suite.StaticWorker, map[string]any{"progress": 1, "extra": true}), http.StatusBadRequest, "", "unknown field")
	s.Expect(postProgress(s, id, suite.StaticWorker, map[string]any{}), http.StatusBadRequest, "invalid_request", "missing progress")
	tooLarge := map[string]any{"progress": strings.Repeat("x", 64<<10)}
	s.Expect(postProgress(s, id, suite.StaticWorker, tooLarge), http.StatusRequestEntityTooLarge, "payload_too_large", "oversized progress")
	s.Expect(postProgress(s, "does-not-exist", suite.StaticWorker, map[string]any{"progress": 1}), http.StatusNotFound, "task_not_found", "unknown task")
	expectProgress(s, id, suite.StaticProducer, report, "refused reports leave progress unchanged")

	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/nack", suite.StaticWorker, map[string]any{"delaySeconds": 0}), http.StatusOK, "", "nack")
	expectProgress(s, id, suite.StaticProducer, report, "progress kept after nack")
	s.Expect(postProgress(s, id, suite.StaticWorker, map[string]any{"progress": 1}), http.StatusConflict, "task_not_in_progress", "progress on a requeued task")
	if got := claimProgressTask(s); got != id {
		s.T.Fatalf("re-claimed %s, want %s", got, id)
	}
	expectProgress(s, id, suite.StaticWorker, report, "progress visible after re-claim")
	s.Expect(postProgress(s, id, suite.StaticWorker, map[string]any{"progress": "done"}), http.StatusOK, "", "progress after re-claim")
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+id+"/result", suite.StaticWorker, map[string]any{"status": "COMPLETED", "result": suite.OkResult}), http.StatusOK, "", "result")
	s.Expect(postProgress(s, id, suite.StaticWorker, map[string]any{"progress": 2}), http.StatusConflict, "task_not_in_progress", "progress after completion")
	expectProgress(s, id, suite.StaticProducer, "done", "progress kept after completion")
}

func progressBindingOwnership(s *suite.Suite) {
	publish := s.BindingToken("Publish", "acme", "orders", "pod-1", nil)
	subscribe := s.BindingToken("Subscribe", "acme", "orders", "pod-1", nil)
	otherPod := s.BindingToken("Subscribe", "acme", "orders", "pod-2", nil)
	s.Drain(subscribe)
	id := s.CreateTask(publish, "orders")
	s.Expect(s.Claim(subscribe), http.StatusOK, "", "binding claim")
	body := map[string]any{"progress": map[string]any{"pct": float64(10)}}
	s.Expect(postProgress(s, id, otherPod, body), http.StatusForbidden, "not_lease_owner", "other pod")
	s.Expect(postProgress(s, id, publish, body), http.StatusUnauthorized, "", "publish token")
	s.Expect(postProgress(s, id, subscribe, body), http.StatusOK, "", "binding owner")
	expectProgress(s, id, publish, body["progress"], "publisher reads progress")
}
