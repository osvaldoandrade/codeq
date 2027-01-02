package suite

import (
	"io"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// LimitedPolicy is a complete policy with the given limits.
func LimitedPolicy(limits map[string]any) map[string]any {
	policy := map[string]any{fieldTiers: []int{0}, fieldMaxAttempts: 5, fieldDeadLetters: "limited-dlq"}
	maps.Copy(policy, limits)
	return policy
}

// PathTopic is where an administrator has a topic.
func PathTopic(name string) string { return "/v1/codeq/admin/topics/" + name }

// QueuePath is where an administrator has a queue.
func QueuePath(command string) string { return "/v1/codeq/admin/queues/" + command }

// LimitQueue stores a policy for a queue.
func (s *Server) LimitQueue(t *testing.T, command string, limits map[string]any) {
	t.Helper()
	if r := s.Call(t, http.MethodPut, PathTopic(command), LimitedPolicy(limits)); r.Status != http.StatusCreated && r.Status != http.StatusOK {
		t.Fatalf("policy of %s: status %d, %s", command, r.Status, r.Raw)
	}
}

// Fill creates n tasks of a queue and returns their IDs in order.
func (s *Server) Fill(t *testing.T, command string, n int) []string {
	t.Helper()
	ids := make([]string, n)
	for i := range ids {
		ids[i] = s.Create(t, map[string]any{fieldCommand: command})
	}
	return ids
}

// Take claims one task at once, or returns "" when there is none.
func (s *Server) Take(t *testing.T, commands ...string) string {
	t.Helper()
	status, id := s.Post(t, "/v1/codeq/tasks/claim", map[string]any{fieldCommands: commands, fieldLease: 60})
	if status != http.StatusOK && status != http.StatusNoContent {
		t.Fatalf("claim of %v: status %d", commands, status)
	}
	return id
}

// TakeAll claims until there is nothing left to claim.
func (s *Server) TakeAll(t *testing.T, commands ...string) []string {
	t.Helper()
	var ids []string
	for id := s.Take(t, commands...); id != ""; id = s.Take(t, commands...) {
		ids = append(ids, id)
	}
	return ids
}

// Settle ends the delivery of a task: result, nack, defer or abandon. The server has to
// grant the delay that the test asks for, or the task comes back while the test counts on
// it being away. A task that is cancelled does not come back, and gets no delay.
func (s *Server) Settle(t *testing.T, id, how string, body map[string]any) {
	t.Helper()
	r := s.Call(t, http.MethodPost, "/v1/codeq/tasks/"+id+"/"+how, body)
	if r.Status != http.StatusOK {
		t.Fatalf("%s of %s: status %d, %s", how, id, r.Status, r.Raw)
	}
	if delay, asked := body["delaySeconds"].(int); asked && r.Body[fieldStatus] != "cancelled" && r.Body["delaySeconds"] != float64(delay) {
		t.Fatalf("%s of %s: %s, want a delay of %d seconds", how, id, r.Raw, delay)
	}
}

// Complete submits a result for a task.
func (s *Server) Complete(t *testing.T, id string) {
	t.Helper()
	s.Settle(t, id, fieldResult, map[string]any{fieldStatus: completed, fieldResult: OkResult})
}

// ExpectStats checks some of the statistics of a queue. A nil value stands for
// a field that is left out.
func (s *Server) ExpectStats(t *testing.T, command string, want map[string]any) {
	t.Helper()
	r := s.Call(t, http.MethodGet, QueuePath(command), nil)
	if r.Status != http.StatusOK {
		t.Fatalf("statistics of %s: status %d, %s", command, r.Status, r.Raw)
	}
	for field, value := range want {
		if n, isInt := value.(int); isInt {
			value = float64(n)
		}
		if r.Body[field] != value {
			t.Fatalf("statistics of %s: %s is %v, want %v (all: %s)", command, field, r.Body[field], value, r.Raw)
		}
	}
}

// RequireDelivered waits for a claim that something has just woken.
func RequireDelivered(t *testing.T, got <-chan Delivery, ids ...string) string {
	t.Helper()
	select {
	case d := <-got:
		for _, id := range ids {
			if d.Status == http.StatusOK && d.ID == id {
				return d.ID
			}
		}
		t.Fatalf("the claim got status %d, task %q; want one of %v", d.Status, d.ID, ids)
	case <-time.After(WakeupFallback / 2): // sooner than the claim looks again on its own
		t.Fatal("the claim still waits")
	}
	return ""
}

// WaitFormed waits until every node holds the record of the cluster.
func (c *Trio) WaitFormed() {
	c.T.Helper()
	wait.Until(c.T, 20*time.Second, "every node to hold the record of the cluster", func() bool {
		for _, n := range c.Nodes {
			if !n.Report().Formed {
				return false
			}
		}
		return true
	})
}

// Take claims one task of a queue on a node, or returns "" when there is none.
func (c *Trio) Take(node int, commands ...string) string {
	c.T.Helper()
	r := c.Call(node, http.MethodPost, "/v1/codeq/tasks/claim", "dev-token", map[string]any{fieldCommands: commands, fieldLease: 60}, nil)
	if r.Status != http.StatusOK && r.Status != http.StatusNoContent {
		c.T.Fatalf("claim of %v on %s: status %d %s", commands, c.Nodes[node].ID, r.Status, r.Raw)
	}
	id, _ := r.Body["id"].(string)
	return id
}

// Complete submits a result for a task, through one node.
func (c *Trio) Complete(node int, id string) {
	c.T.Helper()
	r := c.Call(node, http.MethodPost, "/v1/codeq/tasks/"+id+"/result", "dev-token", map[string]any{fieldStatus: completed, fieldResult: OkResult}, nil)
	c.Expect(r, http.StatusOK, "", "result of "+id)
}

// Metric returns the value of one series of GET /metrics, or zero when the
// server has not reported it yet.
func (s *Server) Metric(t *testing.T, series string) float64 {
	t.Helper()
	resp, err := s.Client.Get(s.URL + "/metrics")
	if err != nil {
		t.Fatalf("metrics: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	text, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("metrics: %v", err)
	}
	for line := range strings.Lines(string(text)) {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), series+" "); ok {
			n, err := strconv.ParseFloat(value, 64)
			if err != nil {
				t.Fatalf("metric %s: %v", line, err)
			}
			return n
		}
	}
	return 0
}
