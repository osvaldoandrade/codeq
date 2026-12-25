package schedules

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/schedule"
)

func mustTime(t *testing.T, value string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatalf("parse %q: %v", value, err)
	}
	return v
}

func TestParseCronStandardAndDescriptors(t *testing.T) {
	base := mustTime(t, "2026-10-08T10:07:30Z")
	for _, tc := range []struct {
		rule, want string
	}{
		{"*/5 * * * *", "2026-10-08T10:10:00Z"},
		{"2-59/5 * * * *", "2026-10-08T10:12:00Z"},
		{"0 * * * *", "2026-10-08T11:00:00Z"},
		{"15 3 * * *", "2026-10-09T03:15:00Z"},
		{"@hourly", "2026-10-08T11:00:00Z"},
		{"@every 30s", "2026-10-08T10:08:00Z"},
	} {
		expr, err := ParseCron(tc.rule, "")
		if err != nil {
			t.Fatalf("%q: %v", tc.rule, err)
		}
		if got := expr.Next(base).UTC().Format(time.RFC3339); got != tc.want {
			t.Fatalf("%q: next = %s, want %s", tc.rule, got, tc.want)
		}
	}
}

// Wall-clock rules follow the schedule's timezone, including DST: 09:00 in
// New York is 14:00 UTC before the 2026-03-08 spring-forward and 13:00 UTC
// from that day on.
func TestParseCronTimezoneAndDST(t *testing.T) {
	expr, err := ParseCron("0 9 * * *", "America/New_York")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	winter := expr.Next(mustTime(t, "2026-02-28T15:00:00Z")).UTC().Format(time.RFC3339)
	summer := expr.Next(mustTime(t, "2026-03-07T15:00:00Z")).UTC().Format(time.RFC3339)
	if winter != "2026-03-01T14:00:00Z" || summer != "2026-03-08T13:00:00Z" {
		t.Fatalf("9:00 New York around DST: %s, %s", winter, summer)
	}
	expr, err = ParseCron("0 9 * * *", "America/Sao_Paulo")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got := expr.Next(mustTime(t, "2026-10-08T13:00:00Z")).UTC().Format(time.RFC3339); got != "2026-10-09T12:00:00Z" {
		t.Fatalf("9:00 Sao Paulo = %s, want 2026-10-09T12:00:00Z", got)
	}
}

func TestParseCronRejectsBadInput(t *testing.T) {
	for _, tc := range []struct{ rule, tz, field string }{
		{"* * *", "", fieldCron},
		{"61 * * * *", "", fieldCron},
		{"* * * * * *", "", fieldCron}, // seconds field is not part of the dialect
		{"@sometimes", "", fieldCron},
		{"* * * * *", "Mars/Olympus", fieldTimezone},
		{"TZ=UTC", "", fieldCron},
		{"CRON_TZ=UTC * * * * *", "", fieldCron},
	} {
		_, err := ParseCron(tc.rule, tc.tz)
		var v *schedule.ValidationError
		if !errors.As(err, &v) || v.Field != tc.field {
			t.Fatalf("ParseCron(%q, %q) = %v, want a %s validation error", tc.rule, tc.tz, err, tc.field)
		}
	}
}

// firingDays returns the weekdays a rule for midnight fires on.
func firingDays(t *testing.T, weekdays string) string {
	t.Helper()
	rule := "0 0 * * " + weekdays
	expr, err := ParseCron(rule, "")
	if err != nil {
		t.Fatalf("%q: %v", rule, err)
	}
	days := make([]string, 0, 7)
	saturday := mustTime(t, "2026-12-26T23:59:59Z")
	for slot := expr.Next(saturday); slot.Before(saturday.AddDate(0, 0, 7)); slot = expr.Next(slot) {
		days = append(days, slot.Weekday().String()[:3])
	}
	return strings.Join(days, " ")
}

// Crontab calls Sunday both 0 and 7.
func TestParseCronAcceptsSevenAsSunday(t *testing.T) {
	const everyDay = "Sun Mon Tue Wed Thu Fri Sat"
	for weekdays, want := range map[string]string{
		"7":       "Sun",
		"0,7":     "Sun",
		"3,7":     "Sun Wed",
		"7,":      "Sun",
		"5-7":     "Sun Fri Sat",
		"fri-7":   "Sun Fri Sat",
		"SUN-7":   everyDay,
		"0-7":     everyDay,
		"1-7":     everyDay,
		"7-7":     "Sun",
		"1-3,6-7": "Sun Mon Tue Wed Sat",
		// A step counts from the first day of its range, so Sunday is only in
		// the ranges that reach it.
		"1-7/2": "Sun Mon Wed Fri",
		"2-7/2": "Tue Thu Sat",
		"1-7/6": "Sun Mon",
		"1-7/9": "Mon",
		"7/2":   "Sun",
		"07":    "Sun",
		// These hold a 7 that names no day, or none, and mean what they did.
		"*/7": "Sun",
		"5/1": "Fri Sat",
		"0":   "Sun",
		"5-6": "Fri Sat",
		"*":   everyDay,
	} {
		if got := firingDays(t, weekdays); got != want {
			t.Errorf("day of week %q fires on %q, want %q", weekdays, got, want)
		}
	}
}

func TestParseCronRejectsMistakesAroundSeven(t *testing.T) {
	for _, rule := range []string{
		"0 0 * * 8", "0 0 * * 5-8", "0 0 * * 7-2", "0 0 * * x-7", "0 0 * * 7/0", "0 0 * * 7/x",
		"0 0 * * 1-7/0", "0 0 * * 1-7/2/2", "0 0 * * 1-7-7", "0 0 * * -7", "0 0 * 7", "0 0 * * 7 7",
	} {
		var v *schedule.ValidationError
		if _, err := ParseCron(rule, ""); !errors.As(err, &v) || v.Field != fieldCron {
			t.Errorf("ParseCron(%q) = %v, want a %s validation error", rule, err, fieldCron)
		}
	}
	// A 7 elsewhere is no Sunday.
	expr, err := ParseCron("7 7 7 7 *", "")
	if err != nil {
		t.Fatal(err)
	}
	if got := expr.Next(mustTime(t, "2026-01-01T00:00:00Z")).Format(time.RFC3339); got != "2026-07-07T07:07:00Z" {
		t.Fatalf("7 in the other fields: %s", got)
	}
}
