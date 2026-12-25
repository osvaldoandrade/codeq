package membership

import (
	"fmt"
	"slices"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
)

// LostAfter is for how long a node must have heard of no leader before it can be
// told to go on without other members. An election takes a fraction of that.
const LostAfter = 10 * time.Second

// Entry names an entry in the log of a group.
type Entry struct {
	Index uint64 `json:"index"`
	Term  uint64 `json:"term"`
}

// Stalled is what a member knows about a group that has no leader.
type Stalled struct {
	// Silent is for how long the member has heard of none. It is zero while
	// there is one.
	Silent time.Duration
	// Last is the last entry in the log of the member.
	Last Entry
	// Servers are the members of the group.
	Servers []Server
}

// Recovery is what a node does with its groups when it starts the next time,
// once their quorum is lost for good: it goes on from what it holds itself,
// without the members that are lost. Nobody is left who could agree to such a
// change, so it can only be made to a group that does not run.
//
// It is void as soon as one of the logs has moved on. The first thing a leader
// writes is an entry, so there has been one since, and the quorum was not lost.
type Recovery struct {
	// Lost are the members that do not come back, in order.
	Lost []string `json:"lost"`
	// Groups are what is left of the groups.
	Groups []Remainder `json:"groups"`
}

// Remainder is what is left of one group.
type Remainder struct {
	// Last is where the log ended when the recovery was planned.
	Last Entry `json:"last"`
	// Servers are the members that stay.
	Servers []Server `json:"servers"`
}

// LostQuorum reports whether every group has been without a leader for so long
// that no election will end it.
func LostQuorum(groups []Stalled) bool {
	return !slices.ContainsFunc(groups, func(g Stalled) bool { return g.Silent < LostAfter })
}

// Fits reports whether every log ends where it did when the recovery was
// planned.
func (r Recovery) Fits(ends []Entry) bool {
	return slices.EqualFunc(r.Groups, ends, func(group Remainder, end Entry) bool { return group.Last == end })
}

// Ends returns the last entry of every group.
func Ends(groups []Stalled) []Entry {
	ends := make([]Entry, len(groups))
	for i, g := range groups {
		ends[i] = g.Last
	}
	return ends
}

// Without returns the recovery that leaves one more member behind, and whether
// that is another one than before. self is the node that goes on. A recovery
// that does not fit the groups any more counts for nothing. Nothing changes for
// a node that is no member of any group, or is left behind already.
func (r Recovery) Without(lost, self string, groups []Stalled) (next Recovery, changed bool, err error) {
	if !r.Fits(Ends(groups)) {
		r = Recovery{}
	}
	if lost == self {
		return Recovery{}, false, &NotLostError{ID: lost, Reason: "it is the node that was asked; ask a member that is to go on without it"}
	}
	if r.Leaves(lost) || !slices.ContainsFunc(groups, func(g Stalled) bool { return g.has(lost) }) {
		return r, false, nil
	}
	next = Recovery{Lost: append(slices.Clone(r.Lost), lost), Groups: make([]Remainder, len(groups))}
	slices.Sort(next.Lost)
	for i, g := range groups {
		if !slices.ContainsFunc(g.Servers, func(s Server) bool { return s.ID == self && s.Voter }) {
			return Recovery{}, false, &NotLostError{ID: lost, Reason: fmt.Sprintf(
				"%s was asked, which has no vote in group %d and may lack a part of its state; ask a member that votes in every group", self, i)}
		}
		stay := slices.DeleteFunc(slices.Clone(g.Servers), func(s Server) bool { return next.Leaves(s.ID) })
		next.Groups[i] = Remainder{Last: g.Last, Servers: stay}
	}
	return next, true, nil
}

// Leaves reports whether a node is one of the lost.
func (r Recovery) Leaves(id string) bool { return slices.Contains(r.Lost, id) }

// CheckLost judges the answer that came from the address of a member that is
// said to be lost. Another node may have that address by now. A build that does
// not say who it is counts as the member.
func CheckLost(id, addr string, r clusterversion.Report) error {
	if r.NodeID != "" && r.NodeID != id {
		return nil
	}
	return &NotLostError{ID: id, Reason: "it answers at " + addr}
}

func (g Stalled) has(id string) bool {
	return slices.ContainsFunc(g.Servers, func(s Server) bool { return s.ID == id })
}
