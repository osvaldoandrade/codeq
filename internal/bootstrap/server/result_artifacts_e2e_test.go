package server

import (
	"net/http"
	"reflect"
	"testing"
)

// TestArtifactsE2E: a result names its files by their URLs, alone and in a batch, and
// the server returns them as they came.
func TestArtifactsE2E(t *testing.T) {
	const command = "artifacts"
	s := newBindingSuite(t)
	for range 2 {
		s.createTask(staticProducerTok, command)
	}
	ids := s.claimAll(command, 2)
	linked := []any{
		map[string]any{"name": "report", "url": "https://files.example/report"},
		map[string]any{"name": "logs/out.txt", "url": "https://files.example/logs/out.txt"},
	}
	result := func() map[string]any {
		return map[string]any{keyStatus: statusCompleted, keyResult: okResult, "artifacts": linked}
	}
	s.expect(s.call(http.MethodPost, pathTasks+"/"+ids[0]+"/result", staticWorkerTok, result()), http.StatusOK, "", "a result with links")
	item := result()
	item[fwdTaskID] = ids[1]
	r := s.call(http.MethodPost, pathResults, staticWorkerTok, map[string]any{keyResults: []any{item}})
	s.expect(r, http.StatusOK, "", "a batch of results")
	if answer := r.body[keyResults].([]any)[0].(map[string]any); answer[keyError] != nil {
		t.Errorf("the item of the batch is answered with %v, want it taken", answer)
	}

	for _, id := range ids {
		r := s.call(http.MethodGet, pathTasks+"/"+id+"/result", staticProducerTok, nil)
		s.expect(r, http.StatusOK, "", "read the result")
		if got := r.body[keyResult].(map[string]any)["artifacts"]; !reflect.DeepEqual(got, linked) {
			t.Errorf("the result has the artifacts %v, want %v", got, linked)
		}
	}
}
