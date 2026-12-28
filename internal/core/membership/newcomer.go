package membership

import (
	"fmt"
	"slices"
	"strings"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
)

// A node is asked who it is before it is added, in two steps. GET /version
// answers without a token, so it comes first: the credentials of the caller go
// to no address that has not named the right node. What the node reports about
// its groups comes second.

// CheckSetting decides whether the nodes would find the member at its HTTP address.
// set is the one it has in the settings of the node on, or "".
func (m Member) CheckSetting(on, set string) error {
	if set == "" || m.HTTPAddr == (Member{HTTPAddr: set}).Normalized().HTTPAddr {
		return nil
	}
	return &SettingError{ID: m.ID, Addr: m.HTTPAddr, On: on, Set: set}
}

// CheckVersion decides from what a node says on GET /version whether it can
// join the cluster under the ID of the member.
func (m Member) CheckVersion(cluster clusterversion.State, r clusterversion.Report) error {
	var reason error
	switch build := (clusterversion.Range{Min: r.Min, Max: r.Max}); {
	case r.NodeID != m.ID:
		reason = &OtherNodeError{Addr: m.HTTPAddr, Answers: r.NodeID}
	case r.ClusterID != "" && r.ClusterID != cluster.ID:
		reason = &OtherClusterError{Theirs: r.ClusterID, Ours: cluster.ID}
	case build.Check(cluster.Version) != nil:
		reason = &BuildError{Cluster: cluster.Version, Build: build}
	default:
		return nil
	}
	return &RefusedError{ID: m.ID, Reason: reason}
}

// CheckNode decides from what a node reports about its groups whether it can
// join. ours is the cluster, with every group as its leader sees it, and addressIn
// gives the Raft address the member has in one of them.
func (m Member) CheckNode(ours, node Node, addressIn func(group int) string) error {
	reason := checkLayout(ours.Groups, node, addressIn)
	if reason == nil {
		reason = m.checkPast(ours, node)
	}
	switch {
	case reason != nil:
		return &RefusedError{ID: m.ID, Reason: reason}
	case node.Undecided:
		return &StillAskingError{ID: m.ID}
	}
	return nil
}

// checkLayout decides whether the node has the groups of the cluster and the
// addresses the cluster would reach them at.
func checkLayout(ours []Group, node Node, addressIn func(group int) string) error {
	if len(node.Groups) != len(ours) {
		return &LayoutError{Theirs: len(node.Groups), Ours: len(ours)}
	}
	for i, theirs := range node.Groups {
		if want := addressIn(i); !strings.EqualFold(theirs.Address, want) {
			return &AnnouncedAddressError{Group: i, Announced: theirs.Address, Given: want}
		}
	}
	return nil
}

// checkPast decides whether what the node has in its data directory goes with
// what the cluster knows about the member.
func (m Member) checkPast(ours, node Node) error {
	hasNothing := func(g Group) bool { return g.Standing(m.ID) == NotAdded }
	for i, theirs := range node.Groups {
		empty := hasNothing(theirs)
		switch standing := ours.Groups[i].Standing(m.ID); {
		case standing == Voter && (node.Joining || empty):
			return &LostStateError{ID: m.ID, Group: i}
		case standing == Removed && !empty:
			if err := checkOrigin(ours, node, i); err != nil {
				return err
			}
		}
	}
	if !node.Joining && !node.Undecided && slices.ContainsFunc(node.Groups, hasNothing) {
		return &NotWaitingError{}
	}
	return nil
}

// checkOrigin decides whether the data that a node has in a group is from the
// cluster, and from no other past of it.
func checkOrigin(ours, node Node, group int) error {
	if node.Cluster != ours.Cluster {
		return &OwnGroupError{Group: group, Members: node.Groups[group].ids()}
	}
	if !slices.Equal(node.Losses, ours.Losses) {
		return &PastError{Theirs: node.Losses, Ours: ours.Losses}
	}
	return nil
}

// CheckState decides whether a new member holds the state of the cluster, so
// that it can get its first vote: every entry of the welcome, and nearly
// everything the leaders have. leaders holds every group as its leader reported
// it, before node reported about itself.
func (m Member) CheckState(leaders []Group, node Node, w Welcome) error {
	if len(node.Groups) != len(leaders) {
		return &RefusedError{ID: m.ID, Reason: &LayoutError{Theirs: len(node.Groups), Ours: len(leaders)}}
	}
	for i, leader := range leaders {
		if at := node.Groups[i]; !CaughtUp(leader, at, w.Entries[i]) {
			reason := fmt.Sprintf("its store has entry %d and the one of the leader has %d", at.AppliedIndex, leader.AppliedIndex)
			return &CatchingUpError{ID: m.ID, Group: i, Reason: reason}
		}
	}
	return nil
}

// Welcome tells a node that it is a member of every group now. Until then it
// takes no part in any of them. A node that starts with an empty directory may
// have been a member before and have forgotten it, so the welcome also tells it
// what is from before: a leader of an earlier term, and everything it reads in
// the log up to an entry that was written after the group had it. When it has got
// past that one, what it reads is about now.
type Welcome struct {
	Cluster string `json:"clusterId"`
	// Began and Losses are those of History. The new member has none of the cluster
	// yet. Began is a pointer, so that a welcome without it is not one that says 0.
	// Such a welcome is refused. No release sends one: the first that can add a member
	// is also the first that restores a backup.
	Began  *uint64  `json:"began"`
	Losses []string `json:"losses"`
	// Terms and Entries have one element for each group.
	Terms   []uint64 `json:"terms"`
	Entries []uint64 `json:"entries"`
}

// NewWelcome returns the welcome of a node that a cluster has as a member in every
// group, with the groups as their leaders reported them behind a fence.
func NewWelcome(cluster Node) Welcome {
	w := Welcome{Cluster: cluster.Cluster, Began: new(cluster.Began), Losses: append([]string{}, cluster.Losses...)}
	for _, g := range cluster.Groups {
		w.Terms, w.Entries = append(w.Terms, g.Term), append(w.Entries, g.Fence)
	}
	return w
}

// Validate reports the first field that the welcome lacks. Nothing stands in for
// one: a node that did not know when the cluster was restored, or of the losses,
// would listen to members that the cluster has gone on without.
func (w Welcome) Validate() error {
	switch {
	case w.Cluster == "":
		return &InvalidMemberError{Field: "clusterId", Problem: "is required"}
	case w.Began == nil:
		return &InvalidMemberError{Field: "began", Problem: "is required, and 0 for a cluster that was never restored"}
	case w.Losses == nil:
		return &InvalidMemberError{Field: "losses", Problem: "is required, and empty for a cluster without any"}
	default:
		return nil
	}
}

// History returns the history that the new member goes on with. The welcome has to
// be valid.
func (w Welcome) History() History { return History{Began: *w.Began, Losses: w.Losses} }

// CheckLayout decides whether the welcome is one for a node with this many groups.
func (w Welcome) CheckLayout(groups int) error {
	if len(w.Terms) != groups || len(w.Entries) != groups {
		return &InvalidMemberError{Field: "terms and entries", Problem: fmt.Sprintf("must have one element for each of the %d shard groups", groups)}
	}
	return nil
}

// Held reports whether a node has applied every entry of the welcome.
func (w Welcome) Held(node Node) bool {
	if w.CheckLayout(len(node.Groups)) != nil {
		return false
	}
	for i, g := range node.Groups {
		if g.AppliedIndex < w.Entries[i] {
			return false
		}
	}
	return true
}

// ids returns the IDs of the members of the group.
func (g Group) ids() []string {
	ids := make([]string, len(g.Servers))
	for i, s := range g.Servers {
		ids[i] = s.ID
	}
	return ids
}

// OtherNodeError reports an address that another node answers.
type OtherNodeError struct {
	Addr string
	// Answers is the ID of the node that answers there, or empty when it runs
	// without Raft or a release that does not tell.
	Answers string
}

func (e *OtherNodeError) Error() string {
	if e.Answers == "" {
		return e.Addr + " answers without a node ID: it runs without raft.enabled, or an older release"
	}
	return fmt.Sprintf("%s is the node %s", e.Addr, e.Answers)
}

// OtherClusterError reports a node whose data belongs to another cluster.
type OtherClusterError struct {
	Theirs, Ours string
}

func (e *OtherClusterError) Error() string {
	return fmt.Sprintf("its data directory belongs to cluster %s and this is cluster %s; start it with an empty directory", e.Theirs, e.Ours)
}

// BuildError reports a node whose release cannot run at the version of the
// cluster.
type BuildError struct {
	Cluster clusterversion.Version
	Build   clusterversion.Range
}

func (e *BuildError) Error() string {
	return fmt.Sprintf("its release runs in clusters of version %d to %d and this one is at %d; install the release of the cluster",
		e.Build.Min, e.Build.Max, e.Cluster)
}

// LayoutError reports a node that splits its data into another number of shard
// groups than the cluster.
type LayoutError struct {
	Theirs, Ours int
}

func (e *LayoutError) Error() string {
	return fmt.Sprintf("it has %d shard groups and the cluster has %d; the number of shards is the same on every node", e.Theirs, e.Ours)
}

// AnnouncedAddressError reports a node that announces itself with another
// address than the one it would be added with. Its votes carry the one it
// announces (ADR 0011), and the other address may be somebody else's.
type AnnouncedAddressError struct {
	Group     int
	Announced string
	Given     string
}

func (e *AnnouncedAddressError) Error() string {
	return fmt.Sprintf("in group %d it announces the Raft address %s, not %s; use the address it announces, or set its own entry in raft.peers",
		e.Group, e.Announced, e.Given)
}

// LostStateError reports a voter that comes back with an empty data directory. It
// takes no part in the cluster until it is added, and that is only safe once
// nobody counts its vote: it has forgotten which writes it has confirmed.
type LostStateError struct {
	ID    string
	Group int
}

func (e *LostStateError) Error() string {
	return fmt.Sprintf("it votes in group %d and its data directory was empty when it started; remove %s first, then add it", e.Group, e.ID)
}

// NotWaitingError reports an empty node that does not wait to be added. It has taken
// itself for a founder of another cluster, or had nobody to ask (FirstStart), and it
// would not know itself that a vote it reads in the log is an old one.
type NotWaitingError struct{}

func (*NotWaitingError) Error() string {
	return "it does not wait to be added; start it with raft.join and an empty data directory"
}

// OwnGroupError reports a node that has formed a group without this cluster.
type OwnGroupError struct {
	Group   int
	Members []string
}

func (e *OwnGroupError) Error() string {
	return fmt.Sprintf("its group %d has members of its own (%s); start it with an empty data directory, without raft.bootstrap",
		e.Group, strings.Join(slices.Sorted(slices.Values(e.Members)), ", "))
}
