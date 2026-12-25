package raft

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"

	pebbledb "github.com/cockroachdb/pebble"
	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
	"github.com/osvaldoandrade/codeq/internal/storage/statecopy"
	"github.com/osvaldoandrade/codeq/internal/storage/statestream"
	"github.com/osvaldoandrade/codeq/internal/storage/walsync"
)

// fsm implements hashicorp/raft.FSM over a Pebble store.
//
// Apply receives committed raft log entries. The Data field is the
// output of pebble.Batch.Repr() produced by the leader (see db.go
// CommitBatch in T6). FSM.Apply turns those bytes back into a Pebble
// batch via SetRepr and commits it. Every replica in the cluster runs
// the same Apply on the same input, so all Pebble stores converge to
// the same state. The batch also records which entry it applied, so a
// restarted voter resumes from what its store holds (see appliedKey).
//
// Snapshot captures a consistent view of the codeq/ keyspace via
// pebble.NewSnapshot and streams it through the SnapshotSink using the
// format of internal/storage/statestream. Restore reverses that — wipes the
// existing codeq/ range and re-populates from the stream.
//
// raft guarantees Apply is serialized; Snapshot may run concurrently
// with Apply (raft creates the pebble.Snapshot inside our Snapshot()
// before returning the FSMSnapshot, so the view is point-in-time).
type fsm struct {
	pebble      *pebbledb.DB
	writer      *walsync.Writer
	beforeApply func(index uint64)  // see Config.BeforeApply
	applied     func(writes []byte) // see Config.Applied
	logger      *slog.Logger

	// The snapshots and the log Raft runs on: what a start compares the
	// record with, and what rebuild reads.
	snapshots hraft.SnapshotStore
	log       hraft.LogStore

	// mu serializes what Raft calls from its state machine goroutine (Apply,
	// Snapshot, Restore) with cutLog, which runs on its main one. It guards
	// everything below.
	mu sync.Mutex
	// opener is the mark of this open of the store, and recording is whether
	// applied entries carry the record. It is off when the mark is unknown,
	// and whenever the state is not what the entries up to the last applied
	// one make it: during a restore, and after an entry could not be applied.
	// Capture reads it without the lock.
	opener    uint64
	recording atomic.Bool
	// resume is the entry the store held when it was opened, until Raft has
	// handed out the log up to it again; zero otherwise.
	resume entryID
	// reached is the last write Raft has handed over, or the entry of the
	// newest snapshot before the first one. Zero while the state is empty.
	// holdsUpTo reads it without the lock.
	reached atomic.Uint64

	// reading is held by whoever reads the log while Raft may close, and
	// closed ends that.
	reading sync.RWMutex
	closed  bool
}

func newFSM(w *walsync.Writer) *fsm {
	return &fsm{pebble: w.DB(), writer: w, logger: slog.Default()}
}

// hasWrites reports whether a log entry carries a batch for the state.
// Non-LogCommand entries (LogNoop, LogBarrier, LogConfiguration) and empty
// payloads do not, and nothing about the record depends on them.
func hasWrites(entry *hraft.Log) bool {
	return entry != nil && entry.Type == hraft.LogCommand && len(entry.Data) > 0
}

// Apply turns a committed raft log entry into a Pebble batch commit.
// Returns nil on success or an error explaining the failure. The caller
// retrieves the return value via raft.ApplyFuture.Response().
//
// Entries without writes are no-ops — raft expects FSM.Apply to be defensive
// against these even though the runFSM dispatcher filters most of them. An
// entry the state already holds is skipped: after a restart Raft hands out
// the log again from the newest snapshot.
func (f *fsm) Apply(log *hraft.Log) any {
	if !hasWrites(log) {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.holds(log) {
		return nil
	}
	if err := f.apply(log); err != nil {
		return err
	}
	return nil
}

// apply commits the writes of one entry, and the record that the state holds
// it, in one batch. The caller holds f.mu.
func (f *fsm) apply(log *hraft.Log) error {
	if f.beforeApply != nil {
		f.beforeApply(log.Index)
	}
	// Copy the slice before handing it to pebble — Batch.SetRepr takes
	// ownership of its argument and raft's log buffers are reused on
	// the next dispatch.
	repr := make([]byte, len(log.Data), len(log.Data)+appliedRecordRoom)
	copy(repr, log.Data)

	batch := f.pebble.NewBatch()
	defer batch.Close()
	err := batch.SetRepr(repr)
	if err == nil && f.recording.Load() {
		record := appliedRecord{last: entryID{index: log.Index, term: log.Term}, opener: f.opener}
		err = batch.Set(appliedKey, record.encode(), nil)
	}
	if err != nil {
		// The state lacks this entry from here on. The record stays at the
		// one before, so the next start applies it again.
		f.recording.Store(false)
		return fmt.Errorf("fsm apply: SetRepr: %w", err)
	}
	if err := f.writer.Commit(batch); err != nil {
		f.recording.Store(false)
		return fmt.Errorf("fsm apply: commit: %w", err)
	}
	f.reached.Store(log.Index)
	f.noteApplied(log.Data)
	return nil
}

// holdsUpTo returns the last entry the state holds, of those up to handed, the
// last one Raft has handed over. Raft counts an entry as applied when it goes
// into the queue of the state machine, and that queue has room for thousands:
// a node that gets a long log at once is behind it for seconds.
//
// Entries without writes never get here (hasWrites). The state holds them when
// it holds every write before them, so the log says how far it is.
//
// While a snapshot replaces the state, the state is empty and holds nothing that
// the log does not have any more. A group without a single write looks the same
// once its log is cut, which takes thousands of elections; it says zero until
// the first write.
func (f *fsm) holdsUpTo(handed uint64) uint64 {
	f.reading.RLock()
	defer f.reading.RUnlock()
	reached := f.reached.Load()
	if f.closed {
		return min(reached, handed)
	}
	for i := reached + 1; i <= handed; i++ {
		var entry hraft.Log
		err := f.log.GetLog(i, &entry)
		if errors.Is(err, hraft.ErrLogNotFound) && reached != 0 {
			continue // cut off behind a snapshot of the state
		}
		if err != nil || hasWrites(&entry) {
			return i - 1
		}
	}
	return handed
}

// lastEntry returns the last entry of the log, while Raft runs.
func (f *fsm) lastEntry() (membership.Entry, error) {
	f.reading.RLock()
	defer f.reading.RUnlock()
	if f.closed {
		return membership.Entry{}, errClosing
	}
	return lastEntry(f.log, f.snapshots)
}

// close ends the reads of the log. The store may close after it.
func (f *fsm) close() {
	f.reading.Lock()
	defer f.reading.Unlock()
	f.closed = true
}

// noteApplied reports a change of the store. nil stands for any change.
func (f *fsm) noteApplied(writes []byte) {
	if f.applied != nil {
		f.applied(writes)
	}
}

// errResuming refuses a snapshot while Raft hands out entries the state
// already holds. Raft labels a snapshot with the last entry it has handed
// over, and the state is ahead of it. Raft tries again later.
var errResuming = errors.New("the state is ahead of the log entries handed over since the start")

// Snapshot returns a point-in-time snapshot of the FSM state. The
// pebble.Snapshot is created inside Snapshot() (synchronous with the
// raft FSM lock) and held by the returned fsmSnapshot until Persist or
// Release runs.
func (f *fsm) Snapshot() (hraft.FSMSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.resume.index != 0 {
		return nil, errResuming
	}
	snap := f.pebble.NewSnapshot()
	return &fsmSnapshot{snap: snap}, nil
}

// Restore loads FSM state from a snapshot stream. Called by raft on
// startup or after an install_snapshot RPC. The reader carries the
// format statecopy.Write produces.
func (f *fsm) Restore(rc io.ReadCloser) error {
	defer rc.Close()
	f.mu.Lock()
	defer f.mu.Unlock()
	// Raft does not say which one it is. It restores the newest, and the
	// leader sends one only when it is newer than what is here.
	snapshot, err := newestSnapshot(f.snapshots)
	if err != nil {
		return fmt.Errorf("fsm restore: %w", err)
	}
	return f.restore(rc, snapshot.index)
}

// restore replaces the state with the snapshot taken at entry at. A stream that
// is no snapshot of this version is refused before anything changes. From the
// moment the state is emptied until the snapshot is loaded there is no record,
// so a start that finds a half-loaded state restores the snapshot again; the
// next entry applied after it makes the new record. The caller holds f.mu.
func (f *fsm) restore(r io.Reader, at uint64) error {
	entries, err := statestream.NewReader(r)
	if err != nil {
		return fmt.Errorf("fsm restore: %w", err)
	}
	if err := f.clear(); err != nil {
		return fmt.Errorf("fsm restore: %w", err)
	}
	err = statecopy.Load(entries, f.writer, nil)
	f.noteApplied(nil) // a reader may have seen the state while it was empty
	if err != nil {
		return fmt.Errorf("fsm restore: %w", err)
	}
	f.reached.Store(at)
	f.recording.Store(f.opener != 0)
	return nil
}

// clear empties the state and drops the record in one batch. The caller holds
// f.mu.
func (f *fsm) clear() error {
	f.resume = entryID{}
	f.recording.Store(false)
	f.reached.Store(0)
	batch := f.pebble.NewBatch()
	defer batch.Close()
	err := errors.Join(
		batch.Delete(appliedKey, nil),
		// Replace, not merge: the state ends up exactly as in the snapshot.
		batch.DeleteRange([]byte(statestream.Prefix), []byte(statestream.End), nil),
	)
	if err == nil {
		err = f.writer.Commit(batch)
	}
	f.noteApplied(nil)
	if err != nil {
		return fmt.Errorf("snapshot wipe: %w", err)
	}
	return nil
}

// fsmSnapshot holds a pebble.Snapshot until raft calls Persist (write
// out to the sink) or Release (drop without writing).
type fsmSnapshot struct {
	snap *pebbledb.Snapshot
}

// Persist writes the snapshot bytes to sink. On success, sink.Close is
// called; on failure, sink.Cancel runs. Either way the pebble.Snapshot
// is closed via Release.
func (s *fsmSnapshot) Persist(sink hraft.SnapshotSink) error {
	if err := statecopy.Write(sink, s.snap); err != nil {
		_ = sink.Cancel()
		return fmt.Errorf("fsm snapshot persist: %w", err)
	}
	return sink.Close()
}

// Release is called by raft whether Persist succeeded or not. Closing
// the pebble.Snapshot here (idempotent) reclaims its iterator
// resources.
func (s *fsmSnapshot) Release() {
	if s.snap != nil {
		_ = s.snap.Close()
		s.snap = nil
	}
}
