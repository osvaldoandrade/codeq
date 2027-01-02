package node

import (
	"net/http"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func TestATaskSurvivesAKillAndAStop(t *testing.T) {
	t.Parallel()
	n := Start(t, func(env map[string]string) {
		env["PERSISTENCE_CONFIG"] = strings.Replace(env["PERSISTENCE_CONFIG"], "}", `,"fsyncOnCommit":true}`, 1)
	})
	var created domain.Task
	if status := n.Call(http.MethodPost, "/tasks", `{"command":"render","payload":{"a":1}}`, &created); status != http.StatusAccepted {
		t.Fatalf("create: %d", status)
	}
	for _, end := range []func(){n.Kill, n.Stop} {
		end()
		if n.Running() {
			t.Fatal("the server still runs")
		}
		n.Start()
		var read domain.Task
		if status := n.Call(http.MethodGet, "/tasks/"+created.ID, "", &read); status != http.StatusOK || read.Status != domain.StatusPending {
			t.Fatalf("read: %d %+v", status, read)
		}
	}
}

func TestAServerThatRefusesItsSettingsEnds(t *testing.T) {
	t.Parallel()
	n := New(t, func(env map[string]string) { env["PERSISTENCE_CONFIG"] = `{"fsync":true}` })
	n.Launch()
	if status := n.Wait(); status == 0 || !strings.Contains(n.Log(), "persistenceConfig.fsync") {
		t.Fatalf("status %d, log:\n%s", status, n.Log())
	}
}
