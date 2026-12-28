package clusterversion

import (
	"encoding/json"
	"fmt"
	"sync"
)

// State is the record a cluster keeps about itself in its replicated state.
// The first raise writes it, so a cluster at version 0 has none: until then
// nothing in the replicated state tells it from one of the previous release.
type State struct {
	// ID is generated once and identifies the cluster for good.
	ID string `json:"clusterId"`
	// Version is the cluster version. It never goes down.
	Version Version `json:"clusterVersion"`
}

// Encode returns the stored form of the record.
func (s State) Encode() []byte {
	// A struct of a string and an integer always marshals.
	encoded, _ := json.Marshal(s)
	return encoded
}

// DecodeState reads the stored form of the record.
func DecodeState(encoded []byte) (State, error) {
	var s State
	if err := json.Unmarshal(encoded, &s); err != nil {
		return State{}, &MalformedStateError{Reason: err.Error()}
	}
	if s.ID == "" || s.Version < 0 {
		return State{}, &MalformedStateError{Reason: fmt.Sprintf("%q names no cluster or no version", encoded)}
	}
	return s, nil
}

// MalformedStateError reports a cluster record that cannot be read.
type MalformedStateError struct {
	Reason string
}

func (e *MalformedStateError) Error() string { return "malformed cluster record: " + e.Reason }

// Membership is what one node knows about the cluster it is a member of: the
// cluster's ID and, through the gate, its version. It is safe for concurrent
// use.
type Membership struct {
	build Range
	gate  *Gate

	mu sync.RWMutex
	id string
}

// NewMembership returns the membership of a node that runs a build of the
// given range. id is the cluster its data directory belongs to, or empty
// when the directory names none.
func NewMembership(build Range, id string, gate *Gate) *Membership {
	return &Membership{build: build, gate: gate, id: id}
}

// ID returns the ID of the cluster, or "" while this node knows of none.
func (m *Membership) ID() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.id
}

// Check decides whether this node can be a member of the cluster that keeps
// the record s. It returns a ForeignClusterError for another cluster than the
// one this node belongs to, and an UnsupportedError for a version its build
// cannot run at. A node that gets either must not apply what the cluster
// sends.
func (m *Membership) Check(s State) error {
	if own := m.ID(); own != "" && own != s.ID {
		return &ForeignClusterError{Own: own, Other: s.ID}
	}
	return m.build.Check(s.Version)
}

// Observe takes over a record that passed Check: the node belongs to its
// cluster from now on, and the gate rises to its version. It returns the
// version the node was at.
func (m *Membership) Observe(s State) (from Version) {
	m.mu.Lock()
	m.id = s.ID
	m.mu.Unlock()
	return m.gate.Raise(s.Version)
}

// ForeignClusterError reports a node whose data directory belongs to one
// cluster and that is configured into another. Its log and its tasks are the
// other cluster's, so joining would mix the two.
type ForeignClusterError struct {
	// Own is the cluster the data directory belongs to.
	Own string
	// Other is the cluster the node met.
	Other string
	// Peer names the member that reported the other cluster, when one did.
	Peer string
}

func (e *ForeignClusterError) Error() string {
	met := "the cluster it would join"
	if e.Peer != "" {
		met = "peer " + e.Peer
	}
	return fmt.Sprintf("the data directory belongs to cluster %s and %s is cluster %s: "+
		"attach the volume of this cluster, or start with an empty directory to join as a new node", e.Own, met, e.Other)
}

// Report is what a node tells about itself on GET /version, besides its
// build. The leader reads it from every member before it raises the version.
type Report struct {
	// Min and Max are the cluster versions the build can run at.
	Min Version `json:"minClusterVersion"`
	Max Version `json:"maxClusterVersion"`
	// Current is the cluster version as this node knows it.
	Current Version `json:"clusterVersion"`
	// Pin is raft.maxClusterVersion, when the node sets it.
	Pin *Version `json:"pinnedClusterVersion,omitempty"`
	// ClusterID is the cluster the node belongs to, once it has an ID.
	ClusterID string `json:"clusterId,omitempty"`
	// NodeID is raft.selfId, for a node of a Raft cluster.
	NodeID string `json:"nodeId,omitempty"`
	// Empty says that a node with Raft holds nothing of a cluster: no entry of its
	// log and no vote. It is there for the first time, or it has lost its data
	// directory. It is false once the node has either, and nil for a node without
	// Raft and in the answer of a release before v0.8.0, which does not tell.
	Empty *bool `json:"empty,omitempty"`
	// Losses are the members that the cluster has gone on without, each time it had
	// lost its quorum for good, and Stayed those it went on with the last time.
	// Every member of a cluster has the same losses.
	Losses []string `json:"losses,omitempty"`
	Stayed []string `json:"stayed,omitempty"`
}

// WithoutRaft says that a server without Raft has answered. It belongs to no cluster,
// and has a version of its own. A release before v0.7.0 does not tell.
func (r Report) WithoutRaft() bool { return r.Max > 0 && r.NodeID == "" }

// Accepts is the highest cluster version the node agrees to: what its build
// supports, or less when the node is pinned.
func (r Report) Accepts() Version {
	if r.Pin != nil {
		return min(r.Max, *r.Pin)
	}
	return r.Max
}
