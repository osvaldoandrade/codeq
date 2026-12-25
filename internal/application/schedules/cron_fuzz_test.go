package schedules

import (
	"strings"
	"testing"
	"time"
)

// FuzzParseCron feeds arbitrary rules and time zones to the schedule parser.
// A rule arrives straight from an admin request, so the parser must reject
// what it cannot run instead of panicking, and anything it accepts must
// produce a next slot strictly after the reference time: a slot at or before
// it would make the runner fire the same schedule in a loop.
//
// The day 7 is ours and not the library's. A rule the library reads by itself
// must keep its slots, and 7 in a list of weekdays must mean what 0 does.
func FuzzParseCron(f *testing.F) {
	const everyMinute, utc = "* * * * *", "UTC"
	for _, seed := range [][2]string{
		{everyMinute, utc},
		{"*/5 9-17 * * 1-5", "America/Sao_Paulo"},
		{"0 0 31 2 *", utc},
		{"@every 1s", ""},
		{"", utc},
		{everyMinute, "Not/AZone"},
		{"60 24 32 13 8", utc},
		{"0 0 * * 7", utc},
		{"0 0 * * 0,7", ""},
		{"30 4 * * 5-7", "Europe/Lisbon"},
		{"0 0 1 * fri-7/2", utc},
		{"0 0 * * 7/2", utc},
		{"0 0 * * */7", utc},
		{"TZ=UTC", utc},
		{"CRON_TZ=UTC 0 0 * * 7", utc},
	} {
		f.Add(seed[0], seed[1])
	}
	reference := time.Date(2026, 3, 8, 6, 59, 30, 0, time.UTC)
	f.Fuzz(func(t *testing.T, rule, timezone string) {
		expression, err := ParseCron(rule, timezone)
		if err != nil {
			return
		}
		next := expression.Next(reference)
		if own, err := cronParser.Parse(rule); err == nil {
			if want := own.Next(reference.In(expression.(cronExpression).loc)); !next.Equal(want) {
				t.Fatalf("ParseCron(%q, %q).Next = %s; the library alone says %s", rule, timezone, next, want)
			}
		}
		if zero := sevenAsZero(rule); zero != rule {
			same, err := ParseCron(zero, timezone)
			if err != nil {
				t.Fatalf("ParseCron accepts %q and not %q: %v", rule, zero, err)
			}
			if got := same.Next(reference); !next.Equal(got) {
				t.Fatalf("%q fires at %s and %q at %s", rule, next, zero, got)
			}
		}
		if next.IsZero() {
			return // a rule that parses but never fires, such as February 31
		}
		if !next.After(reference) {
			t.Fatalf("ParseCron(%q, %q).Next(%s) = %s, not after the reference", rule, timezone, reference, next)
		}
	})
}

// sevenAsZero writes 0 for each weekday of a list that is just a 7.
func sevenAsZero(rule string) string {
	fields := strings.Fields(rule)
	if len(fields) != ruleFields {
		return rule
	}
	days := strings.Split(fields[weekdayField], ",")
	changed := false
	for i, day := range days {
		if day == "7" {
			days[i], changed = "0", true
		}
	}
	if !changed {
		return rule
	}
	fields[weekdayField] = strings.Join(days, ",")
	return strings.Join(fields, " ")
}
