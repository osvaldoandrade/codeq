package membership

import (
	"cmp"
	"fmt"
	"iter"
	"slices"
	"strings"
)

// MaxLag is how many log entries a new member may be behind the leader when it
// is made a voter. A leader keeps more than that in its log after a snapshot
// unless raft.trailingLogs says less, so the rest reaches the member entry by
// entry and in a moment.
const MaxLag = 1000

// Server is a member of one shard group.
type Server struct {
	ID string `json:"id"`
	// RaftAddr is the address the others dial for this group.
	RaftAddr string `json:"raftAddr"`
	// Voter says whether it counts for the quorum.
	Voter bool `json:"voter"`

	// The rest is what the leader of the group knows. Any other node leaves
	// it empty.

	// Answers says that the server answered the leader a moment ago. It does
	// not say that the server receives the log.
	Answers bool `json:"answers,omitempty"`
	// LastContactMs is how long ago it last answered, or nil when it never
	// has.
	LastContactMs *int64 `json:"lastContactMs,omitempty"`
	// LastLog is the last entry it had in its log then.
	LastLog uint64 `json:"lastLog,omitempty"`
}

// Group is one shard group as one node sees it.
type Group struct {
	// Number is the index of the shard.
	Number int `json:"group"`
	// Leader is the node that leads the group, as far as the reporting node
	// knows, or empty.
	Leader string `json:"leader,omitempty"`
	// Address is the Raft address the reporting node announces itself with.
	Address string `json:"address"`
	// Term is the leadership the reporting node is in.
	Term uint64 `json:"term"`
	// LastIndex is the last entry in its log, and AppliedIndex the last one
	// its store holds.
	LastIndex    uint64 `json:"lastIndex"`
	AppliedIndex uint64 `json:"appliedIndex"`
	// Fence is the entry the leader wrote right before it looked at the
	// members, or zero when it did not. It holds the members as they are, so
	// it does two things for a decision. A change that names it is refused
	// once anything has changed the members. And a server that has it in its
	// log receives the log now, which an answer to a heartbeat does not show.
	Fence uint64 `json:"fence,omitempty"`
	// Servers are the members of the group in the order of their IDs.
	Servers []Server `json:"servers"`
}

// Node is what a node reports about its part in every group.
type Node struct {
	ID string `json:"id"`
	// Cluster is the ID of the cluster its data belongs to, or empty while it
	// belongs to none.
	Cluster string `json:"clusterId,omitempty"`
	// Began and Losses are those of History, and Awaited the members that the node
	// waits for before it takes part again.
	Began   uint64   `json:"began,omitempty"`
	Losses  []string `json:"losses,omitempty"`
	Awaited []string `json:"awaited,omitempty"`
	// Joining says that the node started with an empty data directory to be
	// added to a cluster, and has not got the state of that cluster since.
	Joining bool `json:"joining,omitempty"`
	// Undecided says that the node holds nothing of a cluster and does not know yet
	// whether it is there for the first time (FirstStart).
	Undecided bool    `json:"undecided,omitempty"`
	Groups    []Group `json:"groups"`
}

// Members returns the ID of every member of any of the groups, in order.
func (n Node) Members() iter.Seq[string] { return slices.Values(serverIDs(n.Groups)) }

// Standing is what a node is in a group.
type Standing string

const (
	// NotAdded is a node that has never been a member: it knows of none.
	NotAdded Standing = "not-added"
	// Removed is a node that knows the members and is none of them. A node
	// that is just being added passes through it when it gets a snapshot that
	// is older than its own membership.
	Removed Standing = "removed"
	// NonVoter is a member that receives the log and does not count for the
	// quorum: it is being added, or was added and never caught up.
	NonVoter Standing = "non-voter"
	// Voter is a full member.
	Voter Standing = "voter"
	// NotContacted is a node that is in no group and does not wait to be added. It has
	// taken itself for one of the first members of a cluster (FirstStart), and the node
	// that forms the cluster has not contacted it yet. Only InCluster tells that.
	NotContacted Standing = "not-contacted"
)

// Standing returns what a node is among the members of the group.
func (g Group) Standing(id string) Standing {
	s, found := g.Server(id)
	return StandingIn(len(g.Servers), found, s.Voter)
}

// StandingIn returns what a node is in a group of which it knows a number of
// members: whether it is one of them, and whether it votes.
func StandingIn(members int, member, voter bool) Standing {
	switch {
	case members == 0:
		return NotAdded
	case !member:
		return Removed
	case !voter:
		return NonVoter
	default:
		return Voter
	}
}

// InCluster returns what a node is in the cluster from what it is in every
// group. A node that votes in one group is a member of all of them and holds
// their state. The changes of the members see to that: a node that joins gets
// its first vote after it has caught up with every group, and one that leaves
// loses its last vote before it leaves the first group. joining is Node.Joining:
// such a node is being added as soon as it knows of a member. What it reads about
// itself can be from a time before that. An operator can add no other node that knows
// of none (NotWaitingError).
func InCluster(groups []Standing, joining bool) Standing {
	for _, standing := range []Standing{Voter, Removed, NonVoter} {
		if slices.Contains(groups, standing) {
			if joining {
				return NonVoter
			}
			return standing
		}
	}
	if joining {
		return NotAdded
	}
	return NotContacted
}

// CheckServing decides whether a node may answer requests about tasks. One that
// votes nowhere may not: its store is empty, incomplete or out of date, and
// nobody writes to it.
func CheckServing(standing Standing) error {
	if standing == Voter {
		return nil
	}
	return &NotServingError{Standing: standing}
}

// Quorum is how many of n voters have to confirm a write.
func Quorum(n int) int { return n/2 + 1 }

// Server returns the member with an ID.
func (g Group) Server(id string) (Server, bool) {
	i := slices.IndexFunc(g.Servers, func(s Server) bool { return s.ID == id })
	if i < 0 {
		return Server{}, false
	}
	return g.Servers[i], true
}

// sound reports whether a server can confirm a write now: it has the entry the
// leader has just written. A group that was reported without a fence has
// nobody who is known to.
func (g Group) sound(s Server) bool { return g.Fence != 0 && s.LastLog >= g.Fence }

// unsound says why a server is not, for a message.
func (g Group) unsound(s Server) string {
	if !s.Answers {
		return s.ID + " does not answer the leader"
	}
	return fmt.Sprintf("%s answers the leader and does not get the log: it has entry %d, the leader has %d", s.ID, s.LastLog, g.LastIndex)
}

// CheckJoin decides whether a node may be a member under this ID and address.
// It may be one already. Another address for a member is refused, because the
// others go on dialing the one they have. The node has to reach the others in
// turn. The first node of a group may be stored with an address that only it
// can use, because it was started alone; that is no obstacle once it leads and
// announces a better one, which ToLearn stores.
func (g Group) CheckJoin(id, addr string) error {
	for _, s := range g.Servers {
		same, stays := strings.EqualFold(s.RaftAddr, addr), reachable(s.RaftAddr, addr)
		switch {
		case same && s.ID != id, !same && s.ID == id && stays:
			return &AddressConflictError{ID: id, Addr: addr, Holder: s.ID, Held: s.RaftAddr, Group: g.Number}
		case stays, s.ID == g.Leader && reachable(g.Address, addr):
		default:
			return &UndialableMemberError{ID: s.ID, Addr: s.RaftAddr, Group: g.Number}
		}
	}
	return nil
}

// CheckPromotion decides whether a member may vote. The leader has to reach it
// with the log: the quorum can grow by one with its vote, and the group could
// not even commit the promotion of a node that is gone.
func (g Group) CheckPromotion(id string) error {
	s, found := g.Server(id)
	if !found {
		return &RemovedMeanwhileError{ID: id, Group: g.Number}
	}
	if !s.Voter && !g.sound(s) {
		return &CatchingUpError{ID: id, Group: g.Number, Reason: g.unsound(s)}
	}
	return nil
}

// CheckRemoval decides whether a member may leave. The voters that stay and
// can confirm a write now must be a quorum of the voters the group has now.
// force lowers that to a quorum of the voters that stay. Less is refused
// always: Raft counts by the new voters from the moment the change is in the
// log, so the group could not commit the change and would lose its leader.
func (g Group) CheckRemoval(id string, force bool) error {
	if leaving, found := g.Server(id); !found || !leaving.Voter {
		return nil
	}
	voters, left, missing := g.without(id)
	switch {
	case voters == 0:
		return &OnlyVoterError{ID: id, Group: g.Number}
	case left < Quorum(voters):
		return &QuorumError{ID: id, Group: g.Number, Left: left, Needed: Quorum(voters), Missing: missing}
	case left < Quorum(voters+1) && !force:
		return &QuorumError{ID: id, Group: g.Number, Left: left, Needed: Quorum(voters + 1), Missing: missing, Forceable: true}
	}
	return nil
}

// without returns how many voters the group has beside id, how many of them
// can confirm a write now, and what is wrong with the others.
func (g Group) without(id string) (voters, sound int, missing []string) {
	for _, s := range g.Servers {
		switch {
		case s.ID == id || !s.Voter:
			continue
		case g.sound(s):
			sound++
		default:
			missing = append(missing, g.unsound(s))
		}
		voters++
	}
	return voters, sound, missing
}

// CheckTarget decides whether the leadership may be sent to a node. The leader
// refuses writes while it brings the node up to date, so one that does not get
// the log would stop the group for some seconds.
func (g Group) CheckTarget(id string) error {
	s, found := g.Server(id)
	switch {
	case !found:
		return &TargetError{ID: id, Group: g.Number, Reason: "it is no member"}
	case !s.Voter:
		return &TargetError{ID: id, Group: g.Number, Reason: "it does not vote yet"}
	case !g.sound(s):
		return &TargetError{ID: id, Group: g.Number, Reason: g.unsound(s)}
	}
	return nil
}

// CaughtUp reports whether a node holds the state of a group up to an entry
// and keeps up with the leader. Both reports are about the same group; the one
// of the leader has to be the older one.
func CaughtUp(leader, node Group, entry uint64) bool {
	return node.AppliedIndex >= entry && node.AppliedIndex+MaxLag >= leader.AppliedIndex
}

// Successor picks the node that takes over the leadership of every group from
// the ones that have it, leaving aside the node that gives it up. One node
// leads them all, because a claim only finds the tasks of the groups that its
// node leads. Among the voters that can lead every group it takes the one that
// leads the most of them, then the one that is closest to the leaders, then
// the first by ID.
func Successor(groups []Group, leaving string) (string, error) {
	var (
		candidates []candidate
		reasons    []string
	)
	for _, id := range serverIDs(groups) {
		if id == leaving {
			continue
		}
		c, err := candidateFor(groups, id)
		if err != nil {
			reasons = append(reasons, err.Error())
			continue
		}
		candidates = append(candidates, c)
	}
	if len(candidates) == 0 {
		return "", &NoSuccessorError{Reasons: reasons}
	}
	return slices.MinFunc(candidates, candidate.compare).id, nil
}

// candidate is a node that could lead every group.
type candidate struct {
	id string
	// leads is how many of the groups it leads already, and lag how many
	// entries it is behind in all of them together.
	leads int
	lag   uint64
}

func candidateFor(groups []Group, id string) (candidate, error) {
	c := candidate{id: id}
	for _, g := range groups {
		if err := g.CheckTarget(id); err != nil {
			return candidate{}, err
		}
		if g.Leader == id {
			c.leads++
		}
		s, _ := g.Server(id)
		c.lag += g.LastIndex - min(s.LastLog, g.LastIndex)
	}
	return c, nil
}

// compare puts the better candidate first.
func (c candidate) compare(other candidate) int {
	return cmp.Or(cmp.Compare(other.leads, c.leads), cmp.Compare(c.lag, other.lag), strings.Compare(c.id, other.id))
}

// serverIDs returns every member of any of the groups, in order.
func serverIDs(groups []Group) []string {
	var ids []string
	for _, g := range groups {
		for _, s := range g.Servers {
			ids = append(ids, s.ID)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}
