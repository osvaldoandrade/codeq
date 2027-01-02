package tasks

import (
	"net/http"
	"reflect"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/suite"
)

// TestArtifactsE2E: a result names its files by their URLs, alone and in a batch, and
// the server returns them as they came.
func TestArtifactsE2E(t *testing.T) {
	t.Parallel()
	const command = "artifacts"
	s := suite.New(t)
	for range 2 {
		s.CreateTask(suite.StaticProducer, command)
	}
	ids := s.ClaimAll(command, 2)
	linked := []any{
		map[string]any{"name": "report", "url": "https://files.example/report"},
		map[string]any{"name": "logs/out.txt", "url": "https://files.example/logs/out.txt"},
	}
	result := func() map[string]any {
		return map[string]any{"status": "COMPLETED", "result": suite.OkResult, "artifacts": linked}
	}
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+ids[0]+"/result", suite.StaticWorker, result()), http.StatusOK, "", "a result with links")
	item := result()
	item["taskId"] = ids[1]
	r := s.Call(http.MethodPost, "/v1/codeq/tasks/batch/results", suite.StaticWorker, map[string]any{"results": []any{item}})
	s.Expect(r, http.StatusOK, "", "a batch of results")
	if answer := r.Body["results"].([]any)[0].(map[string]any); answer["error"] != nil {
		t.Errorf("the item of the batch is answered with %v, want it taken", answer)
	}

	for _, id := range ids {
		r := s.Call(http.MethodGet, "/v1/codeq/tasks/"+id+"/result", suite.StaticProducer, nil)
		s.Expect(r, http.StatusOK, "", "read the result")
		if got := r.Body["result"].(map[string]any)["artifacts"]; !reflect.DeepEqual(got, linked) {
			t.Errorf("the result has the artifacts %v, want %v", got, linked)
		}
	}
}
