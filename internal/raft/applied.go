package raft

import (
	"encoding/binary"
	"errors"
	"fmt"

	pebbledb "github.com/cockroachdb/pebble"
	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/storage/storeopen"
)

// hashicorp/raft takes the state machine for volatile: on every start it
// restores the newest snapshot and applies the log after it again. The state
// machine of codeQ is the Pebble store, which already holds the result, so
// that replay took the store back in time, and a voter elected meanwhile
// served nothing until it ended (#813).
//
// The state machine therefore records the last entry the state holds, under
// appliedKey, and a start resumes after it. The record is local to the node:
// it lies outside the replicated codeq/ range, so it is in no log entry and
// in no snapshot.
//
// # What the record promises
//
// Take a record of entry A. Every key of the state holds what the last entry
// up to A left there, or some entry after A writes it again. So applying the
// log from A+1 on ends in the same state as applying all of it.
//
// # Why it can be trusted
//
//  1. Applying entry A+1 keeps the promise, and the Pebble batch that applies
//     it moves the record to A+1. The state, the record and the Raft log are
//     in one store with one write-ahead log, and a crash can only cut off the
//     end of that log, with fsyncOnCommit or without. The record is never
//     ahead of the state: whoever still has the record has the batch it came
//     in and everything written before it, which includes the log entries up
//     to A, because Raft stores an entry before it applies it.
//  2. Applying an entry at or below A breaks the promise as long as the
//     record stays: a key may return to a value no later entry corrects. The
//     state machine never does. While Raft hands out the log again after a
//     start, entries up to A are skipped, and whatever takes the state back
//     (Restore, rebuild) deletes the record in the batch that empties the
//     state.
//  3. Another build does. Before v0.6.0 a start applied the log over the
//     state and left the record alone, and it may stop halfway. The record
//     carries the mark of the open that wrote it and counts only if that is
//     the open right before this one (storeopen.Marks), so every write since
//     went through this state machine. The mark of this open is as good: it
//     comes from a recovery (Recover), which runs before the group opens.
//  4. The log can change under the record. Without fsyncOnCommit a cluster
//     that loses power can lose entries it had committed, and its next leader
//     puts others in their place. The state then holds writes the cluster no
//     longer has and lacks the ones that replaced them. The term of entry A
//     in the log shows it at the start, and cutLog when it happens later.
//
// A record that fails any of these is dropped, and the start is the one every
// voter made before: the newest snapshot, then the log.
//
// # Reads during a replay
//
// Such a start takes the state back. At first it is the one of the snapshot, or
// without a snapshot a mix of the newest one and of the first entries of the log.
// This node has answered reads from a later one. So it answers none before it has
// everything again that it had (fsm.through, DB.View). What it had is in its log,
// because Raft stores an entry before it applies it: the node waits for the last
// write in the log at the start, or for an earlier one when the leader replaces the
// end of the log. The record names that write too, for a node that is stopped in the
// middle of a replay. The next start resumes there, and waits for it as well.
var appliedKey = []byte("raft/applied")

const (
	appliedRecordV1 = byte(1)
	// appliedRecordV2 is the format while the log is applied again. Releases before
	// v0.9.0 take it for no record. That is right: they apply the log again too.
	appliedRecordV2 = byte(2)
	// appliedRecordRoom is what the record adds to a batch: the key, the
	// value and their lengths. Reserving it keeps Pebble from growing, and so
	// copying, the batch of every entry.
	appliedRecordRoom = 64
)

// entryID names a log entry. The zero value names none: Raft counts from one.
type entryID struct{ index, term uint64 }

// appliedRecord is the value under appliedKey.
type appliedRecord struct {
	last   entryID
	opener uint64 // mark of the open that wrote the record
	// through is the last write that the state had before the log was applied to it
	// again, while it lacks that one. Otherwise it is zero.
	through uint64
}

func (r appliedRecord) encode() []byte {
	numbers, format := []uint64{r.last.index, r.last.term, r.opener}, appliedRecordV1
	if r.through != 0 {
		numbers, format = append(numbers, r.through), appliedRecordV2
	}
	out := make([]byte, 1, 1+8*len(numbers))
	out[0] = format
	for _, n := range numbers {
		out = binary.BigEndian.AppendUint64(out, n)
	}
	return out
}

func decodeAppliedRecord(value []byte) (appliedRecord, bool) {
	number := func(i int) uint64 { return binary.BigEndian.Uint64(value[1+8*i:]) }
	var r appliedRecord
	switch {
	case len(value) == 1+3*8 && value[0] == appliedRecordV1:
	case len(value) == 1+4*8 && value[0] == appliedRecordV2:
		r.through = number(3)
	default:
		return appliedRecord{}, false
	}
	r.last, r.opener = entryID{index: number(0), term: number(1)}, number(2)
	return r, r.last.index != 0
}

// KeepRecord carries the record of a store over to this open of it. The server calls
// it as soon as a store is open that Raft is going to run on, and opens the group
// later. A process that is killed in between leaves a record that this build vouches
// for. Without it, the record would look as if another build had opened the store
// (appliedKey, 3), and the next start would apply the whole log again.
//
// A record that does not count is left for the start of the group, which drops it.
func KeepRecord(store *pebbledb.DB, marks storeopen.Marks) error {
	record, recorded, err := readRecord(store)
	if err != nil || !recorded || marks.Previous == 0 || record.opener != marks.Previous {
		return err
	}
	record.opener = marks.Current
	if err := store.Set(appliedKey, record.encode(), pebbledb.Sync); err != nil {
		return fmt.Errorf("renew applied record: %w", err)
	}
	return nil
}

// StartPoint tells how the state machine of a voter came up.
type StartPoint struct {
	// Resumed is the last log entry the store already held. Zero means the
	// state is built again from the newest snapshot and the log after it.
	Resumed uint64
	// Snapshot is the index of the newest snapshot, zero without one.
	Snapshot uint64
	// Replay is why the state is built again. It is empty for a voter that
	// resumed and for one that has no log yet.
	Replay string
	// BackupOf is set when this start has formed a group with the state of a
	// backup: the ID of the cluster the backup was taken of. The log begins with
	// entry Resumed.
	BackupOf string
}

// Why a start does not resume. They go to the operator's log.
const (
	replayNoRecord  = "the store has no record of its last applied entry, as after an upgrade from a release before v0.6.0"
	replayReopened  = "the store was opened by another release or without Raft since its last applied entry was recorded"
	replaySnapshot  = "the newest snapshot is ahead of the store"
	replayLogDiffer = "the log does not hold the entry the store was built up to"
)

// start decides how the state machine comes up, before Raft runs. It resumes
// after the recorded entry or has Raft build the state again, and leaves a
// record this open vouches for, or none.
func (f *fsm) start(marks storeopen.Marks) (StartPoint, error) {
	snapshot, err := newestSnapshot(f.snapshots)
	if err != nil {
		return StartPoint{}, err
	}
	record, recorded, err := readRecord(f.pebble)
	if err != nil {
		return StartPoint{}, err
	}
	replay, err := f.whyReplay(record, recorded, marks, snapshot)
	if err != nil {
		return StartPoint{}, err
	}
	f.opener = marks.Current
	f.recording.Store(marks.Current != 0)
	f.reached.Store(snapshot.index)
	if replay != "" {
		if err := f.writer.Delete(appliedKey); err != nil {
			return StartPoint{}, fmt.Errorf("drop applied record: %w", err)
		}
		return f.replayPoint(snapshot, replay)
	}
	if err := f.takeUp(record); err != nil {
		return StartPoint{}, err
	}
	if record.last.index > snapshot.index {
		f.resume = record.last
	}
	return StartPoint{Resumed: record.last.index, Snapshot: snapshot.index}, nil
}

// takeUp goes on from a record that describes the state. If it was written during a
// replay, the state is as far back as that had come.
func (f *fsm) takeUp(record appliedRecord) error {
	last, err := f.log.LastIndex()
	if err != nil {
		return fmt.Errorf("last log entry: %w", err)
	}
	// The end of the log can have been replaced since.
	through, err := f.lastWrite(record.last.index, min(record.through, last))
	if err != nil {
		return err
	}
	f.goBack(through)
	renewed := appliedRecord{last: record.last, opener: f.opener, through: through}
	if renewed == record {
		return nil
	}
	if err := f.writer.Set(appliedKey, renewed.encode()); err != nil {
		return fmt.Errorf("renew applied record: %w", err)
	}
	return nil
}

// replayPoint describes a start that does not resume. A voter without a log
// and a snapshot has nothing to replay.
func (f *fsm) replayPoint(snapshot entryID, why string) (StartPoint, error) {
	last, err := f.log.LastIndex()
	if err != nil {
		return StartPoint{}, fmt.Errorf("last log entry: %w", err)
	}
	if last == 0 && snapshot.index == 0 {
		return StartPoint{}, nil
	}
	through, err := f.lastWriteBehind(snapshot)
	if err != nil {
		return StartPoint{}, err
	}
	f.goBack(through)
	return StartPoint{Snapshot: snapshot.index, Replay: why}, nil
}

// lastWriteBehind returns the last entry with writes in the log behind a snapshot, or
// zero when there is none. If the log has another entry in the place of the last one
// in the snapshot, the leader replaces what follows it, and it counts for nothing.
func (f *fsm) lastWriteBehind(snapshot entryID) (uint64, error) {
	last, err := f.log.LastIndex()
	if err != nil {
		return 0, fmt.Errorf("last log entry: %w", err)
	}
	if last <= snapshot.index {
		return 0, nil
	}
	var entry hraft.Log
	err = f.log.GetLog(snapshot.index, &entry)
	switch {
	case errors.Is(err, hraft.ErrLogNotFound): // the log begins behind the snapshot
	case err != nil:
		return 0, fmt.Errorf("log entry %d: %w", snapshot.index, err)
	case entry.Term != snapshot.term:
		return 0, nil
	}
	return f.lastWrite(snapshot.index, last)
}

// lastWrite returns the last entry with writes in the log after one entry, up to and
// including another, or zero when there is none.
func (f *fsm) lastWrite(after, through uint64) (uint64, error) {
	for index := through; index > after; index-- {
		var entry hraft.Log
		err := f.log.GetLog(index, &entry)
		if errors.Is(err, hraft.ErrLogNotFound) {
			break
		}
		if err != nil {
			return 0, fmt.Errorf("log entry %d: %w", index, err)
		}
		if hasWrites(&entry) {
			return index, nil
		}
	}
	return 0, nil
}

// whyReplay returns why the record does not describe the state, or "" when it
// does.
func (f *fsm) whyReplay(record appliedRecord, recorded bool, marks storeopen.Marks, snapshot entryID) (string, error) {
	switch {
	case !recorded:
		return replayNoRecord, nil
	case record.opener != marks.Current && (marks.Previous == 0 || record.opener != marks.Previous):
		return replayReopened, nil
	case record.last.index < snapshot.index:
		return replaySnapshot, nil
	case record.last == snapshot:
		return "", nil
	}
	// The log keeps every entry after the newest snapshot. If the recorded
	// one is there with its term, so are all entries the state was built
	// from: two logs that agree on an entry agree on everything before it.
	var entry hraft.Log
	err := f.log.GetLog(record.last.index, &entry)
	switch {
	case errors.Is(err, hraft.ErrLogNotFound):
		return replayLogDiffer, nil
	case err != nil:
		return "", fmt.Errorf("recorded log entry: %w", err)
	case entry.Term != record.last.term || record.last.index == snapshot.index:
		return replayLogDiffer, nil
	}
	return "", nil
}

// readRecord returns the record of a store, or of a view of it.
func readRecord(store pebbledb.Reader) (appliedRecord, bool, error) {
	value, closer, err := store.Get(appliedKey)
	if errors.Is(err, pebbledb.ErrNotFound) {
		return appliedRecord{}, false, nil
	}
	if err != nil {
		return appliedRecord{}, false, fmt.Errorf("read applied record: %w", err)
	}
	defer closer.Close()
	record, ok := decodeAppliedRecord(value)
	return record, ok, nil
}

// newestSnapshot names the entry the newest snapshot was taken at: the one a
// start restores.
func newestSnapshot(store hraft.SnapshotStore) (entryID, error) {
	snapshots, err := store.List()
	if err != nil {
		return entryID{}, fmt.Errorf("list snapshots: %w", err)
	}
	if len(snapshots) == 0 {
		return entryID{}, nil
	}
	return entryID{index: snapshots[0].Index, term: snapshots[0].Term}, nil
}

// holds reports whether the state already has the writes of entry: true for
// every entry up to the recorded one while Raft hands out the log again after
// a start that resumed. The caller holds f.mu.
//
// Skipping a write that the state lacks would lose it without a trace. cutLog
// sees every log that changes under the record; this looks at the entry once
// more. Terms never go down along a log, so an entry up to the recorded one
// with a later term, or another entry in its place, comes from a log the state
// was not built from. That covers whatever a leader elected after the record
// was made proposes itself, this node included.
func (f *fsm) holds(entry *hraft.Log) bool {
	recorded := f.resume
	switch {
	case recorded.index == 0:
		return false
	case entry.Index < recorded.index && entry.Term <= recorded.term:
		f.reached.Store(entry.Index)
		return true
	case entry.Index == recorded.index && entry.Term == recorded.term:
		// Raft has confirmed everything the state holds.
		f.reached.Store(entry.Index)
		f.resume = entryID{}
		return true
	}
	f.rebuild("an entry was replaced", entry.Index)
	return false
}

// cutLog runs before Raft drops the entries from index from on, because the
// leader's log contradicts them. handedOver is the last entry Raft has passed
// to the state machine. Such entries were never committed, and the state does
// not hold them, unless the cluster has lost what it had committed (see
// appliedKey, 4).
//
// If this start resumed from a state that holds some of them, the state is
// built again now, as a start without a record would have done. If they were
// handed over in this run, nothing can take them back while Raft runs; the
// record goes, so that the next start builds the state again.
//
// While the log is applied again, reads do not wait for an entry that is dropped.
func (f *fsm) cutLog(from, handedOver uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.resume.index != 0 && from <= f.resume.index {
		f.rebuild("the leader's log replaces them", from)
	}
	if f.through.Load() >= from {
		through, err := f.lastWrite(max(f.reached.Load(), f.resume.index), from-1)
		switch {
		case err != nil:
			return err
		case through == 0:
			f.finish()
		default:
			f.through.Store(through)
		}
	}
	if from > handedOver {
		return nil
	}
	f.recording.Store(false)
	if err := f.writer.Delete(appliedKey); err != nil {
		return fmt.Errorf("drop applied record: %w", err)
	}
	return nil
}

// rebuild replaces the state by what the newest snapshot and the log say, up
// to the last entry Raft has handed over: the start every voter made before
// the record existed. The entries from index from on are the ones that were
// lost. It only runs while the state machine resumes, when no snapshot is taken
// and the log after the newest one is complete. The caller holds f.mu.
//
// If the snapshot or the log cannot be read the voter stops, as Raft does
// when its log fails it. The record is gone by then, so the next start does
// not come back to this place: it begins from a snapshot, the newest one Raft
// can read.
func (f *fsm) rebuild(why string, from uint64) {
	f.logger.Warn("raft: the store holds log entries that the cluster has lost; building it again from the newest snapshot and the log",
		"appliedIndex", f.resume.index, "reason", why)
	if err := f.replay(f.reached.Load(), from-1); err != nil {
		panic(fmt.Errorf("raft: cannot build the state again: %w", err))
	}
}

// replay empties the state, restores the newest snapshot and applies the log
// after it, up to and including entry handed. The state had the entries up to
// had, and Raft hands over the rest of those.
func (f *fsm) replay(handed, had uint64) error {
	if err := f.clear(); err != nil {
		return err
	}
	snapshot, err := f.restoreNewest()
	if err != nil {
		return err
	}
	through, err := f.lastWrite(snapshot, had)
	if err != nil {
		return err
	}
	f.through.Store(through)
	for next := snapshot + 1; next <= handed; {
		var entries []*hraft.Log
		entries, next, err = f.readLog(next, handed)
		// What was read is applied first, so that the record says how far the
		// state has come.
		if err := errors.Join(errors.Join(f.apply(entries)...), err); err != nil {
			return err
		}
	}
	if through <= f.reached.Load() {
		f.finish()
	}
	return nil
}

// readLog returns the log entries with writes from an index on, up to and
// including entry through, that share a commit. next is the first entry that
// it has not looked at.
func (f *fsm) readLog(from, through uint64) (entries []*hraft.Log, next uint64, err error) {
	size := 0
	for next = from; next <= through; next++ {
		entry := new(hraft.Log)
		if err := f.log.GetLog(next, entry); err != nil {
			return entries, next, fmt.Errorf("log entry %d: %w", next, err)
		}
		if !hasWrites(entry) {
			continue
		}
		if size += len(entry.Data); size > maxApplyBytes && len(entries) > 0 {
			break
		}
		entries = append(entries, entry)
	}
	return entries, next, nil
}

// restoreNewest loads the newest snapshot into the empty state and returns the
// entry it was taken at, or zero when there is none.
func (f *fsm) restoreNewest() (uint64, error) {
	snapshots, err := f.snapshots.List()
	if err != nil {
		return 0, fmt.Errorf("list snapshots: %w", err)
	}
	if len(snapshots) == 0 {
		f.recording.Store(f.opener != 0)
		return 0, nil
	}
	_, source, err := f.snapshots.Open(snapshots[0].ID)
	if err != nil {
		return 0, fmt.Errorf("open snapshot: %w", err)
	}
	defer source.Close()
	return snapshots[0].Index, f.restore(source, snapshots[0].Index)
}
