package schedules

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

const (
	scheduleCommand  = "SCHEDULED_SYNC"
	scheduleEndpoint = "/v1/codeq/admin/schedules/every-second"
	// The witness is the schedule that shows how far the loop of the scheduler has come.
	witnessCommand  = "SCHEDULED_WITNESS"
	witnessEndpoint = "/v1/codeq/admin/schedules/witness"
)

type scheduleView struct {
	Version    int64     `json:"version"`
	NextRunAt  time.Time `json:"nextRunAt"`
	LastTaskID string    `json:"lastTaskId"`
}

func readyTasks(t *testing.T, url string) int {
	t.Helper()
	return readyOf(t, url, scheduleCommand)
}

// readyOf returns how many tasks of a command wait for a worker.
func readyOf(t *testing.T, url, command string) int {
	t.Helper()
	var stats struct{ Ready int }
	status, raw := suite.DoJSON(t, context.Background(), http.MethodGet, url+"/v1/codeq/admin/queues/"+command, "dev-token", nil, &stats)
	if status != http.StatusOK {
		t.Fatalf("queue stats: %d %s", status, raw)
	}
	return stats.Ready
}

func waitReady(t *testing.T, url string, atLeast int, timeout time.Duration) int {
	t.Helper()
	return waitReadyOf(t, url, scheduleCommand, atLeast, timeout)
}

// waitReadyOf waits until so many tasks of a command wait for a worker, and returns how
// many there are then.
func waitReadyOf(t *testing.T, url, command string, atLeast int, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if n := readyOf(t, url, command); n >= atLeast {
			return n
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("fewer than %d tasks of %s after %s (have %d)", atLeast, command, timeout, readyOf(t, url, command))
	return 0
}

func TestSchedulesFireOverHTTP(t *testing.T) {
	t.Parallel()
	srv := suite.StartWith(t, node.Basic(t.TempDir()+"/pebble"))
	ctx := context.Background()
	spec := map[string]any{"cron": "@every 1s", "command": scheduleCommand, "payload": map[string]bool{"full": true}}

	var created scheduleView
	if status, raw := suite.DoJSON(t, ctx, http.MethodPut, srv.URL()+scheduleEndpoint, "dev-token", spec, &created); status != http.StatusCreated || created.Version != 1 {
		t.Fatalf("create: %d %s", status, raw)
	}
	if status, _ := suite.DoJSON(t, ctx, http.MethodPut, srv.URL()+scheduleEndpoint, "dev-token", spec, nil); status != http.StatusOK {
		t.Fatalf("identical replay: status %d, want 200", status)
	}
	bad := map[string]any{"cron": "61 * * * *", "command": scheduleCommand}
	if status, _ := suite.DoJSON(t, ctx, http.MethodPut, srv.URL()+scheduleEndpoint, "dev-token", bad, nil); status != http.StatusUnprocessableEntity {
		t.Fatalf("invalid cron: status %d, want 422", status)
	}

	waitReady(t, srv.URL(), 2, 10*time.Second)
	var got scheduleView
	if status, raw := suite.DoJSON(t, ctx, http.MethodGet, srv.URL()+scheduleEndpoint, "dev-token", nil, &got); status != http.StatusOK || got.LastTaskID == "" {
		t.Fatalf("get after firing: %d %s", status, raw)
	}
	var list struct {
		Schedules []scheduleView `json:"schedules"`
	}
	if status, raw := suite.DoJSON(t, ctx, http.MethodGet, srv.URL()+"/v1/codeq/admin/schedules", "dev-token", nil, &list); status != http.StatusOK || len(list.Schedules) != 1 {
		t.Fatalf("list: %d %s", status, raw)
	}

	if status, _ := suite.DoJSON(t, ctx, http.MethodDelete, srv.URL()+scheduleEndpoint, "dev-token", nil, nil); status != http.StatusNoContent {
		t.Fatalf("delete: status %d", status)
	}

	// A deleted schedule fires no more, and a second schedule tells when that can be
	// seen. The scheduler goes through its schedules in rounds, one round after the
	// other, and a round gives a schedule one task. A round that began before the delete
	// may still fire the deleted schedule once. The witness is stored after the delete,
	// so the round that fires it first found the deleted schedule gone, and every round
	// before that one is over: what the deleted schedule has now is all that it gets.
	witness := map[string]any{"cron": "@every 1s", "command": witnessCommand}
	if status, raw := suite.DoJSON(t, ctx, http.MethodPut, srv.URL()+witnessEndpoint, "dev-token", witness, nil); status != http.StatusCreated {
		t.Fatalf("create the witness: %d %s", status, raw)
	}
	waitReadyOf(t, srv.URL(), witnessCommand, 1, suite.WakeupTimeout)
	stopped := readyTasks(t, srv.URL())
	// Three tasks of the witness later, one whole round has begun and ended since the
	// count was read: the first of them can be of a round that had begun by then, and
	// the third shows that the round of the second is over. A schedule that still fired
	// would have its task of that round.
	seen := readyOf(t, srv.URL(), witnessCommand)
	waitReadyOf(t, srv.URL(), witnessCommand, seen+3, suite.WakeupTimeout)
	if after := readyTasks(t, srv.URL()); after != stopped {
		t.Fatalf("a deleted schedule kept firing: %d → %d tasks", stopped, after)
	}
}

func TestSchedulesRequireAdmin(t *testing.T) {
	t.Parallel()
	cfg := node.Basic(t.TempDir() + "/pebble")
	cfg.ProducerAuthConfig = json.RawMessage(`{"token":"dev-token","subject":"producer-dev","raw":{"role":"USER","tenantId":"dev-tenant"}}`)
	srv := suite.StartWith(t, cfg)
	status, _ := suite.DoJSON(t, context.Background(), http.MethodPut, srv.URL()+scheduleEndpoint, "dev-token", map[string]any{"cron": "@hourly", "command": scheduleCommand}, nil)
	if status != http.StatusUnauthorized && status != http.StatusForbidden {
		t.Fatalf("non-admin PUT: status %d, want 401 or 403", status)
	}
}

// TestRaftSchedulesSurviveLeaderTransfer creates a one-second schedule on a
// three-voter cluster, stops the leader, and checks that the new leader
// keeps firing from the replicated catalog. No more tasks than elapsed
// slots exist at the end: a slot is never enqueued twice.
func TestRaftSchedulesSurviveLeaderTransfer(t *testing.T) {
	node.Parallel(t)
	peers := suite.Peers(t)
	nodes := make([]*suite.Voter, 3)
	for i, id := range []string{"node-1", "node-2", "node-3"} {
		nodes[i] = suite.StartRaftNode(t, id, peers, i == 0)
	}
	t.Cleanup(func() {
		for _, node := range nodes {
			if node != nil && !node.Closed.Load() {
				_ = node.Shutdown()
			}
		}
	})
	ctx := context.Background()
	leader, _ := suite.WaitForLeader(t, nodes, wait.DefaultTimeout)
	start := time.Now()
	var created scheduleView
	if status, raw := suite.DoJSON(t, ctx, http.MethodPut, leader.URL()+scheduleEndpoint, "dev-token", map[string]any{"cron": "@every 1s", "command": scheduleCommand}, &created); status != http.StatusCreated {
		t.Fatalf("create: %d %s", status, raw)
	}
	before := waitReady(t, leader.URL(), 2, 10*time.Second)

	if err := leader.Shutdown(); err != nil {
		t.Fatalf("leader shutdown: %v", err)
	}
	survivors := make([]*suite.Voter, 0, 2)
	for _, node := range nodes {
		if node != leader {
			survivors = append(survivors, node)
		}
	}
	newLeader, _ := suite.WaitForLeader(t, survivors, wait.DefaultTimeout)
	after := waitReady(t, newLeader.URL(), before+2, 15*time.Second)

	var final scheduleView
	if status, raw := suite.DoJSON(t, ctx, http.MethodGet, newLeader.URL()+scheduleEndpoint, "dev-token", nil, &final); status != http.StatusOK || final.LastTaskID == "" {
		t.Fatalf("get on new leader: %d %s", status, raw)
	}
	slots := int(time.Since(start)/time.Second) + 1
	if after > slots {
		t.Fatalf("%d tasks for at most %d one-second slots: a slot was enqueued twice", after, slots)
	}
}
