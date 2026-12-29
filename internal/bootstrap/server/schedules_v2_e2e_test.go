package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	schedulesapp "github.com/osvaldoandrade/codeq/internal/application/schedules"
	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// The end-to-end tests of what schedules gained in v0.7.0: the catch-up
// policies, overlap, jitter, manual runs, the history and the limits.

const (
	pathSchedules = pathAdmin + "/schedules"
	localTenant   = "local-tenant"
)

// scheduleRecord is a schedule as the API answers it.
type scheduleRecord struct {
	Name       string         `json:"name"`
	Version    int64          `json:"version"`
	Spec       schedule.Spec  `json:"spec"`
	NextRunAt  time.Time      `json:"nextRunAt"`
	LastRunAt  time.Time      `json:"lastRunAt"`
	LastTaskID string         `json:"lastTaskId"`
	RecentRuns []schedule.Run `json:"recentRuns"`
}

// outcomes writes the history as its outcomes, the latest first.
func (r scheduleRecord) outcomes() string {
	texts := make([]string, len(r.RecentRuns))
	for i, run := range r.RecentRuns {
		texts[i] = string(run.Outcome)
	}
	return strings.Join(texts, " ")
}

func (s *bindingSuite) putSchedule(name string, spec map[string]any) scheduleRecord {
	s.t.Helper()
	r := s.call(http.MethodPut, pathSchedules+"/"+name, staticProducerTok, spec)
	if r.status != http.StatusCreated && r.status != http.StatusOK {
		s.t.Fatalf("store schedule %s: %d %s", name, r.status, r.raw)
	}
	return s.decodeSchedule(r)
}

func (s *bindingSuite) getSchedule(name string) scheduleRecord {
	s.t.Helper()
	r := s.call(http.MethodGet, pathSchedules+"/"+name, staticProducerTok, nil)
	s.expect(r, http.StatusOK, "", "read schedule "+name)
	return s.decodeSchedule(r)
}

func (s *bindingSuite) decodeSchedule(r apiResult) scheduleRecord {
	s.t.Helper()
	var record scheduleRecord
	if err := json.Unmarshal([]byte(r.raw), &record); err != nil {
		s.t.Fatalf("schedule %s: %v", r.raw, err)
	}
	return record
}

func (s *bindingSuite) runSchedule(name string) apiResult {
	s.t.Helper()
	return s.call(http.MethodPost, pathSchedules+"/"+name+"/run", staticProducerTok, nil)
}

// queued counts the tasks of a command that wait for a worker.
func (s *bindingSuite) queued(command string) (ready, delayed int) {
	s.t.Helper()
	r := s.call(http.MethodGet, pathAdminQueues+"/"+command, staticProducerTok, nil)
	s.expect(r, http.StatusOK, "", "queue stats of "+command)
	readyCount, _ := r.body["ready"].(float64)
	delayedCount, _ := r.body["delayed"].(float64)
	return int(readyCount), int(delayedCount)
}

// afterAnOutage builds a suite whose server starts on a data directory that
// holds the schedules, as they were when nobody has led for outage. Each fires
// once an hour, half an hour away from now, so an outage of five hours is five
// missed slots at any time of the day and no slot is in time.
func afterAnOutage(t *testing.T, outage time.Duration, limits config.LimitsConfig, specs map[string]schedule.Spec) *bindingSuite {
	t.Helper()
	return newBindingSuiteWith(t, func(cfg *config.Config) {
		cfg.Limits = limits
		suiteData(t, cfg, func(db *pebblestore.DB, _ *pebblestore.TaskRepository) {
			store, now := pebblestore.NewScheduleStore(db), time.Now().UTC()
			for name, spec := range specs {
				spec.Cron, spec.Command = fmt.Sprintf("%d * * * *", (now.Minute()+30)%60), name
				sc, err := schedule.New(localTenant, name, spec, schedulesapp.ParseCron, now.Add(-outage))
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err := store.Upsert(context.Background(), sc); err != nil {
					t.Fatal(err)
				}
			}
		})
	})
}

// TestAPausedScheduleHasNoNextRunE2E: the answers to its owner have no nextRunAt
// until it resumes.
func TestAPausedScheduleHasNoNextRunE2E(t *testing.T) {
	const name, next = "at-rest", "nextRunAt"
	s := newBindingSuite(t)
	for _, paused := range []bool{true, false, true} {
		put := s.call(http.MethodPut, pathSchedules+"/"+name, staticProducerTok, map[string]any{keyCron: "@daily", keyCommand: name, "paused": paused})
		got := s.call(http.MethodGet, pathSchedules+"/"+name, staticProducerTok, nil)
		list := s.call(http.MethodGet, pathSchedules, staticProducerTok, nil)
		s.expect(got, http.StatusOK, "", "read the schedule")
		for route, r := range map[string]apiResult{"put": put, "get": got, "list": list} {
			if has := strings.Contains(r.raw, next); has == paused {
				t.Errorf("paused=%v: the %s answers %d %s", paused, route, r.status, r.raw)
			}
		}
	}
}

// absoluteTopic gives the topic a policy by which each of its tasks needs an
// expiresAt.
func (s *bindingSuite) absoluteTopic(name string) {
	s.t.Helper()
	r := s.call(http.MethodPut, pathAdmin+"/topics/"+name, staticProducerTok, map[string]any{
		logsPrioritiesKey: []int{0}, logsAttemptsKey: 5, logsDLQKey: name + "-dlq", logsRetentionKey: 3600, logsAbsoluteFlag: true,
	})
	s.expect(r, http.StatusCreated, "", "create the topic "+name)
}

// TestAScheduleForAbsoluteExpiryIsRefusedE2E, when it is stored: it has no
// expiresAt for its tasks, so none of its slots could create one.
func TestAScheduleForAbsoluteExpiryIsRefusedE2E(t *testing.T) {
	const command = "slots-that-expire"
	s := newBindingSuite(t, true)
	s.absoluteTopic(command)
	path := pathSchedules + "/" + command
	r := s.call(http.MethodPut, path, staticProducerTok, map[string]any{keyCron: "@hourly", keyCommand: command})
	s.expect(r, http.StatusUnprocessableEntity, "validation_failed", "schedule for a topic with absolute expiry")
	if r.body["field"] != keyCommand {
		t.Fatalf("the refusal is %s, want it to name the command", r.raw)
	}
	s.expect(s.call(http.MethodGet, path, staticProducerTok, nil), http.StatusNotFound, "not_found", "the refused schedule")
}

// TestTheHistorySaysWhyASlotIsRefusedE2E: the topic of a stored schedule got an
// absolute expiry. The slots are given up one by one, and the history says why. A
// cluster with a node of v0.7.0, which does not know that outcome, has them as
// missed.
func TestTheHistorySaysWhyASlotIsRefusedE2E(t *testing.T) {
	t.Parallel()
	const command = "slots-refused"
	for name, tc := range map[string]struct {
		pin     int
		outcome schedule.Outcome
		reason  string
	}{
		"v0.8.0": {3, schedule.OutcomeRefused, "'expiresAt' is required for this topic"},
		"v0.7.0": {2, schedule.OutcomeMissed, ""},
	} {
		t.Run(name, func(t *testing.T) {
			s := newBindingSuiteWith(t, func(cfg *config.Config) {
				durable(cfg)
				pinAt(tc.pin)(cfg)
			})
			// A loop that looks a second late finds two slots at once, and the default
			// policy gives the later one up as missed, without a reason. This schedule
			// gives no slot up for being late, so each one in the history was refused.
			spec := catchUpAll()
			spec[keyCommand] = command
			s.putSchedule(command, spec)
			s.absoluteTopic(command)
			var record scheduleRecord
			wait.Until(t, wait.DefaultTimeout, "two slots to be refused", func() bool {
				record = s.getSchedule(command)
				return strings.Count(record.outcomes(), string(tc.outcome)) >= 2
			})
			for _, run := range record.RecentRuns[:2] {
				if run.Outcome != tc.outcome || run.Error != tc.reason || run.TaskID != "" || run.Slot.IsZero() {
					t.Errorf("the history says %+v, want %s with %q", run, tc.outcome, tc.reason)
				}
			}
			if !record.NextRunAt.After(record.RecentRuns[0].Slot) {
				t.Errorf("the schedule stays at %s after the slot of %s", record.NextRunAt, record.RecentRuns[0].Slot)
			}
			wait.Until(t, wait.DefaultTimeout, "the refused slots to be counted", func() bool {
				return s.metric(`codeq_schedule_fires_total{outcome="refused"}`) >= 2
			})
		})
	}
}

// TestScheduleCatchUpPoliciesE2E: nobody led for five hours, so five slots of an
// hourly schedule were missed. Each policy fires the number it states.
func TestScheduleCatchUpPoliciesE2E(t *testing.T) {
	all := func(limit int) *schedule.CatchUp { return &schedule.CatchUp{Policy: schedule.CatchUpAll, Max: limit} }
	specs := map[string]schedule.Spec{
		"default":   {},
		"one":       {CatchUp: &schedule.CatchUp{Policy: schedule.CatchUpOne}},
		"none":      {CatchUp: &schedule.CatchUp{Policy: schedule.CatchUpNone}},
		"all":       {CatchUp: all(0)},
		"all-to-2":  {CatchUp: all(2)},
		"all-skips": {CatchUp: all(0), Overlap: schedule.OverlapSkip},
	}
	s := afterAnOutage(t, 5*time.Hour, config.LimitsConfig{}, specs)
	for name, want := range map[string]struct {
		tasks    int
		outcomes string
	}{
		"default":  {1, "missed missed missed missed fired"},
		"one":      {1, "missed missed missed missed fired"},
		"none":     {0, "missed missed missed missed missed"},
		"all":      {5, "fired fired fired fired fired"},
		"all-to-2": {2, "missed missed missed fired fired"},
		// Its first slot fires, and the task of it waits while the others come.
		"all-skips": {1, "skipped_overlap skipped_overlap skipped_overlap skipped_overlap fired"},
	} {
		var record scheduleRecord
		wait.Until(t, wait.DefaultTimeout, name+" to be caught up", func() bool {
			record = s.getSchedule(name)
			return record.NextRunAt.After(time.Now())
		})
		if ready, delayed := s.queued(name); ready != want.tasks || delayed != 0 {
			t.Errorf("%s: %d ready and %d delayed tasks, want %d ready", name, ready, delayed, want.tasks)
		}
		if got := record.outcomes(); got != want.outcomes {
			t.Errorf("%s: history %q, want %q", name, got, want.outcomes)
		}
		if until := time.Until(record.NextRunAt); until > time.Hour {
			t.Errorf("%s: goes on in %s, want the next slot of the hour", name, until)
		}
		for i, run := range record.RecentRuns {
			if i > 0 && record.RecentRuns[i-1].Slot.Sub(run.Slot) != time.Hour {
				t.Errorf("%s: entry %d is no neighbor of the one before: %+v", name, i, record.RecentRuns)
			}
			if fired := run.Outcome == schedule.OutcomeFired; fired != (run.TaskID != "") || fired == run.FiredAt.IsZero() {
				t.Errorf("%s: entry %+v", name, run)
			}
		}
	}
}

// TestScheduleJitterE2E: the tasks of one slot do not all become ready at once.
// With an hour of jitter each of them all but certainly waits. The limit on the
// delay a client may ask for does not apply: a create that the scheduler refused
// would fail the same slot again on every tick.
func TestScheduleJitterE2E(t *testing.T) {
	specs := map[string]schedule.Spec{}
	for i := range 6 {
		specs[fmt.Sprintf("jitter-%d", i)] = schedule.Spec{JitterSeconds: 3600}
	}
	s := afterAnOutage(t, time.Hour, config.LimitsConfig{MaxDelaySeconds: 1}, specs)
	waiting := 0
	for name := range specs {
		wait.Until(t, wait.DefaultTimeout, name+" to fire", func() bool { return s.getSchedule(name).LastTaskID != "" })
		ready, delayed := s.queued(name)
		if ready+delayed != 1 {
			t.Fatalf("%s: %d ready and %d delayed tasks, want one in all", name, ready, delayed)
		}
		waiting += delayed
	}
	if waiting < len(specs)-1 {
		t.Fatalf("%d of %d tasks wait for their delay", waiting, len(specs))
	}
}

// TestScheduleOverlapSkipE2E: a schedule fires every second and its task takes
// longer. No slot fires while the task waits or runs, each is in the history as
// skipped, and the first slot after the task has finished fires.
func TestScheduleOverlapSkipE2E(t *testing.T) {
	t.Parallel()
	const name = "long-task"
	s := newBindingSuite(t)
	s.putSchedule(name, map[string]any{keyCron: "@every 1s", keyCommand: name, "overlap": "skip"})
	skipped := func(state string, more int) string {
		t.Helper()
		before := s.getSchedule(name)
		var record scheduleRecord
		wait.Until(t, 2*wait.DefaultTimeout, fmt.Sprintf("%d slots to be skipped while the task %s", more, state), func() bool {
			record = s.getSchedule(name)
			return record.LastTaskID != "" && !record.NextRunAt.Before(before.NextRunAt.Add(time.Duration(more)*time.Second)) &&
				strings.HasPrefix(record.outcomes(), "skipped_overlap skipped_overlap")
		})
		return record.LastTaskID
	}
	first := skipped("waits", 2)
	if ready, _ := s.queued(name); ready != 1 {
		t.Fatalf("%d tasks while the first one waits, want 1", ready)
	}
	claimed := s.call(http.MethodPost, pathClaim, staticWorkerTok, map[string]any{keyCommands: []string{name}, fwdLease: 60})
	s.expect(claimed, http.StatusOK, "", "claim")
	if claimed.body[keyID] != first {
		t.Fatalf("claimed %v, want the task of the slot, %s", claimed.body[keyID], first)
	}
	if again := skipped("runs", 2); again != first {
		t.Fatalf("the slot fired %s while %s was in progress", again, first)
	}
	if ready, _ := s.queued(name); ready != 0 {
		t.Fatalf("%d more tasks while the first one runs", ready)
	}
	s.expect(s.call(http.MethodPost, pathTasks+"/"+first+"/result", staticWorkerTok, map[string]any{keyStatus: statusCompleted, keyResult: okResult}), http.StatusOK, "", "finish the task")
	wait.Until(t, wait.DefaultTimeout, "a slot to fire after the task has finished", func() bool { return s.getSchedule(name).LastTaskID != first })
	if ready, _ := s.queued(name); ready != 1 {
		t.Fatalf("%d tasks after the first one finished, want 1", ready)
	}
}

// TestScheduleRunE2E: a run creates one task now. The slots of the schedule go
// on as if nothing had happened, and the run is in its history.
func TestScheduleRunE2E(t *testing.T) {
	const name = "by-hand"
	s := newBindingSuite(t)
	spec := map[string]any{keyCron: "@yearly", keyCommand: name, keyPayload: map[string]any{"full": true}, "jitterSeconds": 3600, "overlap": "skip"}
	stored := s.putSchedule(name, spec)

	var ids []string
	for range 2 {
		run := s.runSchedule(name)
		s.expect(run, http.StatusAccepted, "", "run")
		id, _ := run.body[keyID].(string)
		if id == "" || run.body[keyCommand] != name || run.body[keyStatus] != "PENDING" {
			t.Fatalf("run answered %s, want the new task", run.raw)
		}
		ids = append(ids, id)
	}
	after := s.getSchedule(name)
	if !after.NextRunAt.Equal(stored.NextRunAt) || after.Version != stored.Version || !after.LastRunAt.IsZero() || after.LastTaskID != "" {
		t.Fatalf("the runs changed the slots: %+v, before %+v", after, stored)
	}
	if after.outcomes() != "manual manual" || after.RecentRuns[0].TaskID != ids[1] || after.RecentRuns[1].TaskID != ids[0] || !after.RecentRuns[0].Slot.IsZero() {
		t.Fatalf("history %+v, want the runs %v, the latest first", after.RecentRuns, ids)
	}
	// Both can be claimed at once: a jitter is for slots, and so is overlap.
	for _, id := range ids {
		claimed := s.call(http.MethodPost, pathClaim, staticWorkerTok, map[string]any{keyCommands: []string{name}})
		s.expect(claimed, http.StatusOK, "", "claim")
		if claimed.body[keyID] != id || claimed.body[keyPayload] != `{"full":true}` {
			t.Fatalf("claimed %s, want %s with the payload of the schedule", claimed.raw, id)
		}
	}

	// A paused schedule can be run, and stays paused.
	spec["paused"] = true
	s.putSchedule(name, spec)
	s.expect(s.runSchedule(name), http.StatusAccepted, "", "run while paused")
	if paused := s.getSchedule(name); !paused.NextRunAt.IsZero() || paused.outcomes() != "manual manual manual" {
		t.Fatalf("after a run while paused: %+v", paused)
	}

	// The list has the schedule without its history.
	list := s.call(http.MethodGet, pathSchedules, staticProducerTok, nil)
	s.expect(list, http.StatusOK, "", "list")
	if !strings.Contains(list.raw, name) || strings.Contains(list.raw, "recentRuns") {
		t.Fatalf("list %s", list.raw)
	}
}

// TestScheduleRunRefusalsE2E: a run answers like the other routes of a schedule:
// nothing about the schedules of another tenant, nothing without the right to
// administer, and no platform task for an administrator of a tenant.
func TestScheduleRunRefusalsE2E(t *testing.T) {
	const name = "mine"
	s := newBindingSuite(t)
	s.putSchedule(name, map[string]any{keyCron: "@yearly", keyCommand: name})
	run := func(token, schedule string) apiResult {
		return s.call(http.MethodPost, pathSchedules+"/"+schedule+"/run", token, nil)
	}
	s.expect(run(staticProducerTok, "missing"), http.StatusNotFound, "not_found", "a missing schedule")
	s.expect(run(staticProducerTok, "Not_A_Name"), http.StatusUnprocessableEntity, "validation_failed", "an invalid name")
	s.expect(run(s.producerToken(localTenant), name), http.StatusForbidden, "forbidden", "a run by a producer who is no administrator")
	s.expect(run(staticWorkerTok, name), http.StatusUnauthorized, "unauthorized", "a run by a worker")
	s.expect(run("", name), http.StatusUnauthorized, "unauthorized", "a run by nobody")
	other := s.adminToken(isoTenantB)
	s.expectSameAsMissing(run(other, name), name, run(other, "missing"), "missing", "the schedule of another tenant")
	if ready, _ := s.queued(name); ready != 0 {
		t.Fatalf("%d tasks after refused runs", ready)
	}
}

// TestScheduleSundayAndNamesE2E: crontab's second number for Sunday, and a name
// as long as a task ID may be.
func TestScheduleSundayAndNamesE2E(t *testing.T) {
	s := newBindingSuite(t)
	name := strings.Repeat("a", 200)
	spec := map[string]any{keyCron: "0 0 * * 7", keyCommand: "weekly", "timezone": "America/Sao_Paulo"}
	stored := s.putSchedule(name, spec)
	zone, err := time.LoadLocation("America/Sao_Paulo")
	if err != nil {
		t.Fatal(err)
	}
	if slot := stored.NextRunAt.In(zone); slot.Weekday() != time.Sunday || slot.Hour() != 0 || slot.Minute() != 0 || time.Until(slot) > 7*24*time.Hour {
		t.Fatalf("0 0 * * 7 fires next at %s, want the coming Sunday at midnight", slot)
	}
	// The rule is stored as it was written, so a client that compares finds no
	// difference, and an identical PUT changes nothing.
	if again := s.putSchedule(name, spec); stored.Spec.Cron != "0 0 * * 7" || again.Version != 1 || !again.NextRunAt.Equal(stored.NextRunAt) {
		t.Fatalf("stored %+v and then %+v", stored, again)
	}
	s.expect(s.runSchedule(name), http.StatusAccepted, "", "run under a long name")
	s.expect(s.call(http.MethodDelete, pathSchedules+"/"+name, staticProducerTok, nil), http.StatusNoContent, "", "delete under a long name")
	tooLong := s.call(http.MethodPut, pathSchedules+"/"+name+"a", staticProducerTok, spec)
	s.expect(tooLong, http.StatusUnprocessableEntity, "validation_failed", "a name of 201 characters")
	if tooLong.body["field"] != "name" {
		t.Fatalf("the refusal does not name the field: %s", tooLong.raw)
	}
	for field, value := range map[string]any{
		"jitterSeconds": 3601, "overlap": "queue", "catchUp.policy": map[string]any{"policy": "last"}, "catchUp.max": map[string]any{"policy": "all", "max": 101},
	} {
		key, _, _ := strings.Cut(field, ".")
		r := s.call(http.MethodPut, pathSchedules+"/invalid", staticProducerTok, map[string]any{keyCron: "@hourly", keyCommand: "c", key: value})
		s.expect(r, http.StatusUnprocessableEntity, "validation_failed", field)
		if r.body["field"] != field {
			t.Errorf("%s: the refusal names %v", field, r.body["field"])
		}
	}
}
