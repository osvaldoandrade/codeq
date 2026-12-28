package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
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

// TestSchedulesV2WaitForTheirClusterVersion: a server that is held at the
// cluster version of v0.6 fires a schedule and keeps no history of it, refuses
// what v0.6 does not know and says what it waits for. Without the pin the same
// data directory has all of it.
func TestSchedulesV2WaitForTheirClusterVersion(t *testing.T) {
	t.Parallel()
	path, ctx := t.TempDir()+"/pebble", context.Background()
	url, stop := startAlone(t, path, pinAt(1))
	refused := func(part, method, path string, body any) {
		t.Helper()
		status, raw := doJSON(t, ctx, method, url+path, "dev-token", body, nil)
		if status != http.StatusServiceUnavailable || !strings.Contains(raw, `"error":"feature_unavailable"`) ||
			!strings.Contains(raw, part+" is not available yet: schedules-v2 needs cluster version 2 and the cluster is at 1") {
			t.Fatalf("%s at cluster version 1: %d %s, want feature_unavailable", part, status, raw)
		}
	}
	everySecond := map[string]any{keyCron: "@every 1s", keyCommand: scheduleCommand}
	if status, raw := doJSON(t, ctx, http.MethodPut, url+scheduleEndpoint, "dev-token", everySecond, nil); status != http.StatusCreated {
		t.Fatalf("a schedule of v0.6 at its cluster version: %d %s", status, raw)
	}
	refused("catchUp", http.MethodPut, scheduleEndpoint, catchUpAll())
	refused("a manual run", http.MethodPost, scheduleEndpoint+"/run", nil)
	var record scheduleRecord
	wait.Until(t, wait.DefaultTimeout, "the schedule to fire", func() bool {
		record = readScheduleRecord(t, url)
		return !record.LastRunAt.IsZero()
	})
	if len(record.RecentRuns) != 0 || record.Spec.CatchUp != nil || record.Version != 1 {
		t.Fatalf("at cluster version 1 the server stored %+v", record)
	}

	stop()
	url, _ = startAlone(t, path)
	if status, raw := doJSON(t, ctx, http.MethodPut, url+scheduleEndpoint, "dev-token", catchUpAll(), &record); status != http.StatusOK || record.Version != 2 {
		t.Fatalf("catchUp without the pin: %d %s", status, raw)
	}
	if status, raw := doJSON(t, ctx, http.MethodPost, url+scheduleEndpoint+"/run", "dev-token", nil, nil); status != http.StatusAccepted {
		t.Fatalf("a manual run without the pin: %d %s", status, raw)
	}
	wait.Until(t, wait.DefaultTimeout, "the history to have the run and a slot", func() bool {
		outcomes := " " + readScheduleRecord(t, url).outcomes() + " "
		return strings.Contains(outcomes, " manual ") && strings.Contains(outcomes, " fired ")
	})
}

// TestAManualRunWaitsForTheLastUpgradedMember: v0.6 does not have the route.
// While one of its nodes leads, an upgraded follower says itself what a run waits
// for: the 404 of that leader would say that there is no such schedule. Once the
// last member is upgraded, every node takes the run.
func TestAManualRunWaitsForTheLastUpgradedMember(t *testing.T) {
	if inOwnProcess(t) {
		return
	}
	c, old, upgraded := startBehindAnOldLeader(t)
	send := func(n *versionNode, method, path string, body any) (int, string) {
		t.Helper()
		return doJSON(t, context.Background(), method, n.server.URL+path, fwdToken, body, nil)
	}
	const run = scheduleEndpoint + "/run"
	if status, raw := send(old, http.MethodPost, run, nil); status != http.StatusNotFound {
		t.Fatalf("the previous release answers a run with %d %s; the test proves nothing", status, raw)
	}
	for _, n := range upgraded {
		status, raw := send(n, http.MethodPost, run, nil)
		if status != http.StatusServiceUnavailable || !strings.Contains(raw, `"error":"feature_unavailable"`) ||
			!strings.Contains(raw, "a manual run is not available yet: schedules-v2 needs cluster version 2 and the cluster is at 0") {
			t.Fatalf("a run on %s behind a leader of the previous release: %d %s, want 503 and what it waits for", n.id, status, raw)
		}
	}

	c.restart(old, current, nil)
	c.waitVersion(clusterversion.Build().Max)
	accepted := func(n *versionNode, method, path string, body any) {
		t.Helper()
		var status int
		var raw string
		if !wait.Poll(wait.DefaultTimeout, func() bool {
			status, raw = send(n, method, path, body)
			return status < http.StatusMultipleChoices
		}) {
			t.Fatalf("%s %s on %s after the upgrade: %d %s", method, path, n.id, status, raw)
		}
	}
	accepted(old, http.MethodPut, scheduleEndpoint, map[string]any{keyCron: "@yearly", keyCommand: scheduleCommand})
	for _, n := range c.nodes {
		accepted(n, http.MethodPost, run, nil)
	}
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
