package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// scheduleState is what a schedule read shows of the past.
type scheduleState struct {
	Version   int64     `json:"version"`
	LastRunAt time.Time `json:"lastRunAt"`
}

func (s *newLeaderSuite) schedule(t *testing.T, n *raftTestNode) scheduleState {
	t.Helper()
	var got scheduleState
	answer := s.must(t, n, http.StatusOK, http.MethodGet, "/admin/schedules/tick", "")
	if err := json.Unmarshal([]byte(answer.body), &got); err != nil {
		t.Fatalf("schedule %s: %v", answer.body, err)
	}
	return got
}

// TestRaftRestartedNodeNeverReadsOlderState restarts a follower with a log
// that took tasks and a schedule through many states. The node must show the
// state it had, at once, and only move forward from there (#813).
//
// Its state machine is stopped after a few entries. A node that applied its
// log again would be stopped at the beginning of it, where the tasks were
// still waiting and the schedule had just been created.
func TestRaftRestartedNodeNeverReadsOlderState(t *testing.T) {
	s := startNewLeaderSuite(t)
	raiseVersion(t, s.nodes) // schedules need it
	leader, followers := s.leader(t)
	const tick = `{"cron":"@every 1s","command":"TICK","payload":{},"paused":%t}`
	s.must(t, leader, http.StatusCreated, http.MethodPut, "/admin/schedules/tick", fmt.Sprintf(tick, false))

	const tasks = 12
	taskID := func(i int) string { return fmt.Sprintf("done-%02d", i) }
	for i := range tasks {
		s.must(t, leader, http.StatusAccepted, http.MethodPost, "/tasks", fmt.Sprintf(`{"command":"WORK","payload":{},"taskId":%q}`, taskID(i)))
		s.must(t, leader, http.StatusOK, http.MethodPost, "/tasks/claim", `{"commands":["WORK"],"leaseSeconds":300}`)
		s.must(t, leader, http.StatusOK, http.MethodPost, "/tasks/"+taskID(i)+"/result", `{"status":"COMPLETED","result":{"ok":true}}`)
	}
	wait.Until(t, wait.DefaultTimeout, "the schedule to fire", func() bool { return !s.schedule(t, leader).LastRunAt.IsZero() })
	s.must(t, leader, http.StatusOK, http.MethodPut, "/admin/schedules/tick", fmt.Sprintf(tick, true))
	before := s.schedule(t, leader)

	node := followers[0]
	s.must(t, leader, http.StatusAccepted, http.MethodPost, "/tasks", `{"command":"MARK","payload":{},"taskId":"before-restart"}`)
	wait.Until(t, wait.DefaultTimeout, node.id+" to catch up", func() bool {
		return s.call(node, http.MethodGet, "/tasks/before-restart", "").status == http.StatusOK
	})
	if err := node.shutdown(); err != nil {
		t.Fatal(err)
	}
	had := s.apply[node.id].at.Load()
	const budget = 8
	for i := range budget + 1 {
		s.must(t, leader, http.StatusAccepted, http.MethodPost, "/tasks", fmt.Sprintf(`{"command":"LATER","payload":{},"taskId":"later-%d"}`, i))
	}
	s.apply[node.id].left.Store(budget)
	s.apply[node.id].Close()
	back := s.start(t, node.id)
	s.nodes = append(s.nodes, back)

	requireCurrent := func() {
		t.Helper()
		for i := range tasks {
			if task := s.must(t, back, http.StatusOK, http.MethodGet, "/tasks/"+taskID(i), "").task(); task.Status != "COMPLETED" {
				t.Fatalf("task %s reads %s after the restart, it was COMPLETED before", task.ID, task.Status)
			}
		}
		if now := s.schedule(t, back); now.Version != before.Version || !now.LastRunAt.Equal(before.LastRunAt) {
			t.Fatalf("the schedule reads %+v after the restart, it was %+v before", now, before)
		}
	}
	requireCurrent()
	wait.Until(t, wait.DefaultTimeout, "the restarted node to be stopped", func() bool {
		requireCurrent()
		return s.apply[node.id].Waiting() == 1
	})
	requireCurrent()
	// What it applies is what it had missed, not the beginning of its log.
	if at := s.apply[node.id].at.Load(); at <= had {
		t.Fatalf("the restarted node applies entry %d of its log, it had applied entry %d before", at, had)
	}
	s.apply[node.id].Open()
	wait.Until(t, wait.DefaultTimeout, "the restarted node to catch up", func() bool {
		return s.call(back, http.MethodGet, fmt.Sprintf("/tasks/later-%d", budget), "").status == http.StatusOK
	})
}
