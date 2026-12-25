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

// QueuePurge is the outcome of one purge of a queue. Purged counts the tasks
// this call removed. Remaining reports that the state it was asked to empty
// still holds entries, so a caller empties it by repeating the call until
// Remaining is false.
type QueuePurge struct {
	Purged    int  `json:"purged"`
	Remaining bool `json:"remaining"`
}
