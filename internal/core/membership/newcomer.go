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
// join. ours is every group of the cluster, and addressIn gives the Raft
// address the member has in one of them. known says that the node has the ID
// of this cluster.
func (m Member) CheckNode(ours []Group, node Node, addressIn func(group int) string, known bool) error {
	reason := m.checkGroups(ours, node, addressIn, known)
	if reason == nil {
		return nil
	}
	return &RefusedError{ID: m.ID, Reason: reason}
}

func (m Member) checkGroups(ours []Group, node Node, addressIn func(group int) string, known bool) error {
	if len(node.Groups) != len(ours) {
		return &LayoutError{Theirs: len(node.Groups), Ours: len(ours)}
	}
	for i, theirs := range node.Groups {
		if want := addressIn(i); !strings.EqualFold(theirs.Address, want) {
			return &AnnouncedAddressError{Group: i, Announced: theirs.Address, Given: want}
		}
		standing, knowsMembers := ours[i].Standing(m.ID), theirs.Standing(m.ID) != NotAdded
		switch {
		case standing == Voter && !knowsMembers:
			return &LostStateError{ID: m.ID, Group: i}
		case standing == Removed && knowsMembers && !known:
			return &OwnGroupError{Group: i, Members: theirs.ids()}
		}
	}
	return nil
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

// LostStateError reports a voter that comes back with an empty data directory.
// It has forgotten which writes it confirmed, so its vote could elect a leader
// that does not have them. Removing it takes the vote away; added again it
// votes once it has the log.
type LostStateError struct {
	ID    string
	Group int
}

func (e *LostStateError) Error() string {
	return fmt.Sprintf("it votes in group %d and its data directory is empty; remove %s first, then add it", e.Group, e.ID)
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
