package dispatch

import (
	"net/http"
	"reflect"
	"slices"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/suite"
)

// TestQueuesNamedLikeAStateSurviveARestartE2E: a server that starts over a
// store finds the tasks of a tenant called "pending", under commands that are
// called like a state too, lists their queues and hands the tasks out.
func TestQueuesNamedLikeAStateSurviveARestartE2E(t *testing.T) {
	t.Parallel()
	const tenant = "pending"
	commands := []string{"render", "pending", "delayed", "inprog", "dlq"}
	want := map[string]string{}
	s := suite.New(t)
	for _, command := range commands {
		task := s.Call(http.MethodPost, "/v1/codeq/tasks", s.ProducerToken(tenant), map[string]any{"command": command, "payload": map[string]any{"from": "before the restart"}, "priority": 2, "maxAttempts": 3})
		s.Expect(task, http.StatusAccepted, "", "create of "+command)
		want[command], _ = task.Body["id"].(string)
	}
	s.Reboot()

	names := []string{}
	for _, q := range s.QueueList(s.AdminToken(tenant), "", 500) {
		command, _ := q["command"].(string)
		names = append(names, command)
		if ready := []any{map[string]any{"priority": 2.0, "count": 1.0}}; !reflect.DeepEqual(q["readyByPriority"], ready) {
			t.Errorf("the queue %q has %v ready, want %v", command, q["readyByPriority"], ready)
		}
	}
	if want := slices.Sorted(slices.Values(commands)); !slices.Equal(names, want) {
		t.Errorf("the list has the queues %q, want %q", names, want)
	}
	worker := s.WorkerToken(tenant, "worker-1")
	for _, command := range commands {
		claimed := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", worker, map[string]any{"commands": []string{command}})
		s.Expect(claimed, http.StatusOK, "", "claim of "+command)
		if claimed.Body["id"] != want[command] {
			t.Errorf("claim of %q: %s, want the task %s", command, claimed.Raw, want[command])
		}
	}
	// Another tenant sees none of it.
	other := s.Call(http.MethodGet, "/v1/codeq/admin/queues", s.AdminToken("daily"), nil)
	s.Expect(other, http.StatusOK, "", "queue list of another tenant")
	if other.Raw != "{\"queues\":[]}" {
		t.Errorf("another tenant sees %s", other.Raw)
	}
}
