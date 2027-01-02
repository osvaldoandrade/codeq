package schedules

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// catchUpAll is a schedule of every second that gives no slot up, however long
// nobody leads.
func catchUpAll() map[string]any {
	return map[string]any{"cron": "@every 1s", "command": scheduleCommand, "catchUp": map[string]any{"policy": "all", "max": 100}}
}

func readScheduleRecord(t *testing.T, url string) suite.ScheduleRecord {
	t.Helper()
	var record suite.ScheduleRecord
	if status, raw := suite.DoJSON(t, context.Background(), http.MethodGet, url+scheduleEndpoint, "dev-token", nil, &record); status != http.StatusOK {
		t.Fatalf("read the schedule: %d %s", status, raw)
	}
	return record
}

// expectOneTaskPerSlot waits until at least atLeast slots have fired and holds
// the queue to one task for each second from the first slot to the last one that
// fired. A slot that fired twice, or not at all, leaves the two counts apart for
// good. Nothing claims the tasks, so the queue has all of them.
func expectOneTaskPerSlot(t *testing.T, url string, first time.Time, atLeast int) {
	t.Helper()
	slots, tasks := 0, 0
	settled := wait.Poll(2*wait.DefaultTimeout, func() bool {
		before := readScheduleRecord(t, url)
		tasks = readyTasks(t, url)
		slots = int(before.LastRunAt.Sub(first)/time.Second) + 1
		// A slot may fire between the two reads; then they are about different
		// moments and say nothing.
		return slots >= atLeast && tasks == slots && readScheduleRecord(t, url).LastRunAt.Equal(before.LastRunAt)
	})
	if !settled {
		t.Fatalf("%d tasks for %d slots, want the same number and at least %d", tasks, slots, atLeast)
	}
	seen := map[string]bool{}
	for _, run := range readScheduleRecord(t, url).RecentRuns {
		if run.Outcome != "fired" || seen[run.TaskID] {
			t.Fatalf("entry %+v of the history: every slot fires, with a task of its own", run)
		}
		seen[run.TaskID] = true
	}
}

// startScheduleCluster starts three nodes and waits until the cluster has its
// record. It returns the leader too.
func startScheduleCluster(t *testing.T) (*suite.Trio, int) {
	t.Helper()
	c := suite.StartTrio(t, suite.TrioOptions{Shards: 1, HTTPPeers: true, Base: suite.OneToken})
	c.WaitFormed()
	return c, c.WaitLeaderOfAll(wait.DefaultTimeout)
}

// TestRaftCatchUpAllAcrossALeaderChange: the leader dies while a schedule fires
// every second. The new one goes on where it was, fires the slots of the time
// without a leader, and repeats none.
func TestRaftCatchUpAllAcrossALeaderChange(t *testing.T) {
	node.Parallel(t)
	c, leader := startScheduleCluster(t)
	url := c.Nodes[leader].URL()
	var created suite.ScheduleRecord
	if status, raw := suite.DoJSON(t, context.Background(), http.MethodPut, url+scheduleEndpoint, "dev-token", catchUpAll(), &created); status != http.StatusCreated {
		t.Fatalf("create: %d %s", status, raw)
	}
	expectOneTaskPerSlot(t, url, created.NextRunAt, 2)

	// On a busy machine another node may lead by now.
	c.Nodes[c.WaitLeaderOfAll(wait.DefaultTimeout)].Close()
	fired := int(time.Since(created.NextRunAt)/time.Second) + 1
	next := c.WaitLeaderOfAll(wait.DefaultTimeout)
	expectOneTaskPerSlot(t, c.Nodes[next].URL(), created.NextRunAt, fired+3)
}

// startAlone starts a server without peers on a data directory. It runs until
// stop is called, or until the test ends.
func startAlone(t *testing.T, path string, change ...func(*node.Settings)) (url string, stop func()) {
	t.Helper()
	cfg := node.Basic(path)
	for _, fn := range change {
		fn(cfg)
	}
	server := suite.StartWith(t, cfg)
	return server.URL(), server.Stop
}

// TestCatchUpAllAcrossARestart is the same for a node without peers that is
// down for a few slots.
func TestCatchUpAllAcrossARestart(t *testing.T) {
	t.Parallel()
	path := t.TempDir() + "/pebble"
	url, stop := startAlone(t, path)
	var created suite.ScheduleRecord
	if status, raw := suite.DoJSON(t, context.Background(), http.MethodPut, url+scheduleEndpoint, "dev-token", catchUpAll(), &created); status != http.StatusCreated {
		t.Fatalf("create: %d %s", status, raw)
	}
	expectOneTaskPerSlot(t, url, created.NextRunAt, 2)
	last := readScheduleRecord(t, url).LastRunAt
	stop()

	// Three slots pass while the server is down.
	missed := last.Add(4 * time.Second)
	wait.Until(t, wait.DefaultTimeout, "slots to pass while the server is down", func() bool { return time.Now().After(missed) })
	url, _ = startAlone(t, path)
	expectOneTaskPerSlot(t, url, created.NextRunAt, int(missed.Sub(created.NextRunAt)/time.Second)+1)
}

// TestLeaderForward_ScheduleRun: a follower sends a run to the leader, which
// creates one task and records it.
func TestLeaderForward_ScheduleRun(t *testing.T) {
	t.Parallel()
	c, leader := startScheduleCluster(t)
	followers := c.Others(leader)
	const path = "/v1/codeq/admin/schedules/nightly"
	put := c.Call(followers[0], http.MethodPut, path, "dev-token", map[string]any{"cron": "@yearly", "command": "nightly", "overlap": "skip"}, nil)
	c.Expect(put, http.StatusCreated, "", "store through a follower")

	run := c.Call(followers[1], http.MethodPost, path+"/run", "dev-token", nil, nil)
	c.Expect(run, http.StatusAccepted, "", "run through a follower")
	c.Expect(c.Call(followers[0], http.MethodPost, "/v1/codeq/admin/schedules/missing/run", "dev-token", nil, nil), http.StatusNotFound, "not_found", "run a missing schedule through a follower")

	got := c.Call(leader, http.MethodGet, path, "dev-token", nil, nil)
	c.Expect(got, http.StatusOK, "", "read on the leader")
	runs, _ := got.Body["recentRuns"].([]any)
	if len(runs) != 1 {
		t.Fatalf("history on the leader: %s, want the one run", got.Raw)
	}
	if entry, _ := runs[0].(map[string]any); entry["outcome"] != "manual" || entry["taskId"] != run.Body["id"] {
		t.Fatalf("history on the leader: %s, want the task %v", got.Raw, run.Body["id"])
	}
	if got.Body["nextRunAt"] != put.Body["nextRunAt"] {
		t.Fatalf("the run moved the next slot from %v to %v", put.Body["nextRunAt"], got.Body["nextRunAt"])
	}
	stats := c.Call(leader, http.MethodGet, "/v1/codeq/admin/queues/nightly", "dev-token", nil, nil)
	if stats.Body["ready"] != float64(1) {
		t.Fatalf("queue after one run: %s", stats.Raw)
	}
}
