package task

import (
	"errors"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func TestAttemptsSpent(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name                       string
		attempts, own, serverLimit int
		want                       bool
	}{
		{"first of three deliveries", 1, 3, 5, false},
		{"last of three deliveries", 3, 3, 5, true},
		{"more deliveries than the limit, counted by an older release", 4, 3, 5, true},
		{"the limit of the task wins over a lower one of the server", 3, 5, 2, false},
		{"no limit of its own, below the server's", 1, 0, 2, false},
		{"no limit of its own, at the server's", 2, 0, 2, true},
		{"a negative limit is no limit", 1, -1, 2, false},
		{"no limit anywhere means one delivery", 1, 0, 0, true},
		{"one delivery is guaranteed", 0, 0, 0, false},
	} {
		task := &domain.Task{Attempts: tt.attempts, MaxAttempts: tt.own}
		if got := AttemptsSpent(task, Limits{MaxAttempts: tt.serverLimit}); got != tt.want {
			t.Errorf("%s: AttemptsSpent = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestUndoDelivery(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name                        string
		attempts, deferrals, own    int
		serverLimit                 int
		undone                      bool
		wantAttempts, wantDeferrals int
	}{
		{"first delivery given back", 1, 0, 0, 0, true, 0, 1},
		{"a later delivery keeps the ones before it", 3, 4, 0, 0, true, 2, 5},
		{"attempts never go below zero", 0, 0, 0, 0, true, 0, 1},
		{"last deferral of the task", 1, 1, 2, 0, true, 0, 2},
		{"past the limit of the task", 1, 2, 2, 0, false, 1, 2},
		{"past the limit of the server", 1, 7, 0, 7, false, 1, 7},
		{"the limit of the task wins over a lower one of the server", 1, 7, 10, 7, true, 0, 8},
		{"the limit of the task wins over a higher one of the server", 1, 1, 1, 7, false, 1, 1},
		{"past the default limit", 2, DefaultMaxDeferrals, 0, 0, false, 2, DefaultMaxDeferrals},
		{"a negative limit is no limit, so the default holds", 2, DefaultMaxDeferrals, -1, -1, false, 2, DefaultMaxDeferrals},
	} {
		task := &domain.Task{Attempts: tt.attempts, Deferrals: tt.deferrals, MaxDeferrals: tt.own}
		undone := UndoDelivery(task, Limits{MaxDeferrals: tt.serverLimit})
		if undone != tt.undone || task.Attempts != tt.wantAttempts || task.Deferrals != tt.wantDeferrals {
			t.Errorf("%s: undone=%v attempts=%d deferrals=%d, want %v %d %d", tt.name, undone, task.Attempts, task.Deferrals, tt.undone, tt.wantAttempts, tt.wantDeferrals)
		}
	}
}

func TestReturnedDeferrals(t *testing.T) {
	t.Parallel()
	if got := (Returned{}).Deferrals(); got != 0 {
		t.Errorf("without a task: %d deferrals, want 0", got)
	}
	if got := (Returned{Task: &domain.Task{Deferrals: 3}}).Deferrals(); got != 3 {
		t.Errorf("%d deferrals, want 3", got)
	}
}

// TestReturnedStatus: the words are answers of the HTTP API and of the worker stream.
func TestReturnedStatus(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		returned Returned
		// want is the status, and the one after a defer.
		want string
	}{
		{Returned{}, "requeued requeued"},
		{Returned{Deferred: true}, "requeued deferred"},
		{Returned{DeadLettered: true}, "dlq dlq"},
		{Returned{Cancelled: true}, "cancelled cancelled"},
	} {
		if got := tt.returned.Status() + " " + tt.returned.DeferStatus(); got != tt.want {
			t.Errorf("%+v: %s, want %s", tt.returned, got, tt.want)
		}
	}
}

// TestALeaseTextIsTheSameAfterTheWayThroughATime: a worker stream gets the time, and
// what the server learns from it has to match the text in the store.
func TestALeaseTextIsTheSameAfterTheWayThroughATime(t *testing.T) {
	west := time.FixedZone("west", -3*60*60)
	for want, until := range map[string]time.Time{
		"2026-12-28T10:03:00Z":           time.Date(2026, 12, 28, 10, 3, 0, 0, time.UTC),
		"2026-12-28T10:03:00.5Z":         time.Date(2026, 12, 28, 7, 3, 0, 500_000_000, west),
		"2026-12-28T10:03:00.000000001Z": time.Date(2026, 12, 28, 10, 3, 0, 1, time.UTC),
	} {
		text := LeaseText(until)
		if text != want {
			t.Errorf("the lease until %v is %q, want %q", until, text, want)
		}
		again, err := time.Parse(time.RFC3339, text)
		if err != nil || !again.Equal(until) || LeaseText(again) != text {
			t.Errorf("%q is read as %v (%v), whose text is %q", text, again, err, LeaseText(again))
		}
	}
}

func TestSameDelivery(t *testing.T) {
	t.Parallel()
	claimed := domain.Task{Attempts: 2, Deferrals: 1, LeaseUntil: "2026-01-01T00:01:00Z"}
	for name, tt := range map[string]struct {
		change func(*domain.Task)
		want   bool
	}{
		"untouched":                {func(*domain.Task) {}, true},
		"progress was reported":    {func(t *domain.Task) { t.Progress = []byte(`1`) }, true},
		"claimed again":            {func(t *domain.Task) { t.Attempts++ }, false},
		"deferred, claimed again":  {func(t *domain.Task) { t.Deferrals++ }, false},
		"requeued, claimed again":  {func(t *domain.Task) { t.LeaseUntil = "2026-01-01T00:05:00Z" }, false},
		"its holder sent a signal": {func(t *domain.Task) { t.LeaseUntil = "2026-01-01T00:02:00Z" }, false},
	} {
		stored := claimed
		tt.change(&stored)
		if got := SameDelivery(&stored, &claimed); got != tt.want {
			t.Errorf("%s: SameDelivery = %v, want %v", name, got, tt.want)
		}
	}
}

// TestSubmitterMay: the lease of the holder may have run out, as long as the
// task was not taken back.
func TestSubmitterMay(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		task   domain.Task
		worker string
		want   error
	}{
		"its holder":                      {domain.Task{Status: domain.StatusInProgress, WorkerID: "w"}, "w", nil},
		"its holder, the lease ran out":   {domain.Task{Status: domain.StatusInProgress, WorkerID: "w", LeaseUntil: "2000-01-01T00:00:00Z"}, "w", nil},
		"another worker":                  {domain.Task{Status: domain.StatusInProgress, WorkerID: "w"}, "v", domain.ErrNotLeaseOwner},
		"a caller without a worker ID":    {domain.Task{Status: domain.StatusInProgress, WorkerID: "w"}, "", domain.ErrNotLeaseOwner},
		"taken back":                      {domain.Task{Status: domain.StatusPending}, "w", domain.ErrTaskNotInProgress},
		"finished":                        {domain.Task{Status: domain.StatusCompleted}, "w", domain.ErrTaskNotInProgress},
		"finished, by a different worker": {domain.Task{Status: domain.StatusFailed, WorkerID: "w"}, "v", domain.ErrTaskNotInProgress},
	} {
		if got := SubmitterMay(&tt.task, tt.worker); !errors.Is(got, tt.want) {
			t.Errorf("%s: %v, want %v", name, got, tt.want)
		}
	}
}
