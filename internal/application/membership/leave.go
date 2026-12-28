package membership

import (
	"context"
	"errors"
	"sync"
)

// Left says what became of the groups of a node that stops.
type Left struct {
	// To are the nodes that have taken groups over, and Moved how many groups.
	To    []string
	Moved int
	// Kept are the groups that the node still leads, and Why what kept them there.
	Kept []int
	Why  error
}

// NobodyError reports that no other node could take over the groups of one that
// stops: it has no other voter, or none of them answers.
type NobodyError struct{}

func (*NobodyError) Error() string { return "no other member votes and answers" }

// Leave gives every group that this node leads to one other node, because this one
// stops. The groups go at the same time. What the best node cannot take goes to the
// next one.
func (h Handover) Leave(ctx context.Context, reason string) Left {
	own, err := h.Groups.View(ctx)
	if err != nil {
		return Left{Why: err}
	}
	left := Left{Kept: own.Led()}
	if len(left.Kept) == 0 {
		return left
	}
	left.Why = &NobodyError{}
	for _, heir := range own.Heirs() {
		if len(left.Kept) == 0 || ctx.Err() != nil {
			break
		}
		var moved int
		if moved, left.Kept, left.Why = h.giveAll(ctx, left.Kept, heir, reason); moved > 0 {
			left.To, left.Moved = append(left.To, heir), left.Moved+moved
		}
	}
	return left
}

// giveAll gives groups to a node at the same time. It returns how many have arrived
// there, and which ones this node still leads and why. The two can be less than all of
// them: a group whose transfer has not arrived may elect any node.
func (h Handover) giveAll(ctx context.Context, groups []int, node, reason string) (moved int, kept []int, why error) {
	failed := make([]error, len(groups))
	var gives sync.WaitGroup
	for i, group := range groups {
		gives.Go(func() { failed[i] = h.Give(ctx, group, node, reason) })
	}
	gives.Wait()
	for i, group := range groups {
		switch {
		case failed[i] == nil:
			moved++
		case h.Groups.Leader(group) == h.Groups.Self():
			kept, why = append(kept, group), errors.Join(why, failed[i])
		}
	}
	return moved, kept, why
}
