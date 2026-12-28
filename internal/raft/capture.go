package raft

import (
	"context"
	"errors"

	pebbledb "github.com/cockroachdb/pebble"
)

// Capture is what the state of a group was at one moment.
type Capture struct {
	// Index and Term name the entry of the log that made the last write in the
	// state. When this node has loaded the state from a snapshot and nothing was
	// written since, they are those of the snapshot, and zero when nothing was
	// ever written.
	Index, Term uint64
	// State is a view of the store that later writes do not change. The caller
	// closes it. Until then Pebble keeps what the view shows on the disk.
	State *pebbledb.Snapshot
}

// ErrStateInDoubt refuses to capture a state that may not be what the log of
// the group makes it: a write could not be applied, or the group has lost
// entries it had committed (see appliedKey, 4). A backup of such a state would
// hold a write that the group does not have, or lack one that was acknowledged.
var ErrStateInDoubt = errors.New("raft: the state of this node may differ from what the group has committed: " +
	"restart the node, which builds its state again, or let another node lead")

// Capture waits until the store of this node, which has to lead the group,
// holds every write that was committed before the call, and takes a view of it.
// The view holds nothing that is not committed: a leader writes to its store
// like every other node, when it applies an entry of the log.
//
// It costs the group one entry of the log, which holds nothing, and takes no
// lock that a write waits for, except the one Pebble needs for a moment to
// begin a view. A node that does not lead gets an ApplyError with
// domain.ErrLeaderUnavailable.
func (d *DB) Capture(ctx context.Context) (*Capture, error) {
	epoch := d.LeadershipEpoch()
	// Before the view: a snapshot taken after it could be ahead of it.
	loaded, err := newestSnapshot(d.fsm.snapshots)
	if err != nil {
		return nil, err
	}
	if err := d.Barrier(ctx); err != nil {
		return nil, err
	}
	state := d.pebble.NewSnapshot()
	last, err := d.vouch(state, loaded, epoch)
	if err != nil {
		_ = state.Close()
		return nil, err
	}
	return &Capture{Index: last.index, Term: last.term, State: state}, nil
}

// vouch checks that a view shows what the group had committed when it was
// taken, and returns the entry it goes up to. A node that has led in one term
// from before the barrier until after the view got no snapshot and no other log
// in between.
func (d *DB) vouch(state *pebbledb.Snapshot, loaded entryID, epoch uint64) (entryID, error) {
	if !d.IsLeader() || d.LeadershipEpoch() != epoch {
		return entryID{}, notWritten(ErrNotLeader)
	}
	if !d.fsm.recording.Load() {
		return entryID{}, ErrStateInDoubt
	}
	record, found, err := readRecord(state)
	if err != nil {
		return entryID{}, err
	}
	if !found {
		return loaded, nil
	}
	return record.last, nil
}
