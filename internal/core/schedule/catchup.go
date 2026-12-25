package schedule

import "time"

// CatchUpPolicy says which of its missed slots a schedule still fires.
type CatchUpPolicy string

// A slot is missed when nobody fired it in time: no leader ran, or none could
// create its task. See MissedAfter for what in time means.
const (
	// CatchUpNone fires no missed slot.
	CatchUpNone CatchUpPolicy = "none"
	// CatchUpOne fires the first missed slot, whatever its age, and goes on
	// with the first slot after the time its task was created.
	CatchUpOne CatchUpPolicy = "one"
	// CatchUpAll fires every missed slot, the oldest first, up to CatchUp.Max.
	CatchUpAll CatchUpPolicy = "all"
)

const (
	// DefaultCatchUpMax is CatchUp.Max when a spec sets none.
	DefaultCatchUpMax = 10

	maxCatchUpMax = 100
)

// CatchUp says what a schedule does about the slots it missed.
type CatchUp struct {
	Policy CatchUpPolicy `json:"policy"`
	// Max bounds how many missed slots CatchUpAll goes through after one
	// outage; the later ones are given up. Zero means DefaultCatchUpMax.
	Max int `json:"max,omitempty"`
}

func (c CatchUp) validate() error {
	switch c.Policy {
	case CatchUpAll:
		if c.Max < 0 || c.Max > maxCatchUpMax {
			return &ValidationError{Field: fieldCatchUpMax, Message: "must be between 0 (the default, 10) and 100"}
		}
	case CatchUpNone, CatchUpOne:
		if c.Max != 0 {
			return &ValidationError{Field: fieldCatchUpMax, Message: "is only for the policy all"}
		}
	default:
		return &ValidationError{Field: fieldCatchUpPolicy, Message: "must be none, one or all"}
	}
	return nil
}

// CatchUpPolicy returns the policy of the spec, which is CatchUpOne when it
// names none.
func (s Spec) CatchUpPolicy() CatchUpPolicy {
	policy, _ := s.catchUp()
	return policy
}

// catchUp returns the policy of the spec and its bound, defaults included.
func (s Spec) catchUp() (CatchUpPolicy, int) {
	if s.CatchUp == nil {
		return CatchUpOne, 0
	}
	if s.CatchUp.Policy == CatchUpAll && s.CatchUp.Max == 0 {
		return CatchUpAll, DefaultCatchUpMax
	}
	return s.CatchUp.Policy, s.CatchUp.Max
}

// Overlap says whether a slot fires while the task of the slot before it is
// not finished.
type Overlap string

const (
	// OverlapAllow fires every slot.
	OverlapAllow Overlap = "allow"
	// OverlapSkip skips a slot while the task in LastTaskID is not finished.
	OverlapSkip Overlap = "skip"
)

// MissedAfter is how late a slot may be and still fire as a slot in time. It
// covers a change of leader and a restart.
const MissedAfter = time.Minute

// Decision is what a schedule does about its due slots in one step.
type Decision struct {
	// Fires is true when the due slot fires, the one in NextRunAt, unless the
	// overlap policy holds it back.
	Fires bool
	// Missed are due slots that the step gives up, the oldest first. It has
	// the last ones only, as many as a history keeps.
	Missed []time.Time
	// Next is the slot the schedule goes on with. After an outage it can be
	// due as well, and takes a step of its own.
	Next time.Time
	// CatchUpRuns is the count of the catch-up after the step.
	CatchUpRuns int
}

// DueAt reports whether the schedule has a slot to settle at now.
func (s Schedule) DueAt(now time.Time) bool { return !s.Spec.Paused && due(s.NextRunAt, now) }

// Decide says what s, which is due at now, does about the slot in NextRunAt.
// Only that slot can fire in a step. It is stored, so every leader that settles
// it fires the same one, whenever it does.
func (s Schedule) Decide(rule Expression, now time.Time) Decision {
	policy, limit := s.Spec.catchUp()
	if policy == CatchUpOne {
		if now.Before(s.NextRunAt) { // the clock was set back while the slot fired
			now = s.NextRunAt
		}
		missed, _ := giveUp(rule, rule.Next(s.NextRunAt), now, false)
		return Decision{Fires: true, Missed: missed, Next: rule.Next(now)}
	}
	next := rule.Next(s.NextRunAt)
	if inTime(s.NextRunAt, next, now) {
		return Decision{Fires: true, Next: next}
	}
	if policy == CatchUpAll && s.CatchUpRuns < limit {
		d := Decision{Fires: true, Next: next}
		if due(next, now) {
			d.CatchUpRuns = s.CatchUpRuns + 1
		}
		return d
	}
	missed, next := giveUp(rule, s.NextRunAt, now, true)
	return Decision{Missed: missed, Next: next}
}

// giveUp walks the due slots that start with slot and returns the last of
// them, and the slot after them. With keepInTime it stops at a slot that is
// still in time.
func giveUp(rule Expression, slot, now time.Time, keepInTime bool) (missed []time.Time, next time.Time) {
	if due(slot, now) {
		slot = near(rule, slot, now)
	}
	for due(slot, now) {
		next := rule.Next(slot)
		if keepInTime && inTime(slot, next, now) {
			break
		}
		missed = append(missed, slot)
		slot = next
	}
	return missed[max(0, len(missed)-MaxRecentRuns):], slot
}

// near returns a slot to start from in place of first when many slots lie
// between first and now, with more due slots behind it than a history keeps. A
// week without a leader is ten thousand slots of a schedule that fires every
// minute, and only the last few matter.
//
// The slots of a cron rule do not depend on where the search starts. Those of
// "@every" count from the slot before, so after a long outage they count from a
// time near now. No task depends on that: a slot that fires was stored before.
func near(rule Expression, first, now time.Time) time.Time {
	for span := MaxRecentRuns * time.Minute; span > 0 && span < now.Sub(first); span *= 2 {
		start := rule.Next(now.Add(-span))
		slot := start
		for i := 0; i < MaxRecentRuns && due(slot, now); i++ {
			slot = rule.Next(slot)
		}
		if due(slot, now) {
			return start
		}
	}
	return first
}

// due reports whether the time of a slot has come. A rule that never fires
// again has the zero time as its next slot.
func due(slot, now time.Time) bool { return !slot.IsZero() && !slot.After(now) }

// inTime reports whether a due slot is not missed: the slot after it has yet to
// come, and it is not late by more than MissedAfter.
func inTime(slot, next, now time.Time) bool {
	return !due(next, now) && now.Sub(slot) <= MissedAfter
}
