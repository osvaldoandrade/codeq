package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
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

// TestRaftCatchUpAllAcrossALeaderChange: the leader dies while a schedule fires
// every second. The new one goes on where it was, fires the slots of the time
// without a leader, and repeats none.
func TestRaftCatchUpAllAcrossALeaderChange(t *testing.T) {
	ports := pickThreeFreePorts(t)
	ids := []string{topicNodeOne, topicNodeTwo, topicNodeThree}
	peers := map[string]string{}
	for i, id := range ids {
		peers[id] = "127.0.0.1:" + ports[i]
	}
	nodes := make([]*raftTestNode, len(ids))
	for i, id := range ids {
		nodes[i] = startRaftNode(t, id, peers, i == 0)
		t.Cleanup(func() { _ = nodes[i].shutdown() })
	}
	leader, _ := waitForLeader(t, nodes, wait.DefaultTimeout)
	var created scheduleRecord
	if status, raw := doJSON(t, context.Background(), http.MethodPut, leader.server.URL+scheduleEndpoint, "dev-token", catchUpAll(), &created); status != http.StatusCreated {
		t.Fatalf("create: %d %s", status, raw)
	}
	expectOneTaskPerSlot(t, leader.server.URL, created.NextRunAt, 2)

	if err := leader.shutdown(); err != nil {
		t.Fatalf("stop the leader: %v", err)
	}
	fired := int(time.Since(created.NextRunAt)/time.Second) + 1
	next, _ := waitForLeader(t, nodes, wait.DefaultTimeout)
	expectOneTaskPerSlot(t, next.server.URL, created.NextRunAt, fired+3)
}

// TestCatchUpAllAcrossARestart is the same for a node without peers that is
// down for a few slots.
func TestCatchUpAllAcrossARestart(t *testing.T) {
	path := t.TempDir() + "/pebble"
	start := func() (url string, stop func()) {
		app, err := NewApplication(newTopicPebbleConfig(t, path))
		if err != nil {
			t.Fatalf("start: %v", err)
		}
		SetupMappings(app)
		server := httptest.NewServer(app.Engine)
		return server.URL, func() {
			server.Close()
			_ = app.TracingShutdown(context.Background())
		}
	}
	url, stop := start()
	var created scheduleRecord
	if status, raw := doJSON(t, context.Background(), http.MethodPut, url+scheduleEndpoint, "dev-token", catchUpAll(), &created); status != http.StatusCreated {
		stop()
		t.Fatalf("create: %d %s", status, raw)
	}
	expectOneTaskPerSlot(t, url, created.NextRunAt, 2)
	last := readScheduleRecord(t, url).LastRunAt
	stop()

	// Three slots pass while the server is down.
	missed := last.Add(4 * time.Second)
	wait.Until(t, wait.DefaultTimeout, "slots to pass while the server is down", func() bool { return time.Now().After(missed) })
	url, stop = start()
	defer stop()
	expectOneTaskPerSlot(t, url, created.NextRunAt, int(missed.Sub(created.NextRunAt)/time.Second)+1)
}

// TestLeaderForward_ScheduleRun: a follower sends a run to the leader, which
// creates one task and records it.
func TestLeaderForward_ScheduleRun(t *testing.T) {
	c := startForwardCluster(t, fwdOptions{shards: 1, httpPeers: true, base: staticForwardConfig})
	leader := c.waitLeaderOfAll(wait.DefaultTimeout)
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
