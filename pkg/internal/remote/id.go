package remote

import "github.com/google/uuid"

// NewID returns the ID under which a client sends a create or a publish, so that it can
// send it again. It is a UUID of version 7, as the server gives them: the store of the
// server keeps tasks in the order of their IDs, and those that were created one after the
// other lie side by side there.
func NewID() string { return uuid.Must(uuid.NewV7()).String() }
