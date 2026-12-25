package upcoming

import (
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

var accepted Refusal

// The limits are written as numbers here, as ADR 0017 and the announcement
// give them, so a constant that drifts from them fails.
func TestSizesDelaysAndLeases(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ got, want Refusal }{
		"body of 1 MiB":             {BodyTooLarge(1048576), accepted},
		"body of 1 MiB and a byte":  {BodyTooLarge(1048577), Refusal{"body", "1048577 bytes", "1048576 bytes"}},
		"empty body":                {BodyTooLarge(0), accepted},
		"batch of 100 items":        {BatchTooLarge(100, MaxBatchItems), accepted},
		"batch of 101 items":        {BatchTooLarge(101, MaxBatchItems), Refusal{"batch", "101 items", "100 items"}},
		"claim of 10 tasks":         {BatchTooLarge(10, MaxBatchClaims), accepted},
		"claim of 11 tasks":         {BatchTooLarge(11, MaxBatchClaims), Refusal{"batch", "11 items", "10 items"}},
		"lease of 12 hours":         {LeaseTooLong(43200), accepted},
		"lease of 12 hours and 1 s": {LeaseTooLong(43201), Refusal{"lease", "43201 seconds", "43200 seconds"}},
		"no lease, so the default":  {LeaseTooLong(0), accepted},
		"negative lease":            {LeaseTooLong(-1), accepted},
		"delay of 30 days":          {DelayTooLong(2592000, time.Time{}), accepted},
		"delay of 30 days and 1 s":  {DelayTooLong(2592001, time.Time{}), Refusal{"delay", "2592001 seconds", "2592000 seconds"}},
		"no delay":                  {DelayTooLong(0, time.Time{}), accepted},
		// So many seconds overflow a time.Duration, which would make them few.
		"largest lease": {LeaseTooLong(math.MaxInt), Refusal{"lease", strconv.Itoa(math.MaxInt) + " seconds", "43200 seconds"}},
		"largest delay": {DelayTooLong(math.MaxInt, time.Time{}), Refusal{"delay", strconv.Itoa(math.MaxInt) + " seconds", "2592000 seconds"}},
	} {
		if tc.got != tc.want {
			t.Errorf("%s: %+v, want %+v", name, tc.got, tc.want)
		}
	}
}

func TestDelayTooLongMeasuresRunAtFromNow(t *testing.T) {
	t.Parallel()
	const day = 24 * time.Hour
	now := time.Now()
	for name, tc := range map[string]struct {
		delaySeconds int
		runAt        time.Time
		refused      bool
	}{
		"in the past":                           {0, now.Add(-90 * day), false},
		"a minute short of 30 days":             {0, now.Add(30*day - time.Minute), false},
		"a minute past 30 days":                 {0, now.Add(30*day + time.Minute), true},
		"further than a time.Duration reaches":  {0, time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC), true},
		"soon, next to a delaySeconds too long": {2592001, now.Add(time.Minute), true},
	} {
		got := DelayTooLong(tc.delaySeconds, tc.runAt)
		if (got.Kind == KindDelay) != tc.refused || (got == accepted) == tc.refused {
			t.Errorf("runAt %s: %+v, want refused=%v", name, got, tc.refused)
		}
	}

	seconds, unit, _ := strings.Cut(DelayTooLong(0, now.Add(31*day)).Value, " ")
	if n, err := strconv.Atoi(seconds); err != nil || unit != "seconds" || n < 31*24*3600-60 || n > 31*24*3600 {
		t.Errorf("a runAt 31 days ahead is logged as %s %s", seconds, unit)
	}
}

func TestCommandInvalidFollowsTheTaskIDRule(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"SYNC", "generate_master", "cf-logs", "7", "a.b:c@d+e-f_g", strings.Repeat("x", 200)} {
		if got := CommandInvalid(domain.Command(name)); got != accepted {
			t.Errorf("%q: %+v, want it accepted", name, got)
		}
	}
	for _, name := range []string{"reports/daily", " SYNC", "SYNC ", "-sync", "_sync", "send mail", "enviar-notificação", "a\x00b"} {
		if got, want := CommandInvalid(domain.Command(name)), (Refusal{"command", name, commandRule}); got != want {
			t.Errorf("%q: %+v, want %+v", name, got, want)
		}
	}
	// This release refuses a blank command, so it is not news.
	for _, name := range []string{"", " \t"} {
		if got := CommandInvalid(domain.Command(name)); got != accepted {
			t.Errorf("blank command %q reported: %+v", name, got)
		}
	}
	// A long name is cut in the log and its length kept: the length is why
	// v0.6.0 refuses it.
	got := CommandInvalid(domain.Command(strings.Repeat("x", 201)))
	if want := (Refusal{"command", strings.Repeat("x", 128) + "... (201 bytes)", commandRule}); got != want {
		t.Errorf("201 characters: %+v, want %+v", got, want)
	}
}
