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
type Recovery struct {
	// Lost are the members that do not come back, in order.
	Lost []string `json:"lost"`
	// Ends is where the log of every group ended when somebody asked for it, and
	// At the time of that.
	Ends []Entry   `json:"ends,omitempty"`
	At   time.Time `json:"at,omitzero"`
}

// orderLasts is for how long a recovery counts that a node was told. The operator
// starts the node again at once. One that starts much later, and before the others
// answer, cannot know whether the quorum has been back meanwhile.
const orderLasts = time.Hour

const logMovedOn = "a leader has written to the log since"

// LostQuorum reports whether every group has been without a leader for so long
// that no election will end it.
func LostQuorum(groups []Stalled) bool {
	return !slices.ContainsFunc(groups, func(g Stalled) bool { return g.Silent < LostAfter })
}

// Void returns why a recovery that a node was told does not count any more, or "".
// The first thing a leader writes is an entry, so when a log has moved on there has
// been a leader since, and the quorum was not lost.
func (r Recovery) Void(ends []Entry, now time.Time) string {
	if !slices.Equal(r.Ends, ends) {
		return logMovedOn
	}
	if age := now.Sub(r.At); age < 0 || age > orderLasts {
		return fmt.Sprintf("it was told so at %s, and that counts for %s", r.At.Format(time.RFC3339), orderLasts)
	}
	return ""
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
// that is void counts for nothing. Nothing changes for a node that is no member of
// any group.
func (r Recovery) Without(lost, self string, groups []Stalled, now time.Time) (next Recovery, changed bool, err error) {
	ends := Ends(groups)
	if r.Void(ends, now) != "" {
		r = Recovery{}
	}
	if lost == self {
		return Recovery{}, false, &NotLostError{ID: lost, Reason: "it is the node that was asked; ask a member that is to go on without it"}
	}
	if !slices.ContainsFunc(groups, func(g Stalled) bool { return g.has(lost) }) {
		return r, false, nil
	}
	if i := slices.IndexFunc(groups, func(g Stalled) bool { return !g.votes(self) }); i >= 0 {
		return Recovery{}, false, &NotLostError{ID: lost, Reason: fmt.Sprintf(
			"%s was asked, which has no vote in group %d and may lack a part of its state; ask a member that votes in every group", self, i)}
	}
	next = Recovery{Lost: r.Lost, Ends: ends, At: now}
	if changed = !r.Leaves(lost); changed {
		next.Lost = AddLosses(r.Lost, []string{lost})
	}
	return next, changed, nil
}

// Leaves reports whether a node is one of the lost.
func (r Recovery) Leaves(id string) bool { return slices.Contains(r.Lost, id) }

// Staying returns the members that every group goes on with when the lost ones go,
// in order: those that vote in all of them. One that does not is being added or
// removed, or lags behind. Nobody waits for it, and it can be added again.
func Staying(groups []Stalled, lost []string) []string {
	var stay []string
	for _, s := range groups[0].Servers {
		if !slices.Contains(lost, s.ID) && !slices.ContainsFunc(groups, func(g Stalled) bool { return !g.votes(s.ID) }) {
			stay = append(stay, s.ID)
		}
	}
	slices.Sort(stay)
	return stay
}

// Only returns the servers of the group with these IDs.
func (g Stalled) Only(ids []string) []Server {
	return slices.DeleteFunc(slices.Clone(g.Servers), func(s Server) bool { return !slices.Contains(ids, s.ID) })
}

func (g Stalled) votes(id string) bool {
	return slices.ContainsFunc(g.Servers, func(s Server) bool { return s.ID == id && s.Voter })
}

// CheckLost judges the answer that came from the address of a member of a cluster
// that is said to be lost.
func CheckLost(id, addr, cluster string, r clusterversion.Report) error {
	if isLost(id, cluster, r) {
		return nil
	}
	return &NotLostError{ID: id, Reason: "it answers at " + addr}
}

// isLost reports whether a member can be lost although its address answers. Another
// node may have that by now, or the member itself without its data. A build that
// does not say who it is counts as the member.
func isLost(id, cluster string, r clusterversion.Report) bool {
	return r.NodeID != "" && (r.NodeID != id || r.ClusterID != cluster)
}

func (g Stalled) has(id string) bool {
	return slices.ContainsFunc(g.Servers, func(s Server) bool { return s.ID == id })
}
