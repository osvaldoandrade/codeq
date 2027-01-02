//nolint:goconst // the fields of an operation are a table.
package ops

import (
	"time"

	"github.com/osvaldoandrade/codeq/internal/application/schedules"
	"github.com/osvaldoandrade/codeq/internal/core/schedule"
)

var scheduleOps = []Op{
	{
		Name: "cron.next", In: "rule timezone after count", Out: "slots...", From: "internal/application/schedules.ParseCron and the Next of its expression; no slot is the year 1. A rule that looks for a day never ends at one that a zone leaves out, as Pacific/Apia did with 2011-12-30",
		Do: nextSlots,
	},
	{
		Name: "cron.closest", In: "rule timezone", Out: "seconds", From: "internal/application/schedules.closestSlots",
		Do: func(in Args) Answer {
			rule, err := schedules.ParseCron(in.Text(0), in.Text(1))
			if err != nil {
				return refused(err)
			}
			return ok(int64(closestSlots(rule).Seconds()))
		},
	},
	{
		Name: "schedule.new", In: "tenant name spec now", Out: "schedule payload", From: "internal/core/schedule.New, Spec.TaskPayload",
		Do: func(in Args) Answer {
			made, err := schedule.New(in.Text(0), in.Text(1), decoded[schedule.Spec](in, 2), schedules.ParseCron, in.Time(3))
			if err != nil {
				return refused(err)
			}
			return ok(encoded(made), made.Spec.TaskPayload())
		},
	},
	{
		Name: "schedule.same", In: "spec spec", Out: "same same_timing", From: "internal/core/schedule.SameSpec, internal/core/schedule.SameTiming",
		Do: func(in Args) Answer {
			left, right := decoded[schedule.Spec](in, 0), decoded[schedule.Spec](in, 1)
			return ok(schedule.SameSpec(left, right), schedule.SameTiming(left, right))
		},
	},
	{
		Name: "schedule.decide", In: "schedule now", Out: "due fires missed next catch_up_runs", From: "internal/core/schedule.Schedule.DueAt, Schedule.Decide",
		Do: decideSchedule,
	},
	{
		Name: "schedule.apply", In: "schedule step", Out: "schedule applied", From: "internal/core/schedule.Schedule.Apply",
		Do: func(in Args) Answer {
			after, applied := decoded[schedule.Schedule](in, 0).Apply(decoded[schedule.Step](in, 1))
			return ok(encoded(after), applied)
		},
	},
	{
		Name: "schedule.past", In: "schedule slot", Out: "past", From: "internal/core/schedule.Schedule.Past",
		Do: func(in Args) Answer { return ok(decoded[schedule.Schedule](in, 0).Past(in.Time(1))) },
	},
	{
		Name: "schedule.until_next_tick", In: "now interval", Out: "nanoseconds", From: "internal/application/schedules.untilNext",
		Do: func(in Args) Answer { return ok(untilNext(in.Time(0), time.Duration(in.Int64(1)))) },
	},
	{
		Name: "schedule.may_be_due", In: "record now", Out: "may", From: adapter + "mayBeDue",
		Do: func(in Args) Answer { return ok(mayBeDue(in.Bytes(0), in.Time(1))) },
	},
	{
		Name: "schedule.read", In: "id record", Out: "schedule", From: adapter + "decodeStored",
		Do: func(in Args) Answer {
			stored, err := decodeStored(in.Text(0), in.Bytes(1))
			if err != nil {
				return refused(err)
			}
			return ok(encoded(stored))
		},
	},
}

func nextSlots(in Args) Answer {
	rule, err := schedules.ParseCron(in.Text(0), in.Text(1))
	if err != nil {
		return refused(err)
	}
	slots, at := make([]any, 0, in.Int(3)), in.Time(2)
	for range in.Int(3) {
		if at = rule.Next(at); at.IsZero() {
			return ok(append(slots, at)...)
		}
		slots = append(slots, at)
	}
	return ok(slots...)
}

func decideSchedule(in Args) Answer {
	current, now := decoded[schedule.Schedule](in, 0), in.Time(1)
	rule, err := schedules.ParseCron(current.Spec.Cron, current.Spec.Timezone)
	if err != nil {
		return refused(err)
	}
	if !current.DueAt(now) {
		return ok(false, false, "null", time.Time{}, 0)
	}
	step := current.Decide(rule, now)
	return ok(true, step.Fires, encoded(step.Missed), step.Next, step.CatchUpRuns)
}
