package membership

import "errors"

// Action is what the leader of a shard group does to its members.
type Action string

const (
	// Fence writes the members into the log again, as they are, and reports
	// the group. Group.Fence says what that is good for.
	Fence Action = "fence"
	// Learn adds a member that gets the log and does not vote. For a member the
	// group has already it sets the address.
	Learn Action = "learn"
	// Promote lets a member vote.
	Promote Action = "promote"
	// Demote takes the vote of a member away.
	Demote Action = "demote"
	// Remove takes a member out of the group.
	Remove Action = "remove"
	// Transfer hands the leadership to a member that votes.
	Transfer Action = "transfer"
)

// Step is one action in one group. The leader of the group takes it, for the
// node that changes the members of the cluster.
type Step struct {
	Action Action `json:"action"`
	// Cluster is the ID of the cluster the step is meant for. A node of
	// another one refuses it: its groups have the same numbers.
	Cluster string `json:"clusterId"`
	// ID is the member the action is about, and RaftAddr its address in this
	// group.
	ID       string `json:"id,omitempty"`
	RaftAddr string `json:"raftAddr,omitempty"`
	// For is the action that a fence prepares, for the same member. It says
	// whose log matters: see Settled.
	For Action `json:"for,omitempty"`
	// After is the fence the step was decided on. The leader refuses the step
	// when anything has changed the members since.
	After uint64 `json:"after,omitempty"`
}

// Validate reports the first field of a step that makes no sense. The ID may be
// any that a cluster was formed with: raft.selfId has no rule for its form.
func (s Step) Validate() error {
	switch s.Action {
	case Fence:
		return nil
	case Learn, Promote:
		if problem := raftAddrProblem(s.RaftAddr); problem != "" {
			return &InvalidMemberError{Field: fieldRaftAddr, Problem: problem}
		}
	case Demote, Remove, Transfer:
	default:
		return &InvalidMemberError{Field: "action", Problem: "must be fence, learn, promote, demote, remove or transfer"}
	}
	if s.ID == "" {
		return &InvalidMemberError{Field: fieldID, Problem: "is required"}
	}
	if s.After == 0 && s.Action != Transfer {
		return &InvalidMemberError{Field: "after", Problem: "must name the fence the step was decided on"}
	}
	return nil
}

// Settled reports whether the look at a group after a fence shows enough to
// decide what the fence was written for. While it does not, the leader looks
// again until every member has had the time to get the fence. So a change waits
// for a member that is down only when it depends on that one.
func (g Group) Settled(fence Step) bool {
	switch fence.For {
	case Promote:
		// Only the time helps a member that is behind.
		var behind *CatchingUpError
		return !errors.As(g.CheckPromotion(fence.ID), &behind)
	case Demote:
		return g.CheckRemoval(fence.ID, false) == nil
	case Transfer:
		return g.CheckTarget(fence.ID) == nil
	default:
		// To learn or to remove a member needs nobody's log.
		return true
	}
}

// Next is what an operation does in a group once it has looked at it. The zero
// value says that the group is where the operation wants it.
type Next struct {
	Step
	// Again says that the step only clears the way: the group has to be looked
	// at again after it.
	Again bool
}

// Done reports whether there is nothing left to do.
func (n Next) Done() bool { return n.Action == "" }

// ToLearn returns the next step on the way to a group that has the node as a
// member, with a vote or without.
func (g Group) ToLearn(id, addr string) (Next, error) {
	if err := g.CheckJoin(id, addr); err != nil {
		return Next{}, err
	}
	if own, found := g.Server(g.Leader); found && !reachable(own.RaftAddr, addr) {
		// CheckJoin has seen that the leader announces a better address.
		return Next{Step: Step{Action: Learn, ID: own.ID, RaftAddr: g.Address}, Again: true}, nil
	}
	if _, member := g.Server(id); member {
		return Next{}, nil
	}
	return Next{Step: Step{Action: Learn, ID: id, RaftAddr: addr}}, nil
}

// ToPromote returns the next step on the way to a group in which the member
// votes.
func (g Group) ToPromote(id string) (Next, error) {
	if err := g.CheckPromotion(id); err != nil {
		return Next{}, err
	}
	s, _ := g.Server(id)
	if s.Voter {
		return Next{}, nil
	}
	return Next{Step: Step{Action: Promote, ID: id, RaftAddr: s.RaftAddr}}, nil
}

// ToDemote returns the next step on the way to a group in which the node does
// not vote. A node that leads hands the leadership over first, to prefer when
// that one can take it: one node had better lead every group, because a claim
// only finds the tasks of the groups that its node leads.
func (g Group) ToDemote(id string, force bool, prefer string) (Next, error) {
	if s, member := g.Server(id); !member || !s.Voter {
		return Next{}, nil
	}
	if err := g.CheckRemoval(id, force); err != nil {
		return Next{}, err
	}
	if g.Leader != id {
		return Next{Step: Step{Action: Demote, ID: id}}, nil
	}
	to := prefer
	if prefer == id || g.CheckTarget(prefer) != nil {
		// There is one: CheckRemoval has counted the voters that can go on.
		to, _ = Successor([]Group{g}, id)
	}
	return Next{Step: Step{Action: Transfer, ID: to}, Again: true}, nil
}

// ToRemove returns the next step on the way to a group that does not have the
// node. It must not vote any more, in no group: see InCluster.
func (g Group) ToRemove(id string, force bool, prefer string) (Next, error) {
	s, member := g.Server(id)
	switch {
	case !member:
		return Next{}, nil
	case s.Voter:
		next, err := g.ToDemote(id, force, prefer)
		next.Again = true
		return next, err
	default:
		return Next{Step: Step{Action: Remove, ID: id}}, nil
	}
}

// ToTransfer returns the next step on the way to a group that the node leads.
func (g Group) ToTransfer(id string) (Next, error) {
	if g.Leader == id {
		return Next{}, nil
	}
	if err := g.CheckTarget(id); err != nil {
		return Next{}, err
	}
	return Next{Step: Step{Action: Transfer, ID: id}}, nil
}
