package schedule

import (
	"slices"
	"time"
)

// MaxRecentRuns is how many entries the history of a schedule keeps.
const MaxRecentRuns = 10

// Outcome is what became of a slot, or that a run had none.
type Outcome string

// The outcomes of a Run.
const (
	// OutcomeFired: the slot created the task TaskID.
	OutcomeFired Outcome = "fired"
	// OutcomeSkippedOverlap: the task of the slot before was not finished, and
	// the schedule has OverlapSkip.
	OutcomeSkippedOverlap Outcome = "skipped_overlap"
	// OutcomeMissed: nobody fired the slot in time, and the catch-up policy
	// gave it up. Or its queue was full.
	OutcomeMissed Outcome = "missed"
	// OutcomeRefused: the server refused the task of the slot for what it is, and
	// refuses the ones of the next slots until the schedule or the topic of its
	// command changes.
	OutcomeRefused Outcome = "refused"
	// OutcomeManual: somebody ran the schedule by hand, outside its slots.
	OutcomeManual Outcome = "manual"
)

// Run is one entry of the history of a schedule.
type Run struct {
	// Slot is the time the schedule was to fire; zero for a manual run.
	Slot time.Time `json:"slot,omitzero"`
	// FiredAt is when the task was created; zero when none was.
	FiredAt time.Time `json:"firedAt,omitzero"`
	TaskID  string    `json:"taskId,omitempty"`
	Outcome Outcome   `json:"outcome"`
	// Error is why the server created no task for the slot, of a full queue or a
	// refused task.
	Error string `json:"error,omitempty"`
}

// Record adds runs to the history, the oldest first, and drops the entries that
// no longer fit.
func (s *Schedule) Record(runs ...Run) {
	latest := slices.Clone(runs)
	slices.Reverse(latest)
	latest = append(latest, s.RecentRuns...)
	s.RecentRuns = latest[:min(len(latest), MaxRecentRuns)]
}

// Step is what became of the due slot of a schedule. One write records it.
type Step struct {
	// Version and Slot are the state the step was decided on: the version of
	// the spec and the slot that was due.
	Version int64
	Slot    time.Time
	// TaskID is the task of the slot; empty when the slot did not fire.
	TaskID string
	// Next and CatchUpRuns are the state the schedule goes on with.
	Next        time.Time
	CatchUpRuns int
	// Runs are the entries for the history, the oldest first.
	Runs []Run
}

// Apply returns the schedule after step and true. A schedule that is no longer
// in the state the step was decided on stays as it is: its spec changed, it was
// paused, or somebody else settled the slot.
func (s Schedule) Apply(step Step) (Schedule, bool) {
	if s.Version != step.Version || s.Spec.Paused || !s.NextRunAt.Equal(step.Slot) {
		return s, false
	}
	if step.TaskID != "" {
		slot := step.Slot.UTC()
		s.LastRunAt, s.LastTaskID = &slot, step.TaskID
	}
	s.NextRunAt, s.CatchUpRuns = step.Next.UTC(), step.CatchUpRuns
	s.Record(step.Runs...)
	return s, true
}
