// Package clusterid is the identity of a cluster: the record it keeps about
// itself, what a node knows of the cluster it belongs to, and what it tells
// the other nodes about itself.
package clusterid

import (
	"encoding/json"
	"fmt"
	"sync"
)

// State is the record a cluster keeps about itself in its replicated state.
// The node that leads writes it once every member holds something of the
// cluster (internal/application/clusterrecord), so a cluster that has just
// been formed has none.
type State struct {
	// ID is generated once and identifies the cluster for good.
	ID string `json:"clusterId"`
}

// Encode returns the stored form of the record.
func (s State) Encode() []byte {
	// A struct of a string always marshals.
	encoded, _ := json.Marshal(s)
	return encoded
}

// DecodeState reads the stored form of the record.
func DecodeState(encoded []byte) (State, error) {
	var s State
	if err := json.Unmarshal(encoded, &s); err != nil {
		return State{}, &MalformedStateError{Reason: err.Error()}
	}
	if s.ID == "" {
		return State{}, &MalformedStateError{Reason: fmt.Sprintf("%q names no cluster", encoded)}
	}
	return s, nil
}

// MalformedStateError reports a cluster record that cannot be read.
type MalformedStateError struct {
	Reason string
}

func (e *MalformedStateError) Error() string { return "malformed cluster record: " + e.Reason }

// Membership is what one node knows about the cluster it is a member of: the
// cluster's ID, and whether the cluster has its record. It is safe for
// concurrent use.
type Membership struct {
	mu     sync.RWMutex
	id     string
	formed bool
}

// NewMembership returns the membership of a node. id is the cluster its data
// directory belongs to, or empty when the directory names none.
func NewMembership(id string) *Membership {
	return &Membership{id: id}
}

// ID returns the ID of the cluster, or "" while this node knows of none.
func (m *Membership) ID() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.id
}

// Formed reports whether this node holds the record of its cluster.
func (m *Membership) Formed() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.formed
}

// Check decides whether this node can be a member of the cluster that keeps
// the record s. It returns a ForeignClusterError for another cluster than the
// one this node belongs to. A node that gets it must not apply what the
// cluster sends.
func (m *Membership) Check(s State) error {
	if own := m.ID(); own != "" && own != s.ID {
		return &ForeignClusterError{Own: own, Other: s.ID}
	}
	return nil
}

// Observe takes over a record that passed Check: the node belongs to its
// cluster from now on. It reports whether the node held the record of its
// cluster before.
func (m *Membership) Observe(s State) (formed bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	formed = m.formed
	m.id, m.formed = s.ID, true
	return formed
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
// build. The leader reads it from every member before it writes the record of
// the cluster.
type Report struct {
	// DataFormat is the format of the data that the build of the node reads
	// and writes. The nodes of a cluster have the same.
	DataFormat int `json:"dataFormatVersion"`
	// Formed says that the node holds the record of its cluster: the leader has
	// heard from every member, and each of them held something of the cluster.
	Formed bool `json:"formed,omitempty"`
	// ClusterID is the cluster the node belongs to, once it has an ID.
	ClusterID string `json:"clusterId,omitempty"`
	// NodeID is raft.selfId, for a node of a Raft cluster.
	NodeID string `json:"nodeId,omitempty"`
	// Empty says that a node with Raft holds nothing of a cluster: no entry of its
	// log and no vote. It is there for the first time, or it has lost its data
	// directory. It is false once the node has either, and nil for a node without
	// Raft.
	Empty *bool `json:"empty,omitempty"`
	// Losses are the members that the cluster has gone on without, each time it had
	// lost its quorum for good, and Stayed those it went on with the last time.
	// Every member of a cluster has the same losses.
	Losses []string `json:"losses,omitempty"`
	Stayed []string `json:"stayed,omitempty"`
}

// WithoutRaft says that a server without Raft has answered. It belongs to no cluster.
func (r Report) WithoutRaft() bool { return r.NodeID == "" }
