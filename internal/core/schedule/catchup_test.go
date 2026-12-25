package schedule

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

// interval is "@every": its slots count from the slot before.
type interval time.Duration

func (d interval) Next(t time.Time) time.Time {
	return t.Truncate(time.Second).Add(time.Duration(d))
}

// minutes is a cron rule that fires at some minutes of every hour.
type minutes []int

func (m minutes) Next(t time.Time) time.Time {
	for t = t.Truncate(time.Minute).Add(time.Minute); !slices.Contains(m, t.Minute()); {
		t = t.Add(time.Minute)
	}
	return t
}

// daily fires twice a day, a minute apart: the interval from one slot to the
// next says little about the slots to come.
type daily struct{}

func (daily) Next(t time.Time) time.Time {
	nine := time.Date(t.Year(), t.Month(), t.Day(), 9, 0, 0, 0, time.UTC)
	for _, slot := range []time.Time{nine, nine.Add(time.Minute)} {
		if slot.After(t) {
			return slot
		}
	}
	return nine.AddDate(0, 0, 1)
}

// until is a rule that stops firing after a time.
type until struct {
	Expression
	end time.Time
}

func (u until) Next(t time.Time) time.Time {
	if next := u.Expression.Next(t); !next.After(u.end) {
		return next
	}
	return time.Time{}
}

var slotZero = time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

// dueSchedule has the slot slotZero to settle.
func dueSchedule(catchUp *CatchUp) Schedule {
	return Schedule{Version: 1, NextRunAt: slotZero, Spec: Spec{CatchUp: catchUp}}
}

// settle takes steps until the schedule is no longer due, as the runner does,
// and returns the slots that fired and the schedule after them.
func settle(t *testing.T, s Schedule, rule Expression, now time.Time) ([]time.Time, Schedule) {
	t.Helper()
	var fired []time.Time
	for steps := 0; s.DueAt(now); steps++ {
		if steps > 2*maxCatchUpMax {
			t.Fatalf("still due after %d steps, at %s", steps, s.NextRunAt)
		}
		d := s.Decide(rule, now)
		if len(d.Missed) > MaxRecentRuns {
			t.Fatalf("%d missed slots, more than a history keeps", len(d.Missed))
		}
		for _, slot := range d.Missed {
			if slot.Before(s.NextRunAt) || slot.After(now) {
				t.Fatalf("missed the slot %s, which was not due between %s and %s", slot, s.NextRunAt, now)
			}
		}
		step := Step{Version: s.Version, Slot: s.NextRunAt, Next: d.Next, CatchUpRuns: d.CatchUpRuns}
		if d.Fires {
			fired = append(fired, s.NextRunAt)
			step.TaskID = "task-" + s.NextRunAt.Format(time.TimeOnly)
			step.Runs = append(step.Runs, Run{Slot: s.NextRunAt, TaskID: step.TaskID, Outcome: OutcomeFired})
		}
		for _, slot := range d.Missed {
			step.Runs = append(step.Runs, Run{Slot: slot, Outcome: OutcomeMissed})
		}
		after, applied := s.Apply(step)
		if !applied {
			t.Fatalf("step %+v does not apply to %+v", step, s)
		}
		s = after
	}
	return fired, s
}

// clock writes slots as the times of the day they are at.
func clock(slots []time.Time) string {
	texts := make([]string, len(slots))
	for i, slot := range slots {
		texts[i] = slot.Format("15:04:05")
	}
	return fmt.Sprint(texts)
}

// TestCatchUpPolicies: which slots fire, and where the schedule goes on, by how
// long nobody looked at it. The schedule fires every ten minutes and its slot of
// 10:00:00 is next.
func TestCatchUpPolicies(t *testing.T) {
	t.Parallel()
	all := func(limit int) *CatchUp { return &CatchUp{Policy: CatchUpAll, Max: limit} }
	none, one := &CatchUp{Policy: CatchUpNone}, &CatchUp{Policy: CatchUpOne}
	everyTen := minutes{0, 10, 20, 30, 40, 50}
	for _, tc := range []struct {
		name    string
		catchUp *CatchUp
		late    time.Duration
		fired   string
		next    string
	}{
		{"in time, default", nil, time.Second, "[10:00:00]", "10:10:00"},
		{"in time, none", none, time.Second, "[10:00:00]", "10:10:00"},
		{"in time, one", one, time.Second, "[10:00:00]", "10:10:00"},
		{"in time, all", all(0), time.Second, "[10:00:00]", "10:10:00"},
		{"a leader change, none", none, time.Minute, "[10:00:00]", "10:10:00"},

		// One slot is missed.
		{"over a minute late, default", nil, 61 * time.Second, "[10:00:00]", "10:10:00"},
		{"over a minute late, none", none, 61 * time.Second, "[]", "10:10:00"},
		{"over a minute late, one", one, 61 * time.Second, "[10:00:00]", "10:10:00"},
		{"over a minute late, all", all(0), 61 * time.Second, "[10:00:00]", "10:10:00"},

		// The slots 10:00 to 10:20 are missed, and 10:30 has just come.
		{"three missed and one in time, default", nil, 30 * time.Minute, "[10:00:00]", "10:40:00"},
		{"three missed and one in time, none", none, 30 * time.Minute, "[10:30:00]", "10:40:00"},
		{"three missed and one in time, one", one, 30 * time.Minute, "[10:00:00]", "10:40:00"},
		{"three missed and one in time, all", all(0), 30 * time.Minute, "[10:00:00 10:10:00 10:20:00 10:30:00]", "10:40:00"},
		{"three missed and one in time, all up to 2", all(2), 30 * time.Minute, "[10:00:00 10:10:00 10:30:00]", "10:40:00"},
		{"three missed and one in time, all up to 3", all(3), 30 * time.Minute, "[10:00:00 10:10:00 10:20:00 10:30:00]", "10:40:00"},

		// The slots 10:00 to 10:30 are missed.
		{"four missed, none", none, 35 * time.Minute, "[]", "10:40:00"},
		{"four missed, all", all(0), 35 * time.Minute, "[10:00:00 10:10:00 10:20:00 10:30:00]", "10:40:00"},
		{"four missed, all up to 1", all(1), 35 * time.Minute, "[10:00:00]", "10:40:00"},

		// Nineteen slots are missed, more than the default bound.
		{"three hours, all", all(0), 3*time.Hour + 5*time.Minute, "[10:00:00 10:10:00 10:20:00 10:30:00 10:40:00 10:50:00 11:00:00 11:10:00 11:20:00 11:30:00]", "13:10:00"},
		{"three hours, none", none, 3*time.Hour + 5*time.Minute, "[]", "13:10:00"},
		{"three hours, default", nil, 3*time.Hour + 5*time.Minute, "[10:00:00]", "13:10:00"},
	} {
		fired, after := settle(t, dueSchedule(tc.catchUp), everyTen, slotZero.Add(tc.late))
		if got := clock(fired); got != tc.fired {
			t.Errorf("%s: fired %s, want %s", tc.name, got, tc.fired)
		}
		if got := after.NextRunAt.Format("15:04:05"); got != tc.next {
			t.Errorf("%s: goes on at %s, want %s", tc.name, got, tc.next)
		}
		if after.CatchUpRuns != 0 {
			t.Errorf("%s: the catch-up is over and counts %d", tc.name, after.CatchUpRuns)
		}
	}
}

// TestCatchUpAllHoldsItsBoundAcrossALeaderChange: the count is in the stored
// schedule, so a leader that finds a catch-up half done fires only the rest.
func TestCatchUpAllHoldsItsBoundAcrossALeaderChange(t *testing.T) {
	t.Parallel()
	rule, now := minutes{0, 10, 20, 30, 40, 50}, slotZero.Add(2*time.Hour+5*time.Minute)
	s := dueSchedule(&CatchUp{Policy: CatchUpAll, Max: 5})
	for i := range 3 { // the first leader fires three slots and dies
		d := s.Decide(rule, now)
		if !d.Fires || d.CatchUpRuns != i+1 {
			t.Fatalf("slot %d: %+v", i, d)
		}
		s, _ = s.Apply(Step{Version: s.Version, Slot: s.NextRunAt, TaskID: "t", Next: d.Next, CatchUpRuns: d.CatchUpRuns})
	}
	fired, after := settle(t, s, rule, now.Add(10*time.Minute))
	if got := clock(fired); got != "[10:30:00 10:40:00]" || after.CatchUpRuns != 0 {
		t.Fatalf("the next leader fired %s and counts %d, want the two slots left of five", got, after.CatchUpRuns)
	}
	if got := after.NextRunAt.Format("15:04"); got != "12:20" {
		t.Fatalf("goes on at %s, want 12:20", got)
	}
}

// TestDecideRepeatsAStoredSlot: a leader that died between the task and its
// record leaves the slot due. Under every policy that catches up, the next one
// fires that very slot first, however late, so its key finds the task.
func TestDecideRepeatsAStoredSlot(t *testing.T) {
	t.Parallel()
	for _, catchUp := range []*CatchUp{nil, {Policy: CatchUpOne}, {Policy: CatchUpAll, Max: 1}} {
		for _, late := range []time.Duration{0, time.Second, time.Hour, 1000 * time.Hour} {
			fired, _ := settle(t, dueSchedule(catchUp), interval(30*time.Second), slotZero.Add(late))
			if len(fired) == 0 || !fired[0].Equal(slotZero) {
				t.Errorf("catchUp %+v, %s late: fired %s, want the stored slot first", catchUp, late, clock(fired))
			}
		}
	}
}

// "@every" slots count from the slot before. Catching all of them up keeps the
// rhythm; the default policy starts a new one from now, as it always has.
func TestCatchUpOfAnInterval(t *testing.T) {
	t.Parallel()
	now := slotZero.Add(100*time.Second + 300*time.Millisecond)
	for name, tc := range map[string]struct {
		catchUp     *CatchUp
		fired, next string
	}{
		"default": {nil, "[10:00:00]", "10:02:10"},
		"all":     {&CatchUp{Policy: CatchUpAll}, "[10:00:00 10:00:30 10:01:00 10:01:30]", "10:02:00"},
		"none":    {&CatchUp{Policy: CatchUpNone}, "[10:01:30]", "10:02:00"},
	} {
		fired, after := settle(t, dueSchedule(tc.catchUp), interval(30*time.Second), now)
		if got, next := clock(fired), after.NextRunAt.Format("15:04:05"); got != tc.fired || next != tc.next {
			t.Errorf("%s: fired %s and goes on at %s, want %s and %s", name, got, next, tc.fired, tc.next)
		}
	}
}

// TestGiveUpFindsTheLastMissedSlots compares the short walk with one through
// every slot, for outages of seconds to weeks.
func TestGiveUpFindsTheLastMissedSlots(t *testing.T) {
	t.Parallel()
	everySlot := func(rule Expression, slot, now time.Time, keepInTime bool) ([]time.Time, time.Time) {
		var missed []time.Time
		for next := rule.Next(slot); due(slot, now) && (!keepInTime || !inTime(slot, next, now)); next = rule.Next(slot) {
			missed, slot = append(missed, slot), next
		}
		return missed[max(0, len(missed)-MaxRecentRuns):], slot
	}
	rules := map[string]Expression{
		"every minute": everyMinute{}, "every ten minutes": minutes{0, 10, 20, 30, 40, 50}, "hourly": minutes{0},
		"in bursts": minutes{0, 1, 2, 3, 4}, "two a day": daily{}, "until noon": until{everyMinute{}, slotZero.Add(2 * time.Hour)},
	}
	for name, rule := range rules {
		first := rule.Next(slotZero.Add(-time.Second))
		for _, outage := range []time.Duration{
			0, time.Second, 59 * time.Second, time.Minute, 90 * time.Second, 9 * time.Minute, 10 * time.Minute, 11 * time.Minute, 12 * time.Minute,
			time.Hour, 5 * time.Hour, 26 * time.Hour, 7 * 24 * time.Hour, 45 * 24 * time.Hour,
		} {
			for _, keepInTime := range []bool{true, false} {
				now := first.Add(outage)
				missed, next := giveUp(rule, first, now, keepInTime)
				wantMissed, wantNext := everySlot(rule, first, now, keepInTime)
				if !slices.EqualFunc(missed, wantMissed, time.Time.Equal) || !next.Equal(wantNext) {
					t.Errorf("%s, %s, keepInTime=%v: missed %v next %s; want %v next %s", name, outage, keepInTime, missed, next, wantMissed, wantNext)
				}
			}
		}
	}
}

// counted counts how often a rule is asked for a slot.
type counted struct {
	Expression
	calls *int
}

func (c counted) Next(t time.Time) time.Time {
	*c.calls++
	return c.Expression.Next(t)
}

// The first tick after an outage settles every schedule, so what one costs must
// not grow with the outage: a year of minutes is half a million slots.
func TestALongOutageIsNotWalkedSlotBySlot(t *testing.T) {
	t.Parallel()
	for name, rule := range map[string]Expression{"every minute": everyMinute{}, "every second": interval(time.Second), "two a day": daily{}} {
		for _, catchUp := range []*CatchUp{nil, {Policy: CatchUpNone}} {
			calls := 0
			dueSchedule(catchUp).Decide(counted{rule, &calls}, slotZero.AddDate(1, 0, 0))
			if calls > 1000 {
				t.Errorf("%s, catchUp %+v: asked for %d slots", name, catchUp, calls)
			}
		}
	}
}

// A long outage of "@every" is walked from a time near its end. The slots there
// are as far apart as ever, and the schedule goes on within one interval.
func TestGiveUpAnInterval(t *testing.T) {
	t.Parallel()
	for _, every := range []time.Duration{time.Second, 7 * time.Second, time.Minute, 45 * time.Minute, 25 * time.Hour} {
		for _, outage := range []time.Duration{100 * 24 * time.Hour, 365*24*time.Hour + 1234*time.Millisecond} {
			now := slotZero.Add(outage)
			missed, next := giveUp(interval(every), slotZero, now, true)
			if len(missed) != MaxRecentRuns {
				t.Fatalf("every %s, %s: %d missed slots, want %d", every, outage, len(missed), MaxRecentRuns)
			}
			for i, slot := range append(missed[1:], next) {
				if gap := slot.Sub(missed[i]); gap != every {
					t.Errorf("every %s, %s: slots %s apart", every, outage, gap)
				}
			}
			if next.After(now.Add(every)) || next.Before(now.Add(-MissedAfter)) {
				t.Errorf("every %s, %s: goes on at %s, now is %s", every, outage, next, now)
			}
		}
	}
}

// A rule can run out of slots. The schedule then has none, instead of an old
// one that would fire over and over.
func TestARuleThatNeverFiresAgain(t *testing.T) {
	t.Parallel()
	last := until{everyMinute{}, slotZero}
	for _, catchUp := range []*CatchUp{nil, {Policy: CatchUpNone}, {Policy: CatchUpAll}} {
		for _, late := range []time.Duration{0, time.Hour} {
			fired, after := settle(t, dueSchedule(catchUp), last, slotZero.Add(late))
			if !after.NextRunAt.IsZero() || after.DueAt(slotZero.AddDate(100, 0, 0)) {
				t.Errorf("catchUp %+v, %s late: goes on at %s, want never", catchUp, late, after.NextRunAt)
			}
			if wantNone := catchUp != nil && catchUp.Policy == CatchUpNone && late > MissedAfter; (len(fired) == 0) != wantNone {
				t.Errorf("catchUp %+v, %s late: fired %s", catchUp, late, clock(fired))
			}
		}
	}
}

// The clock can be set back while the task of a slot is created. The schedule
// goes on after the slot all the same, and not with the slot once more.
func TestDecideAfterTheClockWasSetBack(t *testing.T) {
	t.Parallel()
	for _, back := range []time.Duration{time.Second, 3 * time.Hour} {
		d := dueSchedule(nil).Decide(everyMinute{}, slotZero.Add(-back))
		if want := slotZero.Add(time.Minute); !d.Fires || !d.Next.Equal(want) || len(d.Missed) != 0 {
			t.Errorf("%s back: %+v, want to go on at %s", back, d, want)
		}
	}
}

func TestCatchUpPolicyDefaultsToOne(t *testing.T) {
	t.Parallel()
	if got := (Spec{}).CatchUpPolicy(); got != CatchUpOne {
		t.Errorf("without catchUp the policy is %q", got)
	}
	if got := (Spec{CatchUp: &CatchUp{Policy: CatchUpAll}}).CatchUpPolicy(); got != CatchUpAll {
		t.Errorf("the policy of the spec is lost: %q", got)
	}
}

func TestDueAt(t *testing.T) {
	t.Parallel()
	s := dueSchedule(nil)
	if s.DueAt(slotZero.Add(-time.Nanosecond)) || !s.DueAt(slotZero) || !s.DueAt(slotZero.Add(time.Hour)) {
		t.Error("a schedule is due from its slot on")
	}
	if s.Spec.Paused = true; s.DueAt(slotZero) {
		t.Error("a paused schedule is due")
	}
	if (Schedule{}).DueAt(slotZero) {
		t.Error("a schedule without a slot is due")
	}
}
