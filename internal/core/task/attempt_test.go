package task

import (
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func TestEndAttemptDescribesTheDeliveryInHand(t *testing.T) {
	t.Parallel()
	claimed := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	task := &domain.Task{Status: domain.StatusInProgress, Attempts: 3, WorkerID: "w", ClaimedAt: &claimed}
	ended := EndAttempt(task, domain.AttemptNacked, "no disk")
	if ended.N != 3 || ended.WorkerID != "w" || !ended.ClaimedAt.Equal(claimed) || ended.Outcome != domain.AttemptNacked || ended.Error != "no disk" {
		t.Fatalf("the delivery in hand is %+v", ended)
	}
	// What happens to the task afterwards does not reach the attempt.
	UndoDelivery(task, Limits{})
	task.WorkerID, task.ClaimedAt = "", nil
	if ended.N != 3 || ended.WorkerID != "w" || ended.ClaimedAt == nil {
		t.Fatalf("the attempt followed the task: %+v", ended)
	}
}

// A task that ends while it waits, because somebody cancels it, has no delivery
// in hand. Its log keeps the attempts from before and gets none.
func TestATaskThatNobodyHoldsLogsNoAttempt(t *testing.T) {
	t.Parallel()
	before := []domain.Attempt{{N: 1, Outcome: domain.AttemptNacked}}
	for _, status := range []domain.TaskStatus{domain.StatusPending, domain.StatusCompleted, domain.StatusFailed, domain.StatusCancelled} {
		task := &domain.Task{Status: status, Attempts: 1, AttemptLog: before}
		if LogAttempt(task, EndAttempt(task, domain.AttemptCancelled, "withdrawn"), time.Now()); len(task.AttemptLog) != 1 || task.AttemptLog[0] != before[0] {
			t.Errorf("a %s task logs %+v", status, task.AttemptLog)
		}
	}
}

func TestOutcomeOfAResult(t *testing.T) {
	t.Parallel()
	for status, want := range map[domain.TaskStatus]domain.AttemptOutcome{
		domain.StatusCompleted: domain.AttemptCompleted, domain.StatusFailed: domain.AttemptFailed, domain.StatusCancelled: domain.AttemptCancelled,
	} {
		if got := OutcomeOf(status); got != want {
			t.Errorf("the attempt of a task that ends %s ends as %q, want %q", status, got, want)
		}
	}
}

func TestLogAttemptKeepsTheLastTen(t *testing.T) {
	t.Parallel()
	task := &domain.Task{Status: domain.StatusInProgress}
	at := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	for n := 1; n <= 23; n++ {
		task.Attempts = n
		before := task.AttemptLog
		LogAttempt(task, EndAttempt(task, domain.AttemptNacked, ""), at.Add(time.Duration(n)*time.Second))
		if want := min(n, AttemptLogSize); len(task.AttemptLog) != want {
			t.Fatalf("after %d attempts the log has %d entries, want %d", n, len(task.AttemptLog), want)
		}
		last := task.AttemptLog[len(task.AttemptLog)-1]
		if last.N != n || !last.EndedAt.Equal(at.Add(time.Duration(n)*time.Second)) {
			t.Fatalf("after %d attempts the last entry is %+v", n, last)
		}
		if first := task.AttemptLog[0].N; first != max(1, n-AttemptLogSize+1) {
			t.Fatalf("after %d attempts the first entry is attempt %d", n, first)
		}
		// Whoever still has the log from before sees what it had.
		for i, entry := range before {
			if entry.N != max(1, n-1-AttemptLogSize+1)+i {
				t.Fatalf("attempt %d changed the log it was added to: entry %d is %+v", n, i, entry)
			}
		}
	}
}

func TestErrorsInTheLogAreCutBetweenCharacters(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		text string
		want int
	}{
		{"", 0},
		{strings.Repeat("x", AttemptErrorBytes), AttemptErrorBytes},
		{strings.Repeat("x", AttemptErrorBytes+1), AttemptErrorBytes},
		{strings.Repeat("x", AttemptErrorBytes-1) + "é", AttemptErrorBytes - 1},
		{strings.Repeat("é", AttemptErrorBytes), AttemptErrorBytes},
		{strings.Repeat("\x80", 2*AttemptErrorBytes), AttemptErrorBytes - 4}, // not UTF-8 at all
	} {
		got := EndAttempt(&domain.Task{Status: domain.StatusInProgress}, domain.AttemptFailed, tt.text).Error
		if len(got) != tt.want || !strings.HasPrefix(tt.text, got) {
			t.Errorf("%d bytes were cut to %d, want %d", len(tt.text), len(got), tt.want)
		}
	}
}

func TestDeferralOutcome(t *testing.T) {
	t.Parallel()
	if got := (Deferral{DelaySeconds: 5, Reason: "no room"}).Outcome(); got != domain.AttemptDeferred {
		t.Errorf("a deferral ends as %q", got)
	}
	if got := (Deferral{Abandoned: true}).Outcome(); got != domain.AttemptAbandoned {
		t.Errorf("an abandon ends as %q", got)
	}
}

func TestRunTime(t *testing.T) {
	claimed := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	ended := claimed.Add(90 * time.Second)
	earlier := domain.Attempt{N: 1, ClaimedAt: &claimed, EndedAt: claimed.Add(time.Second), Outcome: domain.AttemptNacked}
	logged := domain.Attempt{N: 2, ClaimedAt: &claimed, EndedAt: ended, Outcome: domain.AttemptCompleted}
	for name, tc := range map[string]struct {
		task  domain.Task
		ended time.Time
		want  time.Duration
		known bool
	}{
		"a task that ended or went back": {domain.Task{UpdatedAt: ended, AttemptLog: []domain.Attempt{earlier, logged}}, ended, 90 * time.Second, true},
		"a task deleted with its result": {domain.Task{UpdatedAt: claimed, ClaimedAt: &claimed, AttemptLog: []domain.Attempt{earlier}}, ended, 90 * time.Second, true},
		"a clock that was set back":      {domain.Task{UpdatedAt: ended, AttemptLog: []domain.Attempt{logged}}, claimed.Add(-time.Second), 0, true},
		"no attempt log":                 {domain.Task{UpdatedAt: ended}, ended, 0, false},
		"a claim from before the log":    {domain.Task{UpdatedAt: ended, AttemptLog: []domain.Attempt{{N: 1, EndedAt: ended}}}, ended, 0, false},
		"a delivery that was not logged": {domain.Task{UpdatedAt: ended, AttemptLog: []domain.Attempt{earlier}}, ended, 0, false},
	} {
		if got, known := RunTime(&tc.task, tc.ended); got != tc.want || known != tc.known {
			t.Errorf("%s: %v, %v; want %v, %v", name, got, known, tc.want, tc.known)
		}
	}
}
