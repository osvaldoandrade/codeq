package raft

import (
	"fmt"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
)

// How a restored state enters Raft
//
// A restore (internal/restore) leaves a store that holds the state of a cluster
// and nothing of Raft: no log, no term, no snapshot. Its mark
// (datadir.Restored) says so.
//
// # Why Raft must not simply start on it
//
// Raft replicates its log and not the store. A node that bootstraps writes the
// first entry of a new log, leads, and serves the tasks it finds in its store.
// Then a member is added. The log goes back to its first entry, so the member
// gets the log and nothing else, and never hears of what was in the store
// before. Nothing fails until the member takes over: the restored tasks are
// gone.
//
// So the restored state becomes a Raft snapshot, and the log begins behind it.
// A leader that is asked for entries it does not have sends its snapshot, which
// is how a new member of any older cluster gets the state too.
//
// # What is written, and in which order
//
// The first start with Raft does this for each shard, after the transport is
// open, which knows the address this node announces, and before Raft runs:
//
//  1. Snapshots in the directory of the shard are removed. Raft has never run
//     on this store, so they can only come from an attempt that ended early.
//  2. The state is written as a snapshot. Its configuration has one voter: this
//     node, by its ID and its address. The snapshot store syncs it, and gives
//     it its name last.
//  3. One batch, synced, makes the store that of a member: the entry of the log
//     that the snapshot covers, which holds the same configuration, as
//     bootstrapping would write it; the term; the record of the last applied
//     entry, so that the state is not loaded from the snapshot it was just
//     written to; and the mark is removed.
//
// Raft then starts as it does on every node with a snapshot.
//
// # What a crash leaves behind
//
//   - During 1 or 2 the mark is still there, and nothing of Raft. The next start
//     begins with 1 again. A snapshot that is not finished has a name of its own
//     and is removed before the store opens (ReclaimSnapshotsBeforeOpen).
//   - Between 2 and 3 there is a finished snapshot as well. It is removed too and
//     not used: the node may have run without Raft in between, and then its
//     store has moved on.
//   - After 3 this start is like any other.
//
// Every shard is on its own. When a start ends in the middle, some shards are
// members of their group and the others still have the mark.
//
// The node has to be the one that forms the cluster (raft.bootstrap). Any other
// would wait for a leader that has another state, so it is refused.
//
// # Where the log begins
//
// The index and the term of the first entry are the time of that start, in
// microseconds since 1970.
//
// Raft takes two logs that have an entry with the same index and the same term
// for one log, up to that entry, and appends to it. That holds within a cluster.
// Between two clusters nothing guarantees it, and it must never happen: a leader
// of the old cluster that still finds this node under its address would go on
// writing the old log into the new state, and a node with an old volume that is
// added would keep the tasks it has. Every log that is bootstrapped begins with
// entry 1 of term 1. The position of the capture is one the old cluster has gone
// through, and one that every other restore of the archive would choose again.
//
// No cluster writes a million entries a second, or elects a million leaders, as
// long as it lives. So a log that began earlier has not come as far as this
// moment, and each restore begins at a place of its own. A clock that is wrong
// does no more than take that away: the log never begins at or before the
// position of the capture.
//
// Nothing in the state or in the protocol depends on where a log begins. What
// goes through a log has to start at its first entry, not at 1.

// RestoredError refuses to run Raft on a store whose state is from a backup and
// in no Raft log.
type RestoredError struct {
	Path string
}

func (e *RestoredError) Error() string {
	return fmt.Sprintf("the store in %s holds the state of a backup, which is in no Raft log: "+
		"members added to this node would never get it, so it does not start with Raft; start it with raft.enabled false", e.Path)
}

// refuseRestored returns a RestoredError for a store with a restored state.
func refuseRestored(db *pebbledb.DB, path string) error {
	marker, _, err := datadir.ReadMarker(db)
	if err != nil {
		return err
	}
	if marker.Restored != nil {
		return &RestoredError{Path: path}
	}
	return nil
}
