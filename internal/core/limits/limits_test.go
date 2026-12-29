package limits

import (
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

var (
	now  = time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	some = Limits{
		MaxBodyBytes: 1000, MaxDelaySeconds: 60, MaxLeaseSeconds: 30, MaxCreateBatch: 5, MaxResultBatch: 4, MaxClaimBatch: 3,
		MinScheduleIntervalSeconds: 60,
		MaxReadyPerStream:          8, MaxQueuedPerQueue: 200, MaxSchedulesPerTenant: 6, MaxTopicsPerTenant: 7, MaxSubscriptionsPerTopic: 9,
	}
)

// TestEachLimit: the value at the limit passes, the next one is refused with
// the code of its kind and a message that names the value, the limit and the
// setting.
func TestEachLimit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		at    error
		over  error
		want  *domain.Error
		names []string
	}{
		{"body", some.Body(1000), some.Body(1001), domain.ErrPayloadTooLarge, []string{"1000 bytes"}},
		{"delaySeconds", some.Delay(60, time.Time{}, now), some.Delay(61, time.Time{}, now), domain.ErrInvalidRequest, []string{"'delaySeconds' is 61", "60", "limits.maxDelaySeconds"}},
		{"runAt", some.Delay(0, now.Add(time.Minute), now), some.Delay(0, now.Add(time.Minute+time.Nanosecond), now), domain.ErrInvalidRequest, []string{"'runAt'", "60", "limits.maxDelaySeconds"}},
		{"leaseSeconds", some.ClaimLease(30), some.ClaimLease(31), domain.ErrInvalidRequest, []string{"'leaseSeconds' is 31", "30", "limits.maxLeaseSeconds"}},
		{"extendSeconds", some.ExtendLease(30), some.ExtendLease(31), domain.ErrInvalidRequest, []string{"'extendSeconds' is 31", "30", "limits.maxLeaseSeconds"}},
		{"batch create", some.CreateBatch(5), some.CreateBatch(6), domain.ErrInvalidRequest, []string{"6 tasks", "5", "limits.maxCreateBatch"}},
		{"batch of results", some.ResultBatch(4), some.ResultBatch(5), domain.ErrInvalidRequest, []string{"5 results", "4", "limits.maxResultBatch"}},
		{"batch claim", some.ClaimBatch(3), some.ClaimBatch(4), domain.ErrInvalidRequest, []string{"'count' is 4", "3", "limits.maxClaimBatch"}},
		{"schedule interval", some.ScheduleInterval(time.Minute), some.ScheduleInterval(59 * time.Second), domain.ErrInvalidRequest, []string{"59 seconds apart", "60", "limits.minScheduleIntervalSeconds"}},
		// These are given what is there already, so one less than the limit
		// leaves room for the new one.
		{"open readys", some.Ready(7), some.Ready(8), domain.ErrRateLimited, []string{"8", "limits.maxReadyPerStream"}},
		{"waiting tasks", some.Task(199), some.Task(200), domain.ErrQueueFull, []string{"200", "limits.maxQueuedPerQueue"}},
		{"waiting tasks after the quota was lowered", some.Task(0), some.Task(350), domain.ErrQueueFull, []string{"350 tasks", "200", "limits.maxQueuedPerQueue"}},
		{"schedules", some.Schedule(5), some.Schedule(6), domain.ErrQuotaExceeded, []string{"6 schedules", "limits.maxSchedulesPerTenant"}},
		{"topics", some.Topic(6), some.Topic(7), domain.ErrQuotaExceeded, []string{"7 topics", "limits.maxTopicsPerTenant"}},
		{"subscriptions", some.Subscription(8), some.Subscription(9), domain.ErrQuotaExceeded, []string{"9 subscriptions", "limits.maxSubscriptionsPerTopic"}},
	} {
		if tc.at != nil {
			t.Errorf("%s: the value at the limit is refused: %v", tc.name, tc.at)
		}
		if !errors.Is(tc.over, tc.want) {
			t.Errorf("%s: over the limit = %v, want %s", tc.name, tc.over, tc.want.Code)
			continue
		}
		for _, part := range tc.names {
			if !strings.Contains(tc.over.Error(), part) {
				t.Errorf("%s: %q does not name %q", tc.name, tc.over, part)
			}
		}
	}
}

// Values that ask for nothing, or for the default, are no business of a limit.
func TestSmallValuesPass(t *testing.T) {
	t.Parallel()
	for name, err := range map[string]error{
		"no delay":        some.Delay(0, time.Time{}, now),
		"negative delay":  some.Delay(-1, time.Time{}, now),
		"runAt long ago":  some.Delay(0, now.AddDate(-10, 0, 0), now),
		"default lease":   some.ClaimLease(0),
		"negative extend": some.ExtendLease(-5),
		"empty body":      some.Body(0),
		"empty batch":     some.CreateBatch(0),
	} {
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestTheZeroValueLimitsNothing(t *testing.T) {
	t.Parallel()
	var none Limits
	for name, err := range map[string]error{
		"body":    none.Body(math.MaxInt64),
		"delay":   none.Delay(math.MaxInt, now.AddDate(100, 0, 0), now),
		"claim":   none.ClaimLease(math.MaxInt),
		"extend":  none.ExtendLease(math.MaxInt),
		"create":  none.CreateBatch(math.MaxInt),
		"results": none.ResultBatch(math.MaxInt),
		"claims":  none.ClaimBatch(math.MaxInt),
		"slots":   none.ScheduleInterval(time.Nanosecond),

		"readys":        none.Ready(math.MaxInt64),
		"tasks":         none.Task(math.MaxInt64),
		"schedules":     none.Schedule(math.MaxInt64),
		"topics":        none.Topic(math.MaxInt64),
		"subscriptions": none.Subscription(math.MaxInt64),
	} {
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A request within the limits pays no allocation for the checks.
func TestChecksDoNotAllocate(t *testing.T) {
	if allocs := testing.AllocsPerRun(100, func() {
		if some.Body(10) != nil || some.Delay(5, time.Time{}, now) != nil || some.ClaimLease(5) != nil || some.CreateBatch(1) != nil ||
			some.Task(1) != nil || some.Ready(1) != nil {
			t.Fatal("refused")
		}
	}); allocs != 0 {
		t.Fatalf("%v allocations, want none", allocs)
	}
}

func TestVisibleAt(t *testing.T) {
	clock := func() time.Time { return now }
	later := now.Add(30 * time.Second)
	for name, tc := range map[string]struct {
		delay int
		runAt time.Time
		want  time.Time
	}{
		"at once":                  {},
		"a negative delay is none": {delay: -5},
		"a delay":                  {delay: 30, want: later},
		"a time":                   {runAt: later, want: later},
		"the time wins":            {delay: 5, runAt: later, want: later},
		"a time that has passed":   {delay: 5, runAt: now.Add(-time.Hour), want: now.Add(-time.Hour)},
	} {
		if got, err := some.VisibleAt(tc.delay, tc.runAt, clock); err != nil || !got.Equal(tc.want) {
			t.Errorf("%s: %v, %v; want %v", name, got, err, tc.want)
		}
	}
	for name, tc := range map[string]struct {
		delay int
		runAt time.Time
	}{
		"a delay over the limit":                     {delay: 61},
		"a time over the limit":                      {runAt: now.Add(2 * time.Minute)},
		"a delay over the limit, though a time wins": {delay: 61, runAt: later},
	} {
		if got, err := some.VisibleAt(tc.delay, tc.runAt, clock); !errors.Is(err, domain.ErrInvalidRequest) || !got.IsZero() {
			t.Errorf("%s: %v, %v", name, got, err)
		}
	}
}
