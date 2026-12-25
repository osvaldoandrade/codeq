package domain

import "time"

// QueuePause says whether a queue is paused, and since when, by whom and why.
// While it is, no task of the queue is claimed. Everything else goes on: tasks
// are created, delayed ones become ready, and the ones in progress are
// finished or given back.
type QueuePause struct {
	Paused bool `json:"paused"`
	// The rest is set for a paused queue only.
	PausedAt *time.Time `json:"pausedAt,omitempty"`
	// PausedBy is the subject of the token that paused the queue.
	PausedBy    string `json:"pausedBy,omitempty"`
	PauseReason string `json:"pauseReason,omitempty"`
}

var (
	// ErrInvalidPurgeState rejects a purge of a state whose tasks cannot be
	// purged, or of no state at all.
	ErrInvalidPurgeState = ErrInvalidRequest.Withf("invalid 'state' (use ready, delayed or dlq)")
	// ErrInvalidPurgeLimit rejects a purge limit outside the bounds the server
	// accepts.
	ErrInvalidPurgeLimit = ErrInvalidRequest.Withf("invalid 'limit' (use 1 to 1000)")
)

// Purgeable reports whether the tasks of the state can be purged: the ones that
// wait can, and the ones a worker holds cannot.
func (s QueueState) Purgeable() bool {
	return s == QueueStateReady || s == QueueStateDelayed || s == QueueStateDLQ
}

// QueuePurge is the outcome of one purge of a queue. Purged counts the tasks
// this call removed. Remaining reports that the state it was asked to empty
// still holds entries, so a caller empties it by repeating the call until
// Remaining is false.
type QueuePurge struct {
	Purged    int  `json:"purged"`
	Remaining bool `json:"remaining"`
}
