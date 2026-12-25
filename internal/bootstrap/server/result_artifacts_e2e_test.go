package server

import (
	"net/http"
	"os"
	"path/filepath"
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
	if entries, err := os.ReadDir(stored); err != nil || len(entries) != 0 {
		t.Errorf("the refused result left %v (%v), want nothing", entries, err)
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
