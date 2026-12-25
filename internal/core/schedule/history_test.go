package schedule

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func outcomes(runs []Run) string {
	texts := make([]string, len(runs))
	for i, run := range runs {
		texts[i] = string(run.Outcome) + ":" + run.TaskID
	}
	return strings.Join(texts, " ")
}

func TestRecordKeepsTheLatestRunsFirst(t *testing.T) {
	t.Parallel()
	var s Schedule
	s.Record()
	if s.RecentRuns != nil {
		t.Fatalf("a schedule that never ran has the history %v", s.RecentRuns)
	}
	s.Record(Run{TaskID: "1", Outcome: OutcomeFired}, Run{Outcome: OutcomeMissed})
	before := s
	s.Record(Run{TaskID: "2", Outcome: OutcomeManual})
	if got := outcomes(s.RecentRuns); got != "manual:2 missed: fired:1" {
		t.Fatalf("history %q", got)
	}
	if got := outcomes(before.RecentRuns); got != "missed: fired:1" {
		t.Fatalf("a copy of the schedule changed: %q", got)
	}
	for range MaxRecentRuns {
		s.Record(Run{TaskID: "3", Outcome: OutcomeFired})
	}
	if len(s.RecentRuns) != MaxRecentRuns || strings.Contains(outcomes(s.RecentRuns), "manual") {
		t.Fatalf("history %q, want the last %d entries", outcomes(s.RecentRuns), MaxRecentRuns)
	}
	s.Record(make([]Run, 3*MaxRecentRuns)...)
	if len(s.RecentRuns) != MaxRecentRuns || s.RecentRuns[0].TaskID != "" {
		t.Fatalf("history of %d entries after one long step", len(s.RecentRuns))
	}
}

func TestApplyMovesTheSchedule(t *testing.T) {
	t.Parallel()
	brt := time.FixedZone("BRT", -3*3600)
	next := slotZero.Add(time.Hour)
	s := dueSchedule(nil)
	fired, applied := s.Apply(Step{
		Version: 1, Slot: slotZero.In(brt), TaskID: "t-1", Next: next.In(brt), CatchUpRuns: 3,
		Runs: []Run{{Slot: slotZero, TaskID: "t-1", Outcome: OutcomeFired}},
	})
	if !applied || fired.LastRunAt == nil || !fired.LastRunAt.Equal(slotZero) || fired.LastTaskID != "t-1" || fired.CatchUpRuns != 3 || len(fired.RecentRuns) != 1 {
		t.Fatalf("after a fire: %+v, applied %v", fired, applied)
	}
	if fired.NextRunAt != next || fired.LastRunAt.Location() != time.UTC {
		t.Fatalf("times are not stored in UTC: %s %s", fired.NextRunAt, fired.LastRunAt)
	}
	// A slot that did not fire leaves the last task: the overlap policy looks
	// at it again for the slot after.
	skipped, applied := fired.Apply(Step{Version: 1, Slot: next, Next: next.Add(time.Hour), Runs: []Run{{Slot: next, Outcome: OutcomeSkippedOverlap}}})
	if !applied || skipped.LastTaskID != "t-1" || !skipped.LastRunAt.Equal(slotZero) || outcomes(skipped.RecentRuns) != "skipped_overlap: fired:t-1" {
		t.Fatalf("after a skip: %+v, applied %v", skipped, applied)
	}
}

func TestApplyLeavesAScheduleThatMovedOn(t *testing.T) {
	t.Parallel()
	step := Step{Version: 1, Slot: slotZero, TaskID: "t-1", Next: slotZero.Add(time.Hour)}
	for name, change := range map[string]func(*Schedule){
		"a new spec":           func(s *Schedule) { s.Version = 2 },
		"paused":               func(s *Schedule) { s.Spec.Paused = true },
		"the slot was settled": func(s *Schedule) { s.NextRunAt = slotZero.Add(time.Hour) },
	} {
		s := dueSchedule(nil)
		change(&s)
		if after, applied := s.Apply(step); applied || after.LastTaskID != "" || !after.NextRunAt.Equal(s.NextRunAt) {
			t.Errorf("%s: applied=%v, %+v", name, applied, after)
		}
	}
}

// The JSON form is both the stored record and the answer of the API.
func TestRunJSON(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	for want, run := range map[string]Run{
		`{"slot":"2026-12-25T10:00:00Z","firedAt":"2026-12-25T10:00:01Z","taskId":"t","outcome":"fired"}`: {Slot: at, FiredAt: at.Add(time.Second), TaskID: "t", Outcome: OutcomeFired},
		`{"slot":"2026-12-25T10:00:00Z","outcome":"skipped_overlap"}`:                                     {Slot: at, Outcome: OutcomeSkippedOverlap},
		`{"slot":"2026-12-25T10:00:00Z","outcome":"missed"}`:                                              {Slot: at, Outcome: OutcomeMissed},
		`{"firedAt":"2026-12-25T10:00:00Z","taskId":"t","outcome":"manual"}`:                              {FiredAt: at, TaskID: "t", Outcome: OutcomeManual},
	} {
		got, err := json.Marshal(run)
		if err != nil || string(got) != want {
			t.Errorf("%s: %s, %v", run.Outcome, got, err)
		}
		var back Run
		if err := json.Unmarshal(got, &back); err != nil || back != run {
			t.Errorf("%s does not survive a round trip: %+v, %v", got, back, err)
		}
	}
}

// A schedule of before the history, or one that never ran, reads and writes as
// it did: the fields are absent, not empty.
func TestAScheduleWithoutTheNewFieldsKeepsItsForm(t *testing.T) {
	t.Parallel()
	const stored = `{"scheduleId":"acme.sync","tenantId":"acme","name":"sync","spec":{"cron":"@hourly","command":"SYNC"},"version":1,` +
		`"nextRunAt":"2026-12-25T10:00:00Z","createdAt":"2026-12-25T09:00:00Z","updatedAt":"2026-12-25T09:00:00Z"}`
	var s Schedule
	if err := json.Unmarshal([]byte(stored), &s); err != nil {
		t.Fatal(err)
	}
	if got, err := json.Marshal(s); err != nil || string(got) != stored {
		t.Fatalf("written as %s, %v; want %s", got, err, stored)
	}
}
