package membership

import (
	"fmt"
	"strings"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Every error of this package that reaches a client unwraps to the
// domain.Error the client gets for it: its code, with the text of the error as
// the message.

// InvalidMemberError reports a field of a member that cannot be stored.
type InvalidMemberError struct {
	Field   string
	Problem string
}

func (e *InvalidMemberError) Error() string { return "'" + e.Field + "' " + e.Problem }

// Unwrap gives the error the code domain.ErrInvalidRequest.
func (e *InvalidMemberError) Unwrap() error { return domain.ErrInvalidRequest.Withf("%s", e.Error()) }

// InvalidField names the refused field in the answer.
func (e *InvalidMemberError) InvalidField() string { return e.Field }

// RefusedError reports a node that cannot join. Reason is the typed error that
// says why: a build the cluster has moved past, a node of another cluster, an
// address that another node answers.
type RefusedError struct {
	ID     string
	Reason error
}

func (e *RefusedError) Error() string { return e.ID + " cannot join: " + e.Reason.Error() }

// Unwrap gives the error the code domain.ErrMemberRefused, and its reason.
func (e *RefusedError) Unwrap() []error {
	return []error{domain.ErrMemberRefused.Withf("%s", e.Error()), e.Reason}
}

// AddressConflictError refuses a member whose ID or address another entry of a
// group has already.
type AddressConflictError struct {
	ID   string
	Addr string
	// Holder is the member that is in the way, and Held its address.
	Holder string
	Held   string
	Group  int
}

func (e *AddressConflictError) Error() string {
	if e.ID == e.Holder {
		return fmt.Sprintf("%s is a member of group %d already, with the Raft address %s; to move it to %s, remove it and add it again",
			e.ID, e.Group, e.Held, e.Addr)
	}
	return fmt.Sprintf("the Raft address %s belongs to %s, a member of group %d", e.Addr, e.Holder, e.Group)
}

// Unwrap gives the error the code domain.ErrMemberRefused.
func (e *AddressConflictError) Unwrap() error { return domain.ErrMemberRefused.Withf("%s", e.Error()) }

// UndialableMemberError refuses a second member while the first one is known
// by an address that only it can use.
type UndialableMemberError struct {
	ID    string
	Addr  string
	Group int
}

func (e *UndialableMemberError) Error() string {
	return fmt.Sprintf("%s has the Raft address %s in group %d, which no other node can reach: "+
		"set its own entry in raft.peers to an address the others can dial, and restart it", e.ID, e.Addr, e.Group)
}

// Unwrap gives the error the code domain.ErrMemberRefused.
func (e *UndialableMemberError) Unwrap() error { return domain.ErrMemberRefused.Withf("%s", e.Error()) }

// RemovedMeanwhileError reports a member that somebody removed while it was
// being added.
type RemovedMeanwhileError struct {
	ID    string
	Group int
}

func (e *RemovedMeanwhileError) Error() string {
	return fmt.Sprintf("%s was removed from group %d while it was being added", e.ID, e.Group)
}

// Unwrap gives the error the code domain.ErrMemberRefused.
func (e *RemovedMeanwhileError) Unwrap() error { return domain.ErrMemberRefused.Withf("%s", e.Error()) }

// CatchingUpError reports a new member that does not have the log of a group
// yet. It stays a member without a vote and goes on; the same request picks up
// from there.
type CatchingUpError struct {
	ID     string
	Group  int
	Reason string
}

func (e *CatchingUpError) Error() string {
	return fmt.Sprintf("%s is a member without a vote and has not caught up with group %d yet: %s; repeat the request to go on waiting", e.ID, e.Group, e.Reason)
}

// Unwrap gives the error the code domain.ErrMemberNotReady.
func (e *CatchingUpError) Unwrap() error { return domain.ErrMemberNotReady.Withf("%s", e.Error()) }

// UnreachableError reports a new member that does not answer at the HTTP
// address it would be added with.
type UnreachableError struct {
	ID    string
	Addr  string
	Cause error
}

func (e *UnreachableError) Error() string {
	return fmt.Sprintf("%s does not answer at %s: %v", e.ID, e.Addr, e.Cause)
}

// Unwrap gives the error the code domain.ErrMemberNotReady, and its cause.
func (e *UnreachableError) Unwrap() []error {
	return []error{domain.ErrMemberNotReady.Withf("%s", e.Error()), e.Cause}
}

// QuorumError refuses a removal that would leave a group with too few voters
// that can confirm a write.
type QuorumError struct {
	ID    string
	Group int
	// Left is how many voters that can confirm a write would stay, and Needed
	// how many have to.
	Left, Needed int
	// Missing says of every other voter that would stay why it does not count.
	Missing []string
	// Forceable says that the group could go on with what is left, without a
	// voter to spare, so force lets the removal through.
	Forceable bool
}

func (e *QuorumError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "removing %s would leave group %d with %d voters that can confirm a write, and %d are needed", e.ID, e.Group, e.Left, e.Needed)
	if len(e.Missing) > 0 {
		fmt.Fprintf(&b, " (%s)", strings.Join(e.Missing, "; "))
	}
	if e.Forceable {
		b.WriteString("; force=true removes it all the same")
	} else {
		b.WriteString("; bring the missing voters back, or remove them first")
	}
	return b.String()
}

// Unwrap gives the error the code domain.ErrQuorumAtRisk.
func (e *QuorumError) Unwrap() error { return domain.ErrQuorumAtRisk.Withf("%s", e.Error()) }

// OnlyVoterError refuses to remove the last voter, with force or without.
type OnlyVoterError struct {
	ID    string
	Group int
}

func (e *OnlyVoterError) Error() string {
	return fmt.Sprintf("%s is the only voter of group %d", e.ID, e.Group)
}

// Unwrap gives the error the code domain.ErrQuorumAtRisk.
func (e *OnlyVoterError) Unwrap() error { return domain.ErrQuorumAtRisk.Withf("%s", e.Error()) }

// TargetError refuses to send the leadership to a node that could not take it.
type TargetError struct {
	ID     string
	Group  int
	Reason string
}

func (e *TargetError) Error() string {
	return fmt.Sprintf("%s cannot lead group %d: %s", e.ID, e.Group, e.Reason)
}

// Unwrap gives the error the code domain.ErrMemberRefused.
func (e *TargetError) Unwrap() error { return domain.ErrMemberRefused.Withf("%s", e.Error()) }

// NoSuccessorError reports that nobody can take over the leadership.
type NoSuccessorError struct {
	// Reasons says of every other member why it cannot.
	Reasons []string
}

func (e *NoSuccessorError) Error() string {
	if len(e.Reasons) == 0 {
		return "there is no other member that could lead"
	}
	return "no other member can lead every group: " + strings.Join(e.Reasons, "; ")
}

// Unwrap gives the error the code domain.ErrQuorumAtRisk.
func (e *NoSuccessorError) Unwrap() error { return domain.ErrQuorumAtRisk.Withf("%s", e.Error()) }
