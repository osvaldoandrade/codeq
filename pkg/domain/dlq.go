package domain

// ErrInvalidRequeueLimit rejects a bulk requeue limit outside the bounds the
// scheduler accepts.
var ErrInvalidRequeueLimit = ErrInvalidRequest.Withf("invalid 'limit' (use 1 to 1000)")

// ErrCleanupBeforeInFuture rejects an administrative cleanup whose cutoff is
// later than now: retention ends by the clock, not by request.
var ErrCleanupBeforeInFuture = ErrInvalidRequest.Withf("invalid 'before' (must not be in the future)")

// DLQRequeue is the outcome of one bulk requeue of a dead-letter queue.
// Requeued counts the tasks moved back to the ready queue by this call.
// Remaining reports that the dead-letter queue still holds entries, so a
// caller drains it by repeating the call until Remaining is false.
type DLQRequeue struct {
	Requeued  int  `json:"requeued"`
	Remaining bool `json:"remaining"`
}
