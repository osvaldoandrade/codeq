package raft

import (
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"

	pebbledb "github.com/cockroachdb/pebble"
	hraft "github.com/hashicorp/raft"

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
// The first start with Raft does this for each shard, before anything of Raft
// runs:
//
//  1. Snapshots in the directory of the shard are removed. Raft has never run
//     on this store, so they can only come from an attempt that ended early.
//  2. The state is written as a snapshot. Its configuration has one voter: this
//     node, by its ID and the address the others reach it at. The snapshot store
//     syncs it, and gives it its name last.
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
// The index and the term of the first entry are the first term of the new cluster
// (Config.Since). That is the time of its first start, in microseconds since 1970
// (membership.Begin). A start that goes on after an interruption has the same one.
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
// moment, and each restore begins at a place of its own. With a clock that is wrong
// the log still begins behind the position of the capture, and in a term that the old
// cluster has not come to (membership.Begin says what is lost).
//
// The term also keeps the nodes of the old cluster out. One that still runs, or
// comes back with its machine, finds this node, or one that was added to it, under
// the address of a member it knew. Raft does not ask it which cluster it is from.
// It would answer with the term of this group. The old cluster would take that
// over, so its next leader would be ahead, and would be followed. If its log no
// longer began with entry 1 it would send its snapshot: the restored state would
// be replaced by the old one, and the members of this group by those of the old
// cluster. So a member of a restored group hears no term from before the first one
// (hearing).
//
// Nothing in the state or in the protocol depends on where a log begins, with
// one exception: it must not be at 1. The first request to an empty member goes
// back to entry 1, and a leader that has it sends it instead of the snapshot.
// What goes through a log has to start at its first entry, not at 1.

// RestoredError refuses a start with Raft on a store whose state is from a
// backup, on a node that does not form a cluster.
type RestoredError struct {
	Path string
}

func (e *RestoredError) Error() string {
	return fmt.Sprintf("the store in %s holds the state of a backup, and a cluster has to begin with it: "+
		"set raft.bootstrap to true on this node, and on no other, or run it without Raft (docs/recovery.md)", e.Path)
}

// comeUp decides how the state machine starts. The state of a backup becomes
// that of the first member of a group before.
func (d *DB) comeUp(files raftFiles) (StartPoint, error) {
	marker, _, err := datadir.ReadMarker(d.pebble)
	if err != nil {
		return StartPoint{}, err
	}
	if marker.Restored == nil {
		return d.fsm.start(d.cfg.StoreMarks)
	}
	if err := d.formGroup(files.snaps, *marker.Restored); err != nil {
		return StartPoint{}, fmt.Errorf("form a group with the state of a backup: %w", err)
	}
	// The record of the last applied entry is from this open of the store, and
	// not from the one before.
	marks := d.cfg.StoreMarks
	marks.Previous = marks.Current
	start, err := d.fsm.start(marks)
	start.BackupOf = marker.Restored.ClusterID
	return start, err
}

// formGroup makes the store that of a group with this node as its only member
// and with the state of the backup behind its log.
func (d *DB) formGroup(snapshots hraft.SnapshotStore, from datadir.Restored) error {
	if !d.cfg.Bootstrap {
		return &RestoredError{Path: d.cfg.Path}
	}
	address := d.cfg.selfAddr()
	if err := ValidateAdvertiseAddr(address); err != nil {
		return fmt.Errorf("the members that are added need an address of this node: "+
			"give raft.bindAddr one, or with raft.muxEnabled its own entry in raft.peers: %w", err)
	}
	if d.cfg.Since == 0 {
		return errors.New("the first term of the cluster is not set")
	}
	if member, err := HasState(d.pebble); err != nil {
		return err
	} else if member {
		// No start leaves both behind, and which of them is right is unknown.
		return fmt.Errorf("the store in %s has a Raft log as well: restore the backup into an empty directory", d.cfg.Path)
	}
	if _, err := removeSnapshots(filepath.Join(snapshotDirName(d.cfg.Path), "snapshots"), func(string) bool { return true }); err != nil {
		return err
	}
	members := hraft.Configuration{Servers: []hraft.Server{
		{Suffrage: hraft.Voter, ID: hraft.ServerID(d.cfg.SelfID), Address: hraft.ServerAddress(address)},
	}}
	d.fsm.logger.Info("raft: the store holds the state of a backup; writing it as the snapshot that a new group begins with", "dir", d.cfg.Path)
	first := entryID{index: max(d.cfg.Since, from.Index+1), term: max(d.cfg.Since, from.Term+1)}
	if err := d.snapshotState(snapshots, first, members); err != nil {
		return fmt.Errorf("write the state as a snapshot, which takes as much room again: %w", err)
	}
	return d.beginLog(first, members)
}

// snapshotState writes the state of the store as a snapshot that covers the log
// up to an entry.
func (d *DB) snapshotState(snapshots hraft.SnapshotStore, last entryID, members hraft.Configuration) error {
	// Nothing is sent. The snapshot asks a transport how to spell an address.
	_, spelling := hraft.NewInmemTransport("")
	sink, err := snapshots.Create(hraft.SnapshotVersionMax, last.index, last.term, members, last.index, spelling)
	if err != nil {
		return err
	}
	state := &fsmSnapshot{snap: d.pebble.NewSnapshot()}
	defer state.Release()
	return state.Persist(sink)
}

// beginLog makes the store that of a member whose log begins with an entry that
// holds the members. A snapshot covers it.
func (d *DB) beginLog(first entryID, members hraft.Configuration) error {
	entry, err := encodeLog(&hraft.Log{
		Index: first.index, Term: first.term, Type: hraft.LogConfiguration, Data: hraft.EncodeConfiguration(members),
	})
	if err != nil {
		return err
	}
	b := d.pebble.NewBatch()
	defer func() { _ = b.Close() }()
	err = errors.Join(
		b.Set(logKey(first.index), entry, nil),
		b.Set(stableKey(termKey), binary.BigEndian.AppendUint64(nil, first.term), nil),
		b.Set(appliedKey, appliedRecord{last: first, opener: d.cfg.StoreMarks.Current}.encode(), nil),
		datadir.EndRestored(d.pebble, b),
	)
	if err != nil {
		return err
	}
	// The members that are added build on this log. It must not begin anew.
	if err := b.Commit(pebbledb.Sync); err != nil {
		return fmt.Errorf("begin the log: %w", err)
	}
	return nil
}
