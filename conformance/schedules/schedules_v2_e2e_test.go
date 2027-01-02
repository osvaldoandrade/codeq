package schedules

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// TestAPausedScheduleHasNoNextRunE2E: the answers to its owner have no nextRunAt
// until it resumes.
func TestAPausedScheduleHasNoNextRunE2E(t *testing.T) {
	t.Parallel()
	const name, next = "at-rest", "nextRunAt"
	s := suite.New(t)
	for _, paused := range []bool{true, false, true} {
		put := s.Call(http.MethodPut, "/v1/codeq/admin/schedules/"+name, suite.StaticProducer, map[string]any{"cron": "@daily", "command": name, "paused": paused})
		got := s.Call(http.MethodGet, "/v1/codeq/admin/schedules/"+name, suite.StaticProducer, nil)
		list := s.Call(http.MethodGet, "/v1/codeq/admin/schedules", suite.StaticProducer, nil)
		s.Expect(got, http.StatusOK, "", "read the schedule")
		for route, r := range map[string]suite.ApiResult{"put": put, "get": got, "list": list} {
			if has := strings.Contains(r.Raw, next); has == paused {
				t.Errorf("paused=%v: the %s answers %d %s", paused, route, r.Status, r.Raw)
			}
		}
	}
}

// TestAScheduleForAbsoluteExpiryIsRefusedE2E, when it is stored: it has no
// expiresAt for its tasks, so none of its slots could create one.
func TestAScheduleForAbsoluteExpiryIsRefusedE2E(t *testing.T) {
	t.Parallel()
	const command = "slots-that-expire"
	s := suite.New(t, true)
	s.AbsoluteTopic(command)
	path := "/v1/codeq/admin/schedules/" + command
	r := s.Call(http.MethodPut, path, suite.StaticProducer, map[string]any{"cron": "@hourly", "command": command})
	s.Expect(r, http.StatusUnprocessableEntity, "validation_failed", "schedule for a topic with absolute expiry")
	if r.Body["field"] != "command" {
		t.Fatalf("the refusal is %s, want it to name the command", r.Raw)
	}
	s.Expect(s.Call(http.MethodGet, path, suite.StaticProducer, nil), http.StatusNotFound, "not_found", "the refused schedule")
}

// TestTheHistorySaysWhyASlotIsRefusedE2E: the topic of a stored schedule got an
// absolute expiry. The slots are given up one by one, and the history says why.
func TestTheHistorySaysWhyASlotIsRefusedE2E(t *testing.T) {
	t.Parallel()
	const command, reason = "slots-refused", "'expiresAt' is required for this topic"
	s := suite.With(t, suite.Durable)
	// A loop that looks a second late finds two slots at once, and the default
	// policy gives the later one up as missed, without a reason. This schedule
	// gives no slot up for being late, so each one in the history was refused.
	spec := catchUpAll()
	spec["command"] = command
	s.PutSchedule(command, spec)
	s.AbsoluteTopic(command)
	var record suite.ScheduleRecord
	wait.Until(t, wait.DefaultTimeout, "two slots to be refused", func() bool {
		record = s.GetSchedule(command)
		return strings.Count(record.Outcomes(), "refused") >= 2
	})
	for _, run := range record.RecentRuns[:2] {
		if run.Outcome != "refused" || run.Error != reason || run.TaskID != "" || run.Slot == nil {
			t.Errorf("the history says %+v, want %s with %q", run, "refused", reason)
		}
	}
	if !record.NextRunAt.After(*record.RecentRuns[0].Slot) {
		t.Errorf("the schedule stays at %s after the slot of %s", record.NextRunAt, record.RecentRuns[0].Slot)
	}
	wait.Until(t, wait.DefaultTimeout, "the refused slots to be counted", func() bool {
		return s.Metric(`codeq_schedule_fires_total{outcome="refused"}`) >= 2
	})
}

// TestScheduleJitterE2E: the tasks of one slot do not all become ready at once.
// With an hour of jitter each of them all but certainly waits. The limit on the
// delay a client may ask for does not apply: a create that the scheduler refused
// would fail the same slot again on every tick.
func TestScheduleJitterE2E(t *testing.T) {
	t.Parallel()
	s := suite.With(t, func(cfg *node.Settings) { cfg.Limits = node.LimitSettings{MaxDelaySeconds: 1} })
	const schedules = 6
	waiting := 0
	for i := range schedules {
		name := fmt.Sprintf("jitter-%d", i)
		// It skips each slot while the task of the first one waits.
		s.PutSchedule(name, map[string]any{"cron": "@every 1s", "command": name, "jitterSeconds": 3600, "overlap": "skip"})
		wait.Until(t, wait.DefaultTimeout, name+" to fire", func() bool { return s.GetSchedule(name).LastTaskID != "" })
		ready, delayed := s.Queued(name)
		if ready+delayed != 1 {
			t.Fatalf("%s: %d ready and %d delayed tasks, want one in all", name, ready, delayed)
		}
		waiting += delayed
	}
	if waiting < schedules-1 {
		t.Fatalf("%d of %d tasks wait for their delay", waiting, schedules)
	}
}

// TestScheduleOverlapSkipE2E: a schedule fires every second and its task takes
// longer. No slot fires while the task waits or runs, each is in the history as
// skipped, and the first slot after the task has finished fires.
func TestScheduleOverlapSkipE2E(t *testing.T) {
	t.Parallel()
	const name = "long-task"
	s := suite.New(t)
	s.PutSchedule(name, map[string]any{"cron": "@every 1s", "command": name, "overlap": "skip"})
	skipped := func(state string, more int) string {
		t.Helper()
		before := s.GetSchedule(name)
		var record suite.ScheduleRecord
		wait.Until(t, 2*wait.DefaultTimeout, fmt.Sprintf("%d slots to be skipped while the task %s", more, state), func() bool {
			record = s.GetSchedule(name)
			return record.LastTaskID != "" && !record.NextRunAt.Before(before.NextRunAt.Add(time.Duration(more)*time.Second)) &&
				strings.HasPrefix(record.Outcomes(), "skipped_overlap skipped_overlap")
		})
		return record.LastTaskID
	}
	first := skipped("waits", 2)
	if ready, _ := s.Queued(name); ready != 1 {
		t.Fatalf("%d tasks while the first one waits, want 1", ready)
	}
	claimed := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", suite.StaticWorker, map[string]any{"commands": []string{name}, "leaseSeconds": 60})
	s.Expect(claimed, http.StatusOK, "", "claim")
	if claimed.Body["id"] != first {
		t.Fatalf("claimed %v, want the task of the slot, %s", claimed.Body["id"], first)
	}
	if again := skipped("runs", 2); again != first {
		t.Fatalf("the slot fired %s while %s was in progress", again, first)
	}
	if ready, _ := s.Queued(name); ready != 0 {
		t.Fatalf("%d more tasks while the first one runs", ready)
	}
	s.Expect(s.Call(http.MethodPost, "/v1/codeq/tasks/"+first+"/result", suite.StaticWorker, map[string]any{"status": "COMPLETED", "result": suite.OkResult}), http.StatusOK, "", "finish the task")
	wait.Until(t, wait.DefaultTimeout, "a slot to fire after the task has finished", func() bool { return s.GetSchedule(name).LastTaskID != first })
	if ready, _ := s.Queued(name); ready != 1 {
		t.Fatalf("%d tasks after the first one finished, want 1", ready)
	}
}

// TestScheduleRunE2E: a run creates one task now. The slots of the schedule go
// on as if nothing had happened, and the run is in its history.
func TestScheduleRunE2E(t *testing.T) {
	t.Parallel()
	const name = "by-hand"
	s := suite.New(t)
	spec := map[string]any{"cron": "@yearly", "command": name, "payload": map[string]any{"full": true}, "jitterSeconds": 3600, "overlap": "skip"}
	stored := s.PutSchedule(name, spec)

	var ids []string
	for range 2 {
		run := s.RunSchedule(name)
		s.Expect(run, http.StatusAccepted, "", "run")
		id, _ := run.Body["id"].(string)
		if id == "" || run.Body["command"] != name || run.Body["status"] != "PENDING" {
			t.Fatalf("run answered %s, want the new task", run.Raw)
		}
		ids = append(ids, id)
	}
	after := s.GetSchedule(name)
	if !after.NextRunAt.Equal(stored.NextRunAt) || after.Version != stored.Version || !after.LastRunAt.IsZero() || after.LastTaskID != "" {
		t.Fatalf("the runs changed the slots: %+v, before %+v", after, stored)
	}
	if after.Outcomes() != "manual manual" || after.RecentRuns[0].TaskID != ids[1] || after.RecentRuns[1].TaskID != ids[0] || after.RecentRuns[0].Slot != nil {
		t.Fatalf("history %+v, want the runs %v, the latest first", after.RecentRuns, ids)
	}
	// Both can be claimed at once: a jitter is for slots, and so is overlap.
	for _, id := range ids {
		claimed := s.Call(http.MethodPost, "/v1/codeq/tasks/claim", suite.StaticWorker, map[string]any{"commands": []string{name}})
		s.Expect(claimed, http.StatusOK, "", "claim")
		if claimed.Body["id"] != id || claimed.Body["payload"] != `{"full":true}` {
			t.Fatalf("claimed %s, want %s with the payload of the schedule", claimed.Raw, id)
		}
	}

	// A paused schedule can be run, and stays paused.
	spec["paused"] = true
	s.PutSchedule(name, spec)
	s.Expect(s.RunSchedule(name), http.StatusAccepted, "", "run while paused")
	if paused := s.GetSchedule(name); !paused.NextRunAt.IsZero() || paused.Outcomes() != "manual manual manual" {
		t.Fatalf("after a run while paused: %+v", paused)
	}

	// The list has the schedule without its history.
	list := s.Call(http.MethodGet, "/v1/codeq/admin/schedules", suite.StaticProducer, nil)
	s.Expect(list, http.StatusOK, "", "list")
	if !strings.Contains(list.Raw, name) || strings.Contains(list.Raw, "recentRuns") {
		t.Fatalf("list %s", list.Raw)
	}
}

// TestScheduleRunRefusalsE2E: a run answers like the other routes of a schedule:
// nothing about the schedules of another tenant, nothing without the right to
// administer, and no platform task for an administrator of a tenant.
func TestScheduleRunRefusalsE2E(t *testing.T) {
	t.Parallel()
	const name = "mine"
	s := suite.New(t)
	s.PutSchedule(name, map[string]any{"cron": "@yearly", "command": name})
	run := func(token, schedule string) suite.ApiResult {
		return s.Call(http.MethodPost, "/v1/codeq/admin/schedules/"+schedule+"/run", token, nil)
	}
	s.Expect(run(suite.StaticProducer, "missing"), http.StatusNotFound, "not_found", "a missing schedule")
	s.Expect(run(suite.StaticProducer, "Not_A_Name"), http.StatusUnprocessableEntity, "validation_failed", "an invalid name")
	s.Expect(run(s.ProducerToken("local-tenant"), name), http.StatusForbidden, "forbidden", "a run by a producer who is no administrator")
	s.Expect(run(suite.StaticWorker, name), http.StatusUnauthorized, "unauthorized", "a run by a worker")
	s.Expect(run("", name), http.StatusUnauthorized, "unauthorized", "a run by nobody")
	other := s.AdminToken("tenant-b")
	s.ExpectSameAsMissing(run(other, name), name, run(other, "missing"), "missing", "the schedule of another tenant")
	if ready, _ := s.Queued(name); ready != 0 {
		t.Fatalf("%d tasks after refused runs", ready)
	}
}

// TestScheduleSundayAndNamesE2E: crontab's second number for Sunday, and a name
// as long as a task ID may be.
func TestScheduleSundayAndNamesE2E(t *testing.T) {
	t.Parallel()
	s := suite.New(t)
	name := strings.Repeat("a", 200)
	spec := map[string]any{"cron": "0 0 * * 7", "command": "weekly", "timezone": "America/Sao_Paulo"}
	stored := s.PutSchedule(name, spec)
	zone, err := time.LoadLocation("America/Sao_Paulo")
	if err != nil {
		t.Fatal(err)
	}
	if slot := stored.NextRunAt.In(zone); slot.Weekday() != time.Sunday || slot.Hour() != 0 || slot.Minute() != 0 || time.Until(slot) > 7*24*time.Hour {
		t.Fatalf("0 0 * * 7 fires next at %s, want the coming Sunday at midnight", slot)
	}
	// The rule is stored as it was written, so a client that compares finds no
	// difference, and an identical PUT changes nothing.
	if again := s.PutSchedule(name, spec); stored.Spec.Cron != "0 0 * * 7" || again.Version != 1 || !again.NextRunAt.Equal(stored.NextRunAt) {
		t.Fatalf("stored %+v and then %+v", stored, again)
	}
	s.Expect(s.RunSchedule(name), http.StatusAccepted, "", "run under a long name")
	s.Expect(s.Call(http.MethodDelete, "/v1/codeq/admin/schedules/"+name, suite.StaticProducer, nil), http.StatusNoContent, "", "delete under a long name")
	tooLong := s.Call(http.MethodPut, "/v1/codeq/admin/schedules/"+name+"a", suite.StaticProducer, spec)
	s.Expect(tooLong, http.StatusUnprocessableEntity, "validation_failed", "a name of 201 characters")
	if tooLong.Body["field"] != "name" {
		t.Fatalf("the refusal does not name the field: %s", tooLong.Raw)
	}
	for field, value := range map[string]any{
		"jitterSeconds": 3601, "overlap": "queue", "catchUp.policy": map[string]any{"policy": "last"}, "catchUp.max": map[string]any{"policy": "all", "max": 101},
	} {
		key, _, _ := strings.Cut(field, ".")
		r := s.Call(http.MethodPut, "/v1/codeq/admin/schedules/invalid", suite.StaticProducer, map[string]any{"cron": "@hourly", "command": "c", key: value})
		s.Expect(r, http.StatusUnprocessableEntity, "validation_failed", field)
		if r.Body["field"] != field {
			t.Errorf("%s: the refusal names %v", field, r.Body["field"])
		}
	}
}
