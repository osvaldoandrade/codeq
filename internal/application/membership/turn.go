package membership

import "context"

// Turn lets one thing run at a time on this node: a change of the members, or a
// round of asking them for the cluster record, which must not come between the
// check of a new member and its first vote. The other nodes need none of it,
// because both are the business of the node that leads the first group.
type Turn struct {
	taken chan struct{}
}

// NewTurn returns a turn that nobody has.
func NewTurn() *Turn { return &Turn{taken: make(chan struct{}, 1)} }

// Take waits for the turn, for as long as the context lasts.
func (t *Turn) Take(ctx context.Context) error {
	select {
	case t.taken <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Try takes the turn when nobody has it.
func (t *Turn) Try() bool {
	select {
	case t.taken <- struct{}{}:
		return true
	default:
		return false
	}
}

// End gives the turn back.
func (t *Turn) End() { <-t.taken }
