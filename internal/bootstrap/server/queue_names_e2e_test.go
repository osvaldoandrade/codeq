package server

import (
	"context"
	"net/http"
	"testing"
	"time"

	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// TestQueuesNamedLikeAStateSurviveARestartE2E: a server that starts over a
// store finds the tasks of a tenant called "pending", under new and old
// commands of every name, lists their queues and hands the tasks out.
func TestQueuesNamedLikeAStateSurviveARestartE2E(t *testing.T) {
	const tenant = "pending"
	commands := []string{"render", "pending", "delayed", "reports/daily", "jobs/pending", "jobs/pending/dlq", "jobs/dlq/x"}
	want := map[string]string{}
	s := newBindingSuiteWith(t, func(cfg *config.Config) {
		suiteData(t, cfg, func(_ *pebblestore.DB, tasks *pebblestore.TaskRepository) {
			for _, command := range commands {
				task, err := tasks.Enqueue(context.Background(), domain.Command(command), `{"from":"before the restart"}`, 2, "", 3, "", "", "", time.Time{}, tenant)
				if err != nil {
					t.Fatal(err)
				}
				want[command] = task.ID
			}
		})
	})

	queues := s.call(http.MethodGet, pathAdminQueues, s.adminToken(tenant), nil)
	s.expect(queues, http.StatusOK, "", "queue list")
	for _, command := range commands {
		if n := queues.body["codeq:q:"+command+":"+tenant+":pending:2"]; n != float64(1) {
			t.Errorf("the list counts %v ready tasks of %q, want 1: %s", n, command, queues.raw)
		}
	}
	if len(queues.body) != len(commands) {
		t.Errorf("the list has %d queues, want %d: %s", len(queues.body), len(commands), queues.raw)
	}
	worker := s.workerToken(tenant, "worker-1")
	for _, command := range commands {
		claimed := s.call(http.MethodPost, pathClaim, worker, map[string]any{keyCommands: []string{command}})
		s.expect(claimed, http.StatusOK, "", "claim of "+command)
		if claimed.body[keyID] != want[command] {
			t.Errorf("claim of %q: %s, want the task %s", command, claimed.raw, want[command])
		}
	}
	// Another tenant sees none of it.
	other := s.call(http.MethodGet, pathAdminQueues, s.adminToken("daily"), nil)
	s.expect(other, http.StatusOK, "", "queue list of another tenant")
	if len(other.body) != 0 {
		t.Errorf("another tenant sees %s", other.raw)
	}
}
