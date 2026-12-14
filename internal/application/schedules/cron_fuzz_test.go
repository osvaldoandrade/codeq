package schedules

import (
	"testing"
	"time"
)

// FuzzParseCron feeds arbitrary rules and time zones to the schedule parser.
// A rule arrives straight from an admin request, so the parser must reject
// what it cannot run instead of panicking, and anything it accepts must
// produce a next slot strictly after the reference time: a slot at or before
// it would make the runner fire the same schedule in a loop.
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
		if next.IsZero() {
			return // a rule that parses but never fires, such as February 31
		}
		if !next.After(reference) {
			t.Fatalf("ParseCron(%q, %q).Next(%s) = %s, not after the reference", rule, timezone, reference, next)
		}
	})
}
