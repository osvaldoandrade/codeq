package task

import "github.com/osvaldoandrade/codeq/pkg/domain"

// This file holds the rules of delivery accounting (ADR 0016).
//
// The attempts of a task are its deliveries: a claim adds one when it
// commits, and nothing else adds to them. A nack and an expired lease only
// compare them with the limit.

// Limits are the bounds of the server for a task that sets none of its own.
type Limits struct {
	MaxAttempts int
}

// AttemptsSpent reports whether t has had its last delivery: one that fails
// now dead-letters it. A task is delivered at least once, whatever its limit
// says.
func AttemptsSpent(t *domain.Task, limits Limits) bool {
	return t.Attempts >= firstPositive(t.MaxAttempts, limits.MaxAttempts, 1)
}

// firstPositive returns the first value above zero, or zero when there is
// none.
func firstPositive(values ...int) int {
	for _, v := range values {
		if v > 0 {
			return v
		}
	}
	return 0
}
