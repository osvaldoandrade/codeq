package raft

import (
	"errors"
	"fmt"

	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// ErrNotLeader is in the chain of every write this node refused because it
// does not lead the group.
var ErrNotLeader = errors.New("raft: not leader")

// errClosing refuses a write that arrives while the DB closes.
var errClosing = errors.New("raft: db closing")

// ApplyError is a replicated write that failed. Code says whether the write
// can still take effect, which decides what may be done with it:
//
//   - domain.ErrLeaderUnavailable: the write never entered the log of this
//     node. It was not applied and never will be, so it can be sent again,
//     here or to the new leader.
//   - domain.ErrOutcomeUnknown: the write is in the log of this node. The
//     next leader may commit it or drop it, and this node will not know in
//     time to tell its caller.
//
// errors.Is and errors.As see both Code and Cause.
type ApplyError struct {
	Code  *domain.Error
	Cause error
}

func (e *ApplyError) Error() string { return e.Cause.Error() + " (" + e.Code.Code + ")" }

// Unwrap exposes the code and the cause.
func (e *ApplyError) Unwrap() []error { return []error{e.Code, e.Cause} }

// notWritten reports a write that never entered the log.
func notWritten(cause error) error {
	return &ApplyError{Code: domain.ErrLeaderUnavailable, Cause: cause}
}

// outcomeUnknown reports a write that entered the log and whose fate this
// node does not know.
func outcomeUnknown(cause error) error {
	return &ApplyError{Code: domain.ErrOutcomeUnknown, Cause: cause}
}

// applyResult waits for a raft.Apply and returns nil once the entry is
// committed and applied here, or an ApplyError.
//
// The index of the future tells the two failures apart. hashicorp/raft gives
// an entry its index when the leader loop appends it to the log of this node,
// so a failed future without an index belongs to a write that was never
// appended: the node does not lead, the leadership is being transferred, the
// leader loop did not take the entry within the apply timeout, or Raft has
// shut down. A failed future with an index belongs to an entry that is in the
// log and may still be committed.
func applyResult(f hraft.ApplyFuture) error {
	if err := f.Error(); err != nil {
		if errors.Is(err, hraft.ErrNotLeader) {
			err = ErrNotLeader
		} else {
			err = fmt.Errorf("raft apply: %w", err)
		}
		if f.Index() == 0 {
			return notWritten(err)
		}
		return outcomeUnknown(err)
	}
	// The entry is committed. When this node could not apply it, the others
	// did, and this one applies it when it replays its log.
	if err, failed := f.Response().(error); failed && err != nil {
		return outcomeUnknown(err)
	}
	return nil
}
