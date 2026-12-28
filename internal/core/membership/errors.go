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

// NotServingError reports a request to a node that is no full member of its
// cluster.
type NotServingError struct {
	Standing Standing
}

func (e *NotServingError) Error() string {
	switch e.Standing {
	case NonVoter:
		return "this node has no vote in its cluster: it is being added and has not caught up yet, or it is being removed"
	case Removed:
		return "this node is not a member of its cluster: it was removed, and what it stores is out of date"
	case NotContacted:
		return "this node belongs to no cluster yet: the node that forms the cluster has not contacted it; one that is to join a cluster starts with raft.join"
	default:
		return "this node belongs to no cluster and waits to be added to one; if it was a member before, it has to be removed first"
	}
}

// Unwrap gives the error the code domain.ErrLeaderUnavailable: nothing was
// written, and the client repeats the request, to another node when it knows
// one. A node whose cluster is just being formed has always answered that.
func (e *NotServingError) Unwrap() error { return domain.ErrLeaderUnavailable.Withf("%s", e.Error()) }

// UndecidedError reports a node that holds nothing of a cluster and does not know
// yet whether it is there for the first time (FirstStart).
type UndecidedError struct {
	// Silent are the others that have not answered. When all have, nobody has
	// formed the cluster yet.
	Silent []string
}

func (e *UndecidedError) Error() string {
	if len(e.Silent) == 0 {
		return "no node has formed the cluster yet: this one waits for the one that has raft.bootstrap"
	}
	return "this node holds nothing of a cluster and asks the others whether it was a member before; still without an answer: " + strings.Join(e.Silent, ", ")
}

// Unwrap gives the error the code domain.ErrLeaderUnavailable, as for a node that
// waits to be added.
func (e *UndecidedError) Unwrap() error { return domain.ErrLeaderUnavailable.Withf("%s", e.Error()) }

// StillAskingError reports a node that is to be added and does not know yet whether
// it is there for the first time. It finds out by itself.
type StillAskingError struct {
	ID string
}

func (e *StillAskingError) Error() string {
	return e.ID + " holds nothing of a cluster and still asks the others whether it was a member before; its log and its /readyz say who has not answered"
}

// Unwrap gives the error the code domain.ErrMemberNotReady.
func (e *StillAskingError) Unwrap() error { return domain.ErrMemberNotReady.Withf("%s", e.Error()) }

// OwnDataError reports a node that has run without Raft and finds a cluster that
// was formed before. Only an empty node can join one: the state of the cluster
// would take the place of what this one has stored.
type OwnDataError struct {
	// By is a member of that cluster.
	By string
}

func (e *OwnDataError) Error() string {
	return fmt.Sprintf("the data directory holds tasks from before this node had raft.enabled, and %s is a member of a cluster that was formed before: "+
		"a node joins it with an empty data directory only", e.By)
}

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

// SettingError refuses the HTTP address of a member that has another one in the
// settings of a node. The settings count for more than the record of the member.
type SettingError struct {
	ID   string
	Addr string
	// On is the node with the setting, and Set the address there.
	On  string
	Set string
}

func (e *SettingError) Error() string {
	return fmt.Sprintf("raft.peerHTTPAddrs on %s says that %s is at %s, which counts for more than %s: "+
		"change the setting on every node that has it, or add the machine under a new ID", e.On, e.ID, e.Set, e.Addr)
}

// Unwrap gives the error the code domain.ErrMemberRefused.
func (e *SettingError) Unwrap() error { return domain.ErrMemberRefused.Withf("%s", e.Error()) }

// LeftBehindError reports a node that the cluster has gone on without. It was given
// up for lost, or had no vote, and has come back with the data it had.
type LeftBehindError struct {
	ID string
	// By is a node that has gone on without it.
	By string
}

func (e *LeftBehindError) Error() string {
	return fmt.Sprintf("%s has gone on without %s after the cluster had lost its quorum for good, and what %s has written since is not in the cluster: "+
		"it takes part again once it has an empty data directory and was added", e.By, e.ID, e.ID)
}

// OutdatedError reports a node that has not gone on without lost members when the
// others did.
type OutdatedError struct {
	Lost []string
}

func (e *OutdatedError) Error() string {
	return fmt.Sprintf("the cluster has gone on without %s after it had lost its quorum for good: this node has to start again to do the same", strings.Join(e.Lost, ", "))
}

// AwaitingError reports a node that has gone on without lost members and takes no
// part yet, because others that stay have not said the same.
type AwaitingError struct {
	Nodes []string
}

func (e *AwaitingError) Error() string {
	return fmt.Sprintf("this node has gone on without the members that were lost for good and waits until %s does the same", strings.Join(e.Nodes, ", "))
}

// Unwrap gives the error the code domain.ErrLeaderUnavailable: the cluster has no
// leader before that.
func (e *AwaitingError) Unwrap() error { return domain.ErrLeaderUnavailable.Withf("%s", e.Error()) }

// DividedError reports two nodes of a cluster that do not go on without its lost
// members together, because each knows other members.
type DividedError struct {
	// ID is the node that does not go on, and Stay who it would go on with. Other
	// has gone on already, with OtherStay.
	ID        string
	Stay      []string
	Other     string
	OtherStay []string
}

func (e *DividedError) Error() string {
	return fmt.Sprintf("%s has gone on without the members that were lost for good, with %s, and %s would with %s: one of the two has missed a change of the members and has to be given up",
		e.Other, someOrNobody(e.OtherStay), e.ID, someOrNobody(e.Stay))
}

func someOrNobody(ids []string) string {
	if len(ids) == 0 {
		return "nobody"
	}
	return strings.Join(ids, ", ")
}

// PastError reports a node whose data directory is from the cluster, and from
// before that has gone on without lost members, or from a part of the cluster that
// has gone on without others.
type PastError struct {
	// Theirs are the losses that the node knows of, and Ours the ones of the
	// cluster.
	Theirs, Ours []string
}

func (e *PastError) Error() string {
	if missed := beyond(e.Ours, e.Theirs); len(missed) > 0 {
		return fmt.Sprintf("the cluster has gone on without %s, and its data directory is from before that; start it with an empty one", strings.Join(missed, ", "))
	}
	return fmt.Sprintf("its data directory has gone on without %s, and the cluster has not; start it with an empty one", strings.Join(beyond(e.Theirs, e.Ours), ", "))
}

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

// NotTakenError reports a step that a group did not take: its members are not
// the ones the step was decided on any more, or its leadership did not go where
// it was sent. Whoever wanted the step looks at the group again.
type NotTakenError struct {
	Group int
	Cause error
}

func (e *NotTakenError) Error() string {
	return fmt.Sprintf("group %d did not take the step: %v", e.Group, e.Cause)
}

// Unwrap gives the error the code domain.ErrLeaderUnavailable, because it can be
// tried again, and its cause.
func (e *NotTakenError) Unwrap() []error {
	return []error{domain.ErrLeaderUnavailable.Withf("%s", e.Error()), e.Cause}
}

// MisdirectedStepError reports a step that reached a node of another cluster: the
// address of the node it was meant for leads somewhere else. Or it reached a node that
// has lost its data directory, while the others still take it for the leader.
type MisdirectedStepError struct {
	// Meant is the cluster the step names, and Here the one of this node. It is empty
	// when this node holds nothing of a cluster.
	Meant, Here string
}

func (e *MisdirectedStepError) Error() string {
	if e.Here == "" {
		return fmt.Sprintf("the step is for cluster %q and this node holds nothing of a cluster", e.Meant)
	}
	return fmt.Sprintf("the step is for cluster %q and this node belongs to cluster %q", e.Meant, e.Here)
}

// Unwrap gives the error the code domain.ErrMemberRefused. An empty node gets
// domain.ErrLeaderUnavailable: the others elect another leader in a moment, and the
// step can be tried again.
func (e *MisdirectedStepError) Unwrap() error {
	if e.Here == "" {
		return domain.ErrLeaderUnavailable.Withf("%s", e.Error())
	}
	return domain.ErrMemberRefused.Withf("%s", e.Error())
}

// NotLostError refuses to go on without a member as if it were lost for good.
type NotLostError struct {
	ID     string
	Reason string
}

func (e *NotLostError) Error() string {
	return e.ID + " cannot be left behind as a lost member: " + e.Reason
}

// Unwrap gives the error the code domain.ErrMemberRefused.
func (e *NotLostError) Unwrap() error { return domain.ErrMemberRefused.Withf("%s", e.Error()) }

// NoLeaderError reports a group that has no leader as far as this node knows.
type NoLeaderError struct {
	Group int
}

func (e *NoLeaderError) Error() string { return fmt.Sprintf("group %d has no leader now", e.Group) }

// Unwrap gives the error the code domain.ErrLeaderUnavailable.
func (e *NoLeaderError) Unwrap() error { return domain.ErrLeaderUnavailable.Withf("%s", e.Error()) }

// NoAddressError reports a node that leads a group and that nobody has given an
// HTTP address for. The change needs it, and time does not bring it.
type NoAddressError struct {
	ID    string
	Group int
}

func (e *NoAddressError) Error() string {
	return fmt.Sprintf("%s leads group %d and its HTTP address is not known: set raft.peerHTTPAddrs, or transfer the leadership", e.ID, e.Group)
}

// Unwrap gives the error the code domain.ErrFeatureUnavailable.
func (e *NoAddressError) Unwrap() error { return domain.ErrFeatureUnavailable.Withf("%s", e.Error()) }

// LeadLostError reports that the node that changes the members does not lead the
// first group any more. Another one goes on from there.
type LeadLostError struct{}

func (*LeadLostError) Error() string { return "this node does not lead the cluster any more" }

// Unwrap gives the error the code domain.ErrLeaderUnavailable.
func (e *LeadLostError) Unwrap() error { return domain.ErrLeaderUnavailable.Withf("%s", e.Error()) }

// BusyError reports that another change of the members holds this one up.
type BusyError struct{}

func (*BusyError) Error() string {
	return "another change of the members is running; repeat the request when it has ended"
}

// Unwrap gives the error the code domain.ErrLeaderUnavailable.
func (e *BusyError) Unwrap() error { return domain.ErrLeaderUnavailable.Withf("%s", e.Error()) }

// HandedOverError reports a leader that was asked to remove itself, has given
// the leadership away and does not know where to reach the node that has it.
type HandedOverError struct {
	To string
}

func (e *HandedOverError) Error() string {
	return e.To + " leads now, its HTTP address is not known here, and it has to do the rest"
}

// Unwrap gives the error the code domain.ErrLeaderUnavailable.
func (e *HandedOverError) Unwrap() error { return domain.ErrLeaderUnavailable.Withf("%s", e.Error()) }

// UnfinishedError reports a change that stopped before every group had it. What
// is left is a state in which the cluster serves: see InCluster. The same
// request goes on from there.
type UnfinishedError struct {
	Cause error
}

func (e *UnfinishedError) Error() string {
	return fmt.Sprintf("the change is not finished: %v; repeat the request to go on", e.Cause)
}

// Unwrap gives the error the code domain.ErrLeaderUnavailable. It leaves out the
// cause, which can be a write without a known outcome: a client must not repeat
// such a request, and this one it can.
func (e *UnfinishedError) Unwrap() error { return domain.ErrLeaderUnavailable.Withf("%s", e.Error()) }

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

// Unwrap gives the error the code domain.ErrMemberNotReady. It leaves out the
// cause, which can be an answer that got lost: nothing depends on that one, and
// the node can be asked again.
func (e *UnreachableError) Unwrap() error { return domain.ErrMemberNotReady.Withf("%s", e.Error()) }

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
