package server

import (
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/config"
)

// TestArtifactNamesE2E: the name of an inline artifact stays with its result. One
// that does not refuses the result, and nothing of it is stored. The worker keeps
// the task and can send the result again.
func TestArtifactNamesE2E(t *testing.T) {
	const command = "artifact-names"
	stored := t.TempDir()
	s := newBindingSuiteWith(t, func(cfg *config.Config) { cfg.LocalArtifactsDir = stored })
	s.createTask(staticProducerTok, command)
	id := s.claimAll(command, 1)[0]
	submit := func(names ...string) apiResult {
		artifacts := make([]any, len(names))
		for i, name := range names {
			artifacts[i] = map[string]any{"name": name, "contentBase64": "aGVsbG8="}
		}
		return s.call(http.MethodPost, pathTasks+"/"+id+"/result", staticWorkerTok, map[string]any{keyStatus: statusCompleted, keyResult: okResult, "artifacts": artifacts})
	}

	s.expect(submit("log.txt", "../log.txt"), http.StatusBadRequest, "invalid_request", "a result with ../log.txt")
	long := strings.Repeat("a", 256)
	for _, names := range [][]string{{"log.txt", long}, {"log.txt", "logs", "logs/out.txt"}, {"log.txt", strings.Repeat("logs/", 700) + "out.txt"}} {
		s.expect(submit(names...), http.StatusBadRequest, "invalid_request", "a result with a name that no file can have")
	}
	if entries, err := os.ReadDir(stored); err != nil || len(entries) != 0 {
		t.Errorf("the refused results left %v (%v), want nothing", entries, err)
	}
	s.expectTaskStatus(id, "IN_PROGRESS")

	s.expect(submit("/log.txt", "logs/out.txt"), http.StatusOK, "", "a result with logs/out.txt")
	s.expectTaskStatus(id, statusCompleted)
	for _, name := range []string{"log.txt", "logs/out.txt"} {
		if content, err := os.ReadFile(filepath.Join(stored, "results", id, name)); err != nil || string(content) != "hello" {
			t.Errorf("%s has %q (%v), want hello", name, content, err)
		}
	}
}

// TestArtifactsOfABatchE2E: a batch of results keeps the artifacts of each one, the
// linked and the inline ones. A result with a wrong name is refused on its own, and
// its worker can send it again.
func TestArtifactsOfABatchE2E(t *testing.T) {
	const command = "batch-artifacts"
	stored := t.TempDir()
	s := newBindingSuiteWith(t, func(cfg *config.Config) { cfg.LocalArtifactsDir = stored })
	for range 4 {
		s.createTask(staticProducerTok, command)
	}
	ids := s.claimAll(command, 4)
	item := func(id string, names ...string) any {
		artifacts := []any{map[string]any{"name": "report", "url": "https://example.com/report"}}
		for _, name := range names {
			artifacts = append(artifacts, map[string]any{"name": name, "contentBase64": "aGVsbG8="})
		}
		return map[string]any{fwdTaskID: id, keyStatus: statusCompleted, keyResult: okResult, "artifacts": artifacts}
	}
	submit := func(items ...any) []any {
		r := s.call(http.MethodPost, pathTasks+"/batch/results", staticWorkerTok, map[string]any{keyResults: items})
		s.expect(r, http.StatusOK, "", "a batch of results")
		return r.body[keyResults].([]any)
	}

	answers := submit(item(ids[0], "log.txt"), item(ids[1], "../log.txt"), item(ids[2], strings.Repeat("a", 256)), item(ids[3], "logs", "logs/out.txt"))
	for i, id := range ids[1:] {
		if refused := answers[i+1].(map[string]any); refused[keyError] != "invalid_request" || refused["result"] != nil {
			t.Errorf("item %d is answered with %v, want invalid_request", i+1, refused)
		}
		s.expectTaskStatus(id, "IN_PROGRESS")
		submit(item(id, "log.txt"))
	}

	for _, id := range ids {
		r := s.call(http.MethodGet, pathTasks+"/"+id+"/result", staticProducerTok, nil)
		s.expect(r, http.StatusOK, "", "read the result")
		file := filepath.Join(stored, "results", id, "log.txt")
		want := []any{
			map[string]any{"name": "report", "url": "https://example.com/report"},
			map[string]any{"name": "log.txt", "url": "file://" + file},
		}
		if got := r.body["result"].(map[string]any)["artifacts"]; !reflect.DeepEqual(got, want) {
			t.Errorf("the result has the artifacts %v, want %v", got, want)
		}
		if content, err := os.ReadFile(file); err != nil || string(content) != "hello" {
			t.Errorf("%s has %q (%v), want hello", file, content, err)
		}
	}
}
