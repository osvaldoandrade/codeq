package server

import (
	"net/http"
	"reflect"
	"strings"
	"testing"
)

// TestArtifactsE2E: a result names its files by their URLs, alone and in a batch, and
// the server returns them as they came. A file:// one is what a release before v1.0.0
// has stored, and it stays readable.
//
// The content of a file refuses the result, with a message that names the entry and
// says what to do. The worker keeps the task then and can send the result again, and
// in a batch the other results are taken.
func TestArtifactsE2E(t *testing.T) {
	const command = "artifacts"
	s := newBindingSuite(t)
	s.checked.Allow("contentBase64", "contentType") // fields of the releases before v1.0.0
	for range 3 {
		s.createTask(staticProducerTok, command)
	}
	ids := s.claimAll(command, 3)
	linked := []any{
		map[string]any{"name": "report", "url": "https://files.example/report"},
		map[string]any{"name": "logs/out.txt", "url": "file:///var/lib/codeq/artifacts/results/1/logs/out.txt"},
	}
	inline := append([]any{linked[0]}, map[string]any{"name": "log.txt", "contentBase64": "aGVsbG8=", "contentType": "text/plain"})
	both := []any{map[string]any{"name": "log.txt", "url": "https://files.example/log.txt", "contentBase64": "aGVsbG8="}}
	result := func(artifacts []any) map[string]any {
		return map[string]any{keyStatus: statusCompleted, keyResult: okResult, "artifacts": artifacts}
	}
	item := func(id string, artifacts []any) map[string]any {
		body := result(artifacts)
		body[fwdTaskID] = id
		return body
	}
	submit := func(id string, artifacts []any) apiResult {
		return s.call(http.MethodPost, pathTasks+"/"+id+"/result", staticWorkerTok, result(artifacts))
	}
	requireHelp := func(message any, what string) {
		t.Helper()
		text, _ := message.(string)
		for _, part := range []string{`"log.txt"`, "contentBase64", "v1.0.0", "url"} {
			if !strings.Contains(text, part) {
				t.Errorf("%s: the message %q does not mention %s", what, text, part)
			}
		}
	}

	for what, artifacts := range map[string][]any{"a content": inline, "a content next to a url": both} {
		r := submit(ids[0], artifacts)
		s.expect(r, http.StatusBadRequest, "invalid_request", "a result with "+what)
		requireHelp(r.body["message"], what)
	}
	r := s.call(http.MethodPost, pathResults, staticWorkerTok, map[string]any{keyResults: []any{item(ids[0], inline), item(ids[1], linked), item(ids[2], both)}})
	s.expect(r, http.StatusOK, "", "a batch of results")
	answers := r.body[keyResults].([]any)
	for _, i := range []int{0, 2} {
		refused := answers[i].(map[string]any)
		if refused[keyError] != "invalid_request" || refused[keyResult] != nil {
			t.Errorf("item %d is answered with %v, want invalid_request", i, refused)
		}
		requireHelp(refused["message"], "an item of a batch")
		s.expectTaskStatus(ids[i], statusInProgress)
		s.expect(submit(ids[i], linked), http.StatusOK, "", "the result with links")
	}

	for _, id := range ids {
		r := s.call(http.MethodGet, pathTasks+"/"+id+"/result", staticProducerTok, nil)
		s.expect(r, http.StatusOK, "", "read the result")
		if got := r.body[keyResult].(map[string]any)["artifacts"]; !reflect.DeepEqual(got, linked) {
			t.Errorf("the result has the artifacts %v, want %v", got, linked)
		}
	}
}
