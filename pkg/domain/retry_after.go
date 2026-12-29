package domain

import (
	"errors"
	"time"
)

// RetryAfter reports whether the request that failed with err can be sent again
// as it is, and how long to wait before that. It can when the server has said
// that nothing was written and the reason passes by itself: no leader, a token
// that could not be checked, a rate limit, a full queue, a full data volume.
// After ErrMemberNotReady the same request goes on where the last one stopped.
//
//	if wait, ok := domain.RetryAfter(err); ok {
//		// nothing has happened: the same request may succeed after wait
//	}
//
// It returns false for a request that the server refuses for good, and for one
// that may have been applied although it failed: ErrOutcomeUnknown,
// ErrLeaderForwardTimeout, ErrLeaderForwardInterrupted, ErrInternal, and every
// error without a code, such as a connection that broke. After
// ErrPublishIncomplete it is false as well, because the next request has to name
// the message.
func RetryAfter(err error) (wait time.Duration, ok bool) {
	var e *Error
	if errors.Is(err, ErrOutcomeUnknown) || !errors.As(err, &e) {
		return 0, false
	}
	// The server names a time only when the request can be sent again. That also
	// holds for a code that this release does not know.
	if e.RetryAfter > 0 {
		return e.RetryAfter, true
	}
	wait, ok = retryAfter[e.Code]
	return wait, ok
}

// retryAfter are the codes whose reason passes by itself, with the wait that
// the server names when it does not know a better one. A code that leaves the
// outcome unknown is never one of them: that would invite a blind repeat.
var retryAfter = map[string]time.Duration{
	ErrLeaderUnavailable.Code: time.Second,
	// For a client that has no other node to go to. One that knows the leader
	// goes there and need not wait.
	ErrNotLeader.Code:       time.Second,
	ErrAuthUnavailable.Code: time.Second,
	ErrRateLimited.Code:     time.Second,
	// The new member has to start, or to catch up with the log.
	ErrMemberNotReady.Code: 5 * time.Second,
	// Each task that a worker claims makes room for another.
	ErrQueueFull.Code: 5 * time.Second,
	// Space returns as workers drain the queue and cleanup and compaction
	// reclaim it: a hint, not a promise.
	ErrStorageCapacity.Code:        30 * time.Second,
	ErrAbsoluteExpiryCapacity.Code: 30 * time.Second,
}
