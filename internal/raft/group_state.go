package raft

import (
	"time"

	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
)

// GroupState returns what this node knows of its group now. It asks no other
// node, so it answers while the group has no leader too, and after Close.
func (d *DB) GroupState() metrics.RaftGroup {
	applied := d.fsm.holdsUpTo(d.raft.AppliedIndex())
	named, _ := d.hearing.lead.committed()
	state := metrics.RaftGroup{
		Leader:       d.IsLeader(),
		Term:         d.raft.CurrentTerm(),
		AppliedIndex: applied,
		// A node that starts knows no commit index until the leader names one,
		// but what it has applied was committed. What the leader names can be
		// far ahead of the log of this node.
		CommitIndex: max(d.raft.CommitIndex(), applied, named),
		SnapshotAt:  d.snaps.latest.Load().takenAt(),
		Voters:      d.voters(),
	}
	if !state.Leader {
		state.LastContact = d.sinceContact()
	}
	return state
}

// sinceContact is how long ago this node heard from a leader, or how long it
// has been waiting to hear from the first one.
func (d *DB) sinceContact() time.Duration {
	heard := d.raft.LastContact()
	if heard.IsZero() {
		heard = d.opened
	}
	return time.Since(heard)
}

// voters counts the members that vote in the group's latest configuration.
func (d *DB) voters() int {
	f := d.raft.GetConfiguration()
	if f.Error() != nil {
		return 0
	}
	n := 0
	for _, server := range f.Configuration().Servers {
		if server.Suffrage == hraft.Voter {
			n++
		}
	}
	return n
}
