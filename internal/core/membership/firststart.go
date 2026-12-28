package membership

import (
	"slices"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
)

// Beginning is what a node does that holds nothing of a cluster.
type Beginning int

const (
	// Undecided is a node that takes part in nothing and asks the others again.
	Undecided Beginning = iota
	// FormsCluster is the node that makes the first entry of the log.
	FormsCluster
	// IsFounder is a node that the cluster has had from its first entry on. It takes
	// part, and the node that has formed the cluster contacts it.
	IsFounder
	// WaitsToBeAdded is a node that was a member and lost its data directory, or that
	// nobody has added yet. It takes part in nothing before an operator adds it.
	WaitsToBeAdded
)

// FirstStart is what a node knows that holds nothing of a cluster: no entry of its
// log and no vote.
//
// It is there for the first time, or it has lost its data directory, and it cannot
// tell by itself. The difference matters. A member that has lost its directory has
// forgotten in which term it was, whom it voted for and which entries it has
// confirmed. If it took part as if it were new, it would help a member that was away
// for a while to be elected, and the cluster would lose what only the two others had.
// So it asks before it takes part in anything.
type FirstStart struct {
	// MayForm is raft.bootstrap.
	MayForm bool
	// Others are the nodes that this one can ask, by their ID, and Answers is what
	// those say on GET /version who answer.
	Others  []string
	Answers map[string]clusterversion.Report
}

// Decide returns what the node does, and the nodes that this comes from: who
// belongs to a cluster, or, with Undecided, who has not answered.
//
// # Was there a cluster before?
//
// One node that says so is enough. The version of a cluster rises above 0 once its
// leader has heard from every member which versions it supports, and one that holds
// nothing does not count (upgrade.Raiser). So this node had something once. A
// cluster that has gone on without lost members has been there before in any case.
//
// # May this node form one?
//
// Only with raft.bootstrap, and only when all the others have answered and none of
// them holds anything of a cluster. Whoever does not answer may hold all of it.
//
// # Does it belong to the ones that began?
//
// Only when all the others have answered, too. A member that was away when the
// version rose still says 0, and one that does not answer may know better. After
// that, somebody who holds something can only have it from a cluster that was formed
// just now, or from one that raft.maxClusterVersion has kept at version 0. For that
// one nothing tells a member that lost its directory from a new one. While nobody
// holds anything the node goes on asking: the one with raft.bootstrap does not form
// a cluster next to somebody who may have one.
//
// A release before v0.8.0 does not say whether it holds anything. It gets the
// benefit of the doubt, which is what these releases do themselves. The answer of a
// server without Raft is none: it is no node of a cluster yet, and may become one.
//
// A node that has nobody to ask cannot find out anything. It does what its
// configuration says.
func (s FirstStart) Decide() (Beginning, []string) {
	others := s.sort()
	switch {
	case len(others.formed) > 0:
		return WaitsToBeAdded, others.formed
	case len(others.silent) > 0:
		return Undecided, others.silent
	case len(others.holding) > 0:
		return IsFounder, others.holding
	case s.MayForm:
		return FormsCluster, nil
	case len(others.vague) > 0 || len(s.Others) == 0:
		return IsFounder, nil
	}
	return Undecided, nil
}

// answers has the others by what they say, each in order.
type answers struct {
	// formed are in a cluster that was formed before, and holding hold something of
	// one that is at version 0. Of the vague ones nobody knows whether they do.
	formed, holding, vague []string
	// silent have not answered.
	silent []string
}

func (s FirstStart) sort() (others answers) {
	for _, id := range slices.Sorted(slices.Values(s.Others)) {
		switch answer, answered := s.Answers[id]; {
		case !answered || answer.WithoutRaft():
			others.silent = append(others.silent, id)
		case answer.Current > 0 || len(answer.Losses) > 0:
			others.formed = append(others.formed, id)
		case answer.Empty == nil:
			others.vague = append(others.vague, id)
		case !*answer.Empty:
			others.holding = append(others.holding, id)
		}
	}
	return others
}
