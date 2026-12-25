package task

import (
	"slices"
	"time"
	"unicode/utf8"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// This file holds the rules of the attempt log (ADR 0020). The log is a part
// of the stored task, which every claim, heartbeat and requeue writes again,
// so both its length and its texts are bounded.

const (
	// AttemptLogSize is how many attempts a task remembers.
	AttemptLogSize = 10
	// AttemptErrorBytes is where the error of a logged attempt is cut. The
	// task itself keeps the whole text of its last error.
	AttemptErrorBytes = 1024
)

// ReasonUndelivered is the error of an attempt that the server took back
// because the claim did not reach its worker.
const ReasonUndelivered = "UNDELIVERED"

// EndAttempt describes the delivery in hand of t, which ends with outcome.
// Call it before anything about t changes: undoing a delivery changes its
// number, and requeueing the task takes its worker off. what is the error, in
// the words of the worker if it had any. A task that nobody holds has no
// delivery in hand: the zero Attempt stands for that.
func EndAttempt(t *domain.Task, outcome domain.AttemptOutcome, what string) domain.Attempt {
	if t.Status != domain.StatusInProgress {
		return domain.Attempt{}
	}
	return domain.Attempt{N: t.Attempts, WorkerID: t.WorkerID, ClaimedAt: t.ClaimedAt, Outcome: outcome, Error: cut(what, AttemptErrorBytes)}
}

// OutcomeOf returns how the attempt ended whose task ends with status.
func OutcomeOf(status domain.TaskStatus) domain.AttemptOutcome {
	switch status {
	case domain.StatusFailed:
		return domain.AttemptFailed
	case domain.StatusCancelled:
		return domain.AttemptCancelled
	default:
		return domain.AttemptCompleted
	}
}

// LogAttempt adds an attempt that ended at the given time to the log of t, and
// drops the oldest ones above AttemptLogSize. The zero Attempt adds nothing.
func LogAttempt(t *domain.Task, ended domain.Attempt, at time.Time) {
	if ended.Outcome == "" {
		return
	}
	ended.EndedAt = at
	kept := t.AttemptLog
	if over := len(kept) + 1 - AttemptLogSize; over > 0 {
		kept = kept[over:]
	}
	t.AttemptLog = append(slices.Clip(kept), ended)
}

// RunTime is how long the worker of t had it when the worker ended the delivery at
// the given time, with a result or a nack. t is the task as that left it. It
// reports false when t does not tell when it was claimed, as in a cluster that
// keeps no attempt log yet.
func RunTime(t *domain.Task, ended time.Time) (time.Duration, bool) {
	// A task with an absolute deadline is deleted with its result, and t still
	// says who had it. Any other has the delivery in its log.
	claimed := t.ClaimedAt
	if n := len(t.AttemptLog); claimed == nil && n > 0 && t.AttemptLog[n-1].EndedAt.Equal(t.UpdatedAt) {
		claimed = t.AttemptLog[n-1].ClaimedAt
	}
	if claimed == nil {
		return 0, false
	}
	return max(ended.Sub(*claimed), 0), true
}

// cut returns the first bytes of s, limit at most, without splitting a
// character.
func cut(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	end := limit
	for end > limit-utf8.UTFMax && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}
