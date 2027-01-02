package suite

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/internal/testutil/shipped"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
)

// errorRow matches a code and its status in the table of docs/errors.md.
var errorRow = regexp.MustCompile("(?m)^\\| `([a-z_]+)` \\| ([0-9]{3}) \\|")

var errorStatuses = sync.OnceValues(func() (map[string]int, error) {
	document, err := os.ReadFile(shipped.Path("docs", "errors.md"))
	statuses := map[string]int{}
	for _, row := range errorRow.FindAllStringSubmatch(string(document), -1) {
		statuses[row[1]], _ = strconv.Atoi(row[2])
	}
	return statuses, err
})

// ErrorStatus returns the status of a code, as docs/errors.md says, and 0 for a code that is
// not there.
func ErrorStatus(t *testing.T, code string) int {
	t.Helper()
	statuses, err := errorStatuses()
	if err != nil || len(statuses) == 0 {
		t.Fatalf("docs/errors.md has %d codes: %v", len(statuses), err)
	}
	return statuses[code]
}

// StartWith starts a server with the settings of a test. Its node.Token is the one that reads
// its state.
func StartWith(t *testing.T, settings *node.Settings) *node.Node {
	t.Helper()
	n := node.Configured(t, settings)
	n.Start()
	return n
}

// WithDeadlines starts a server whose queues can have an absolute expiry, with room for budget
// identities.
func WithDeadlines(t *testing.T, budget int) *node.Node {
	t.Helper()
	settings := node.Basic(t.TempDir())
	settings.Persist("fsyncOnCommit", true)
	settings.AbsoluteIdentityBudget = budget
	// The producer names cf-logs: an ADMIN role alone never creates a reserved cf- command.
	settings.ProducerAuthConfig = []byte(`{"token":"dev-token","subject":"producer-dev","eventTypes":["cf-logs"],"raw":{"role":"ADMIN","tenantId":"dev-tenant"}}`)
	return StartWith(t, settings)
}

// WithRole starts a server whose one producer has a role.
func WithRole(t *testing.T, role string) *node.Node {
	t.Helper()
	settings := node.Basic(t.TempDir())
	settings.ProducerAuthConfig = []byte(`{"token":"dev-token","subject":"producer-dev","raw":{"role":"` + role + `","tenantId":"dev-tenant"}}`)
	return StartWith(t, settings)
}

// gatherTimeout is how long a node may take to get every shard. It asks for them some seconds
// after an election, and again when one is refused.
const gatherTimeout = 30 * time.Second

// WaitTogether waits until a node leads every shard and all nodes know it.
func (c *Trio) WaitTogether(node int) {
	c.T.Helper()
	if got := c.WaitLeaderOfAll(gatherTimeout); got != node {
		c.T.Fatalf("%s leads every shard, want %s", c.Nodes[got].ID, c.Nodes[node].ID)
	}
}

// ClaimAttempts reads codeq_claim_attempts_total over all outcomes.
func (s *Server) ClaimAttempts(t *testing.T) float64 {
	t.Helper()
	return s.Total("codeq_claim_attempts_total")
}

// Total sums a counter of the server over all its series.
func (s *Server) Total(name string) float64 { return s.Node.Metrics(name).Total(name, nil) }

// WritableLeader waits until a running node leads and accepts writes, and returns it.
func (c *Cluster) WritableLeader() *Member {
	c.T.Helper()
	var leader *Member
	wait.Until(c.T, electionTimeout, "a leader that accepts writes", func() bool {
		for _, n := range c.Nodes {
			if n.Running() && n.Leads(0) {
				leader = n
				return n.Call(http.MethodPost, "/tasks", `{"command":"GENERATE_MASTER","payload":{"n":1}}`, nil) == http.StatusAccepted
			}
		}
		return false
	})
	return leader
}

// ClaimAttempts reads codeq_claim_attempts_total over all outcomes and all running nodes.
func (c *Trio) ClaimAttempts(t *testing.T) (attempts float64) {
	t.Helper()
	for i, n := range c.Nodes {
		if c.Running(i) {
			attempts += n.Metrics("codeq_claim_attempts_total").Total("codeq_claim_attempts_total", nil)
		}
	}
	return attempts
}

// WaitForIdleClaims is the same for the claims of a Trio.
func (c *Trio) WaitForIdleClaims(t *testing.T, before float64, n int) {
	t.Helper()
	wait.Until(t, WakeupTimeout, "the claims to wait", func() bool { return c.ClaimAttempts(t)-before >= float64(2*n) })
}

// Reboot stops the server of a Suite and starts it over the same store.
func (s *Suite) Reboot() {
	s.T.Helper()
	s.Node.Halt()
	s.Node.Start()
}

// BeginStop tells the server to stop, and returns once it says so. A worker that has a task on
// its stream keeps it from ending until the test does.
func (s *Suite) BeginStop(ctx context.Context) {
	s.T.Helper()
	const command = "kept-until-the-end"
	id, worker := s.CreateTask(StaticProducer, command), s.WorkerV1(ctx, StaticWorker)
	ready := &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{Commands: []string{command}}}}
	if task := AnswerTo(s.T, worker, ready).GetTask().GetTask(); task.GetId() != id {
		s.T.Fatalf("the worker got %v, want the task %s", task, id)
	}
	s.Node.Send(syscall.SIGTERM)
	wait.Until(s.T, WakeupTimeout, "the server to say that it stops", func() bool { return !s.Node.Ready() })
}

// ShardDir returns the directory in which a server with several shards keeps one of them. What
// it is called, but for the number at the end, and what is in it is for the server to say.
func ShardDir(t *testing.T, path string, shard int) string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(path, "*"+strconv.Itoa(shard)))
	if err != nil || len(found) != 1 {
		t.Fatalf("which of %q in %s has shard %d? (%v)", found, path, shard, err)
	}
	return found[0]
}
