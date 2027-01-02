package leader

import (
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// awaitReport polls /readyz until a node gives an answer. The leader asks for a node
// that was away less and less often, so it can take a while. The node knows its leader
// all that time. If it is not to be ready, it must not say so at any time.
func awaitReport(n *suite.Voter, t *testing.T, status int, body func() string) {
	t.Helper()
	var gotStatus int
	var want, got string
	if !wait.Poll(30*time.Second, func() bool {
		want = body()
		gotStatus, got = suite.HealthGet(t, n.URL(), "/readyz")
		if gotStatus == http.StatusOK && status != http.StatusOK {
			t.Fatalf("%s is ready, and nothing has said yet that it lacks nothing", n.ID)
		}
		return gotStatus == status && got == want
	}) {
		t.Fatalf("GET /readyz on %s = %d %s, want %d %s", n.ID, gotStatus, got, status, want)
	}
}

func ready() string {
	return "{\"status\":\"ok\",\"checks\":[{\"name\":\"storage\",\"status\":\"ok\"},{\"name\":\"membership\",\"status\":\"ok\"},{\"name\":\"raft\",\"status\":\"ok\"},{\"name\":\"replication\",\"status\":\"ok\"}]}"
}

// lengthen writes entries to the log of the cluster: each create is one.
func lengthen(n *suite.Voter, t *testing.T, entries int) {
	t.Helper()
	var left atomic.Int64
	left.Store(int64(entries))
	var creators sync.WaitGroup
	for range 24 {
		creators.Go(func() {
			for left.Add(-1) >= 0 {
				status, body := suite.DoJSON(t, t.Context(), http.MethodPost, n.URL()+"/v1/codeq/tasks", "dev-token", map[string]any{"command": "LONGER", "payload": 1}, nil)
				if status != http.StatusAccepted {
					t.Errorf("create: %d %s", status, body)
					return
				}
			}
		})
	}
	creators.Wait()
}

// A cluster whose nodes all start at once does not wait for itself, however much
// they have to apply.
func TestAClusterThatStartsAtOnceBecomesReady(t *testing.T) {
	node.Parallel(t)
	s := startNewLeaderSuite(t)
	leader, _ := s.leader(t)
	lengthen(leader, t, 1000+200)
	stopped := s.nodes
	for _, n := range stopped {
		if err := n.Shutdown(); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range stopped {
		s.nodes = append(s.nodes, s.start(t, n.ID))
	}
	for _, n := range s.nodes[len(stopped):] {
		awaitReport(n, t, http.StatusOK, ready)
	}
}
