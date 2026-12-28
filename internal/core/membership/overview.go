package membership

import (
	"fmt"
	"slices"
	"strings"
)

// Outcome is what a change of the members came to.
type Outcome struct {
	// ID is the member the change is about: the one that joined, that left, or
	// that leads now.
	ID string `json:"id"`
	// Groups is how many shard groups have the change: all of the cluster.
	Groups int `json:"groups"`
	// Changed is false when the cluster was that way before the request.
	Changed bool `json:"changed"`
	// Recovery is there while the change is still to come, because the quorum is
	// lost: the member is one of the nodes that are left behind.
	Recovery *Planned `json:"recovery,omitempty"`
}

// Transferred tells a node that a transfer to it is done. The one that has carried
// it out leads no group any more and cannot write, so the new leader keeps the
// record of the action.
type Transferred struct {
	// Cluster is the ID of the cluster the message is for.
	Cluster string `json:"clusterId"`
	// Groups is how many groups the transfer has given another leader.
	Groups int `json:"groups"`
}

// Check returns an error on a node that this cannot be about: one of another
// cluster, or with fewer groups.
func (t Transferred) Check(cluster string, groups int) error {
	if t.Cluster != cluster {
		return &MisdirectedStepError{Meant: t.Cluster, Here: cluster}
	}
	if t.Groups < 1 || t.Groups > groups {
		return &InvalidMemberError{Field: "groups", Problem: fmt.Sprintf("must be a number from 1 to %d", groups)}
	}
	return nil
}

// Overview is who belongs to a cluster, group by group.
type Overview struct {
	Cluster string          `json:"clusterId,omitempty"`
	Groups  []GroupOverview `json:"groups"`
	// Leftover are the nodes that have a record and are in no group: an
	// operation on them did not finish. Repeating it, or removing them, does.
	Leftover []Member `json:"leftover,omitempty"`
	// Recovery is there when the node that answers was told to go on without
	// members that are lost for good.
	Recovery *Planned `json:"recovery,omitempty"`
	// Awaited are the members that the node waits for once it has gone on so,
	// because they have not. No group gets a leader before that.
	Awaited []string `json:"awaited,omitempty"`
}

// Planned is a recovery that is to come.
type Planned struct {
	// Restart is the node that goes on without the lost ones when it starts the
	// next time. They must not come back with the data they had.
	Restart string   `json:"restart"`
	Lost    []string `json:"lost"`
	// Stay are all members that the cluster goes on with then, as far as this node
	// knows. When one that is left is not among them, this node has missed that it
	// was added, and must not go on.
	Stay []string `json:"stay"`
}

// GroupOverview is one shard group of an Overview.
type GroupOverview struct {
	Number int `json:"group"`
	// Leader is empty while the group has none.
	Leader  string           `json:"leader"`
	Members []MemberOverview `json:"members"`
}

// MemberOverview is a member in one group.
type MemberOverview struct {
	ID       string `json:"id"`
	RaftAddr string `json:"raftAddr"`
	// HTTPAddr is empty for a member nobody has given one for.
	HTTPAddr string `json:"httpAddr"`
	// Suffrage is voter or non-voter.
	Suffrage Standing `json:"suffrage"`
	Leader   bool     `json:"leader"`
	// LastContactMs is how long ago the member last answered the leader of the
	// group, or nil when it never has or nobody could ask the leader.
	LastContactMs *int64 `json:"lastContactMs,omitempty"`
	// AppliedIndex is the last log entry the store of the member holds, or nil
	// when the member does not say. Problem says why it does not, or why it takes no
	// part in the group.
	AppliedIndex *uint64 `json:"appliedIndex,omitempty"`
	Problem      string  `json:"problem,omitempty"`
}

// Report is what one node said about its part in the groups, or why it did not.
type Report struct {
	Node    Node
	Problem string
}

// NewOverview puts together what the nodes report. own is the report of the node
// that asks and others are the ones of the other members, by their IDs. address
// returns the HTTP address of a node, and records are the member records.
func NewOverview(own Node, others map[string]Report, address func(id string) string, records map[string]Member) Overview {
	reports := map[string]Report{own.ID: {Node: own}}
	for id, r := range others {
		reports[id] = r
	}
	o := Overview{Cluster: own.Cluster, Groups: make([]GroupOverview, len(own.Groups)), Awaited: own.Awaited}
	members := map[string]bool{}
	for i, g := range own.Groups {
		// What the leader says about the others counts. Without a leader every
		// node only knows who they are.
		if leader, found := reports[g.Leader].in(i); found && leader.Leader == g.Leader {
			g = leader
		}
		o.Groups[i] = GroupOverview{Number: i, Leader: g.Leader, Members: make([]MemberOverview, len(g.Servers))}
		for j, s := range g.Servers {
			members[s.ID] = true
			o.Groups[i].Members[j] = overviewOf(s, g, reports, address(s.ID))
		}
	}
	for id, m := range records {
		if !members[id] {
			o.Leftover = append(o.Leftover, m)
		}
	}
	slices.SortFunc(o.Leftover, func(a, b Member) int { return strings.Compare(a.ID, b.ID) })
	return o
}

func overviewOf(s Server, g Group, reports map[string]Report, httpAddr string) MemberOverview {
	m := MemberOverview{ID: s.ID, RaftAddr: s.RaftAddr, HTTPAddr: httpAddr, Suffrage: NonVoter, Leader: s.ID == g.Leader, LastContactMs: s.LastContactMs}
	if s.Voter {
		m.Suffrage = Voter
	}
	report := reports[s.ID]
	if part, found := report.in(g.Number); found {
		m.AppliedIndex = &part.AppliedIndex
	} else {
		m.Problem = report.Problem
	}
	if s.Voter && report.Node.Joining {
		m.Problem = (&LostStateError{ID: s.ID, Group: g.Number}).Error()
	}
	return m
}

// in returns the part a node reports about a group.
func (r Report) in(group int) (Group, bool) {
	if r.Problem != "" || group >= len(r.Node.Groups) {
		return Group{}, false
	}
	return r.Node.Groups[group], true
}
