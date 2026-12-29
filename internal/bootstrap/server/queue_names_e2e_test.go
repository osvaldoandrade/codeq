package server

import (
	"context"
	"net/http"
	"reflect"
	"slices"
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

	names := []string{}
	for _, q := range s.queueList(s.adminToken(tenant), "", 500) {
		command, _ := q[keyCommand].(string)
		names = append(names, command)
		if ready := []any{map[string]any{"priority": 2.0, "count": 1.0}}; !reflect.DeepEqual(q["readyByPriority"], ready) {
			t.Errorf("the queue %q has %v ready, want %v", command, q["readyByPriority"], ready)
		}
	}
	if want := slices.Sorted(slices.Values(commands)); !slices.Equal(names, want) {
		t.Errorf("the list has the queues %q, want %q", names, want)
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
	if other.raw != noQueues {
		t.Errorf("another tenant sees %s", other.raw)
	}
}
