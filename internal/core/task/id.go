package task

import "github.com/google/uuid"

// NewID returns the ID of a task, or of a message, whose client has given none. It is a
// UUID of version 7: it begins with the time, and sorts behind every ID that this process
// has made before.
//
// The store keeps its tasks in the order of their IDs. So tasks that were created one after
// the other lie side by side, and whoever needs many of them gets several out of each block
// of the disk: a worker that claims from a long backlog, or the retention, which removes
// them in about the same order. With random IDs each of them is a read of its own.
func NewID() string { return uuid.Must(uuid.NewV7()).String() }
