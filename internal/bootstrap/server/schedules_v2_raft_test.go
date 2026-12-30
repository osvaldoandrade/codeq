package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// catchUpAll is a schedule of every second that gives no slot up, however long
// nobody leads.
func catchUpAll() map[string]any {
	return map[string]any{keyCron: "@every 1s", keyCommand: scheduleCommand, "catchUp": map[string]any{"policy": "all", "max": 100}}
}

func readScheduleRecord(t *testing.T, url string) scheduleRecord {
	t.Helper()
	var record scheduleRecord
	if status, raw := doJSON(t, context.Background(), http.MethodGet, url+scheduleEndpoint, "dev-token", nil, &record); status != http.StatusOK {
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
		if run.Outcome != schedule.OutcomeFired || seen[run.TaskID] {
			t.Fatalf("entry %+v of the history: every slot fires, with a task of its own", run)
		}
		seen[run.TaskID] = true
	}
}

// startScheduleCluster starts three nodes and waits until all of them have what
// schedules gained in v0.7.0: the leader raises the cluster version once every
// member has told it what its build supports. It returns the leader too.
func startScheduleCluster(t *testing.T) (*fwdCluster, int) {
	t.Helper()
	c := startForwardCluster(t, fwdOptions{shards: 1, httpPeers: true, base: staticForwardConfig})
	wait.Until(t, wait.DefaultTimeout, "the cluster version of schedules-v2 on every node", func() bool {
		for _, n := range c.nodes {
			if n.app.ClusterReport().Current < clusterversion.SchedulesV2.Since() {
				return false
			}
		}
		return true
	})
	return c, c.waitLeaderOfAll(wait.DefaultTimeout)
}

// TestRaftCatchUpAllAcrossALeaderChange: the leader dies while a schedule fires
// every second. The new one goes on where it was, fires the slots of the time
// without a leader, and repeats none.
func TestRaftCatchUpAllAcrossALeaderChange(t *testing.T) {
	parallelCluster(t)
	c, leader := startScheduleCluster(t)
	url := c.nodes[leader].server.URL
	var created scheduleRecord
	if status, raw := doJSON(t, context.Background(), http.MethodPut, url+scheduleEndpoint, fwdToken, catchUpAll(), &created); status != http.StatusCreated {
		t.Fatalf("create: %d %s", status, raw)
	}
	expectOneTaskPerSlot(t, url, created.NextRunAt, 2)

	// On a busy machine another node may lead by now.
	c.nodes[c.waitLeaderOfAll(wait.DefaultTimeout)].stop()
	fired := int(time.Since(created.NextRunAt)/time.Second) + 1
	next := c.waitLeaderOfAll(wait.DefaultTimeout)
	expectOneTaskPerSlot(t, c.nodes[next].server.URL, created.NextRunAt, fired+3)
}

// startAlone starts a server without peers on a data directory. It runs until
// stop is called, or until the test ends.
func startAlone(t *testing.T, path string, change ...func(*config.Config)) (url string, stop func()) {
	t.Helper()
	cfg := newTopicPebbleConfig(t, path)
	for _, fn := range change {
		fn(cfg)
	}
	app, err := NewApplication(cfg)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	SetupMappings(app)
	server := httptest.NewServer(openapi.Check(t, app.Engine))
	stop = sync.OnceFunc(func() {
		server.Close()
		_ = app.TracingShutdown(context.Background())
	})
	t.Cleanup(stop)
	return server.URL, stop
}

// TestCatchUpAllAcrossARestart is the same for a node without peers that is
// down for a few slots.
func TestCatchUpAllAcrossARestart(t *testing.T) {
	t.Parallel()
	path := t.TempDir() + "/pebble"
	url, stop := startAlone(t, path)
	var created scheduleRecord
	if status, raw := doJSON(t, context.Background(), http.MethodPut, url+scheduleEndpoint, "dev-token", catchUpAll(), &created); status != http.StatusCreated {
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
	c, leader := startScheduleCluster(t)
	followers := c.others(leader)
	const path = pathAdmin + "/schedules/nightly"
	put := c.call(followers[0], http.MethodPut, path, fwdToken, map[string]any{keyCron: "@yearly", keyCommand: "nightly", "overlap": "skip"}, nil)
	c.expect(put, http.StatusCreated, "", "store through a follower")

	run := c.call(followers[1], http.MethodPost, path+"/run", fwdToken, nil, nil)
	c.expect(run, http.StatusAccepted, "", "run through a follower")
	c.expect(c.call(followers[0], http.MethodPost, pathAdmin+"/schedules/missing/run", fwdToken, nil, nil), http.StatusNotFound, "not_found", "run a missing schedule through a follower")

	got := c.call(leader, http.MethodGet, path, fwdToken, nil, nil)
	c.expect(got, http.StatusOK, "", "read on the leader")
	runs, _ := got.body["recentRuns"].([]any)
	if len(runs) != 1 {
		t.Fatalf("history on the leader: %s, want the one run", got.raw)
	}
	if entry, _ := runs[0].(map[string]any); entry["outcome"] != "manual" || entry["taskId"] != run.body["id"] {
		t.Fatalf("history on the leader: %s, want the task %v", got.raw, run.body["id"])
	}
	if got.body["nextRunAt"] != put.body["nextRunAt"] {
		t.Fatalf("the run moved the next slot from %v to %v", put.body["nextRunAt"], got.body["nextRunAt"])
	}
	stats := c.call(leader, http.MethodGet, pathAdmin+"/queues/nightly", fwdToken, nil, nil)
	if stats.body["ready"] != float64(1) {
		t.Fatalf("queue after one run: %s", stats.raw)
	}
}
