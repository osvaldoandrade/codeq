// Package task holds the task rules that do not depend on how tasks are
// stored or transported: priority bounds, where a new task waits, and when a
// replayed create still describes the same task.
package task

import "github.com/osvaldoandrade/codeq/pkg/domain"

// Priority bounds. A higher number is claimed first.
const (
	MinPriority = 0
	MaxPriority = 9
)

// NormalizePriority clamps p into [MinPriority, MaxPriority]. Storage keys
// encode the priority in one digit, so a value outside the range must never
// reach a key.
func NormalizePriority(p int) int {
	if p < MinPriority {
		return MinPriority
	}
	if p > MaxPriority {
		return MaxPriority
	}
	return p
}

// EnqueueLocation is where a newly created task waits: the delayed set when
// it is not yet visible, the pending queue otherwise.
func EnqueueLocation(delayed bool) domain.TaskLocation {
	if delayed {
		return domain.LocationDelayed
	}
	return domain.LocationPending
}

// AwaitsDelayedMove reports whether t still waits in the delayed set: PENDING
// and located there. Every writer of a delayed entry (delayed enqueue, nack,
// lease-expiry requeue) records LocationDelayed; a task without a location
// predates that field and keeps the original move.
func AwaitsDelayedMove(t *domain.Task) bool {
	if t.Status != domain.StatusPending {
		return false
	}
	return t.LastKnownLocation == "" || t.LastKnownLocation == domain.LocationDelayed
}

// AbsoluteReplayChanged reports whether a create that replays existing, a
// task with an absolute deadline, asks for a different task. Such a task's
// receipt is final, so a replay may confirm it but never alter it.
func AbsoluteReplayChanged(existing *domain.Task, cmd domain.Command, payload string) bool {
	return existing != nil && existing.ExpiresAt != nil && (existing.Command != cmd || existing.Payload != payload)
}
