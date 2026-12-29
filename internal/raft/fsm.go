package raft

import (
	"bytes"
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

// fsm implements hashicorp/raft.BatchingFSM over a Pebble store.
//
// ApplyBatch receives committed raft log entries. The Data field is the
// output of pebble.Batch.Repr() produced by the leader (see db.go
// CommitBatch in T6). ApplyBatch turns those bytes back into Pebble
// batches via SetRepr and commits them, several entries at once if Raft
// hands over several. Every replica in the cluster applies the same
// entries in the same order, so all Pebble stores converge to the same
// state. A commit also records the last entry in it, so a restarted
// voter resumes from what its store holds (see appliedKey).
//
// Snapshot captures a consistent view of the codeq/ keyspace via
// pebble.NewSnapshot and streams it through the SnapshotSink using the
// format of internal/storage/statestream. Restore reverses that — wipes the
// existing codeq/ range and re-populates from the stream.
//
// raft guarantees ApplyBatch is serialized; Snapshot may run concurrently
// with it (raft creates the pebble.Snapshot inside our Snapshot()
// before returning the FSMSnapshot, so the view is point-in-time).
type fsm struct {
	pebble      *pebbledb.DB
	writer      *walsync.Writer
	beforeApply func(index uint64)  // see Config.BeforeApply
	beforeLoad  func()              // see Config.BeforeLoad
	applied     func(writes []byte) // see Config.Applied
	logger      *slog.Logger

	// The snapshots and the log Raft runs on: what a start compares the
	// record with, and what rebuild reads.
	snapshots hraft.SnapshotStore
	log       hraft.LogStore

	// mu serializes what Raft calls from its state machine goroutine
	// (ApplyBatch, Snapshot, Restore) with cutLog, which runs on its main one.
	// It guards everything below.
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
	// view counts how often the state ceased to be whole and was whole again, so it
	// is odd in between (unfinished): while a snapshot replaces the state, and while
	// the log is applied to it again. It is read without the lock.
	view atomic.Uint64
	// through is the last write that the state had before the log was applied to it
	// again, until it has that one; zero otherwise. It is read without the lock.
	through atomic.Uint64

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

// maxApplyBytes bounds the writes of the entries that share a commit. A larger
// entry has one of its own. With this much to write, the sync is no longer what
// takes the time. And Pebble puts a batch that would fill half of a memtable
// into a file of its own: 1 MiB of writes fills 1 to 2 MiB of a memtable, and
// the smallest one of the server has 4 MiB (memlimit).
const maxApplyBytes = 1 << 20

// Apply applies one committed log entry. Raft calls ApplyBatch.
func (f *fsm) Apply(log *hraft.Log) any { return f.ApplyBatch([]*hraft.Log{log})[0] }

// ApplyBatch applies committed log entries in their order. The response to an
// entry is nil, or an error when this node could not apply it. Raft hands over
// up to 64 entries that were committed together (hraft.BatchingFSM), and they
// share a commit, so with fsyncOnCommit they share a sync too.
//
// Entries without writes are no-ops. An entry the state already holds is
// skipped: after a restart Raft hands out the log again from the newest
// snapshot.
func (f *fsm) ApplyBatch(logs []*hraft.Log) []any {
	f.mu.Lock()
	defer f.mu.Unlock()
	// The state holds a first part of these entries, or none. Once holds has
	// said no it never says yes again, so it can be asked about all of them
	// before the first is applied.
	fresh, at, last := make([]*hraft.Log, 0, len(logs)), make([]int, 0, len(logs)), uint64(0)
	for i, log := range logs {
		if !hasWrites(log) {
			continue
		}
		last = log.Index
		if !f.holds(log) {
			fresh, at = append(fresh, log), append(at, i)
		}
	}
	responses := make([]any, len(logs))
	for i, err := range f.apply(fresh) {
		if err != nil {
			responses[at[i]] = err
		}
	}
	if through := f.through.Load(); through != 0 && last >= through {
		f.finish()
	}
	return responses
}

// apply commits the writes of entries in their order, and with them the record
// that the state holds them. It returns what became of each entry. All of them
// have writes. The caller holds f.mu.
func (f *fsm) apply(entries []*hraft.Log) []error {
	outcome := make([]error, len(entries))
	for done := 0; done < len(entries); {
		batch := f.pebble.NewBatch()
		n, broken := f.merge(batch, entries[done:])
		if n > 0 {
			err := f.commit(batch, entries[done:done+n])
			for i := range n {
				outcome[done+i] = err
			}
			done += n
		}
		_ = batch.Close()
		if broken != nil {
			// The state lacks this entry from here on. The record stays at the
			// one before, so the next start applies it again.
			f.recording.Store(false)
			outcome[done] = broken
			done++
		}
	}
	return outcome
}

// merge puts the writes of entries into the empty batch, as many as share a
// commit, and returns how many that are. A later entry wins over an earlier
// one, as with a commit for each. If the entry after them cannot be read, the
// error says why.
func (f *fsm) merge(batch *pebbledb.Batch, entries []*hraft.Log) (int, error) {
	n, size := 1, len(entries[0].Data)
	for ; n < len(entries) && size+len(entries[n].Data) <= maxApplyBytes; n++ {
		size += len(entries[n].Data)
	}
	for i, entry := range entries[:n] {
		if f.beforeApply != nil {
			f.beforeApply(entry.Index)
		}
		// Copy the slice before handing it to pebble: Batch.SetRepr takes
		// ownership of its argument, and raft still uses its own.
		var err error
		if i == 0 {
			err = batch.SetRepr(append(make([]byte, 0, size+appliedRecordRoom), entry.Data...))
		} else {
			err = f.add(batch, bytes.Clone(entry.Data))
		}
		if err != nil {
			return i, fmt.Errorf("fsm apply: SetRepr: %w", err)
		}
	}
	return n, nil
}

// add appends the writes in repr to the batch. If it fails the batch is as it
// was.
func (f *fsm) add(batch *pebbledb.Batch, repr []byte) error {
	writes := f.pebble.NewBatch()
	defer writes.Close()
	if err := writes.SetRepr(repr); err != nil {
		return err
	}
	return batch.Apply(writes, nil)
}

// commit commits a batch that holds the writes of entries, and in it the
// record of the last one.
func (f *fsm) commit(batch *pebbledb.Batch, entries []*hraft.Log) error {
	last := entries[len(entries)-1]
	var err error
	if f.recording.Load() {
		record := appliedRecord{last: entryID{index: last.Index, term: last.Term}, opener: f.opener}
		if through := f.through.Load(); last.Index < through {
			record.through = through
		}
		err = batch.Set(appliedKey, record.encode(), nil)
	}
	if err == nil {
		err = f.writer.Commit(batch)
	}
	if err != nil {
		f.recording.Store(false) // as in apply
		return fmt.Errorf("fsm apply: commit: %w", err)
	}
	f.reached.Store(last.Index)
	for _, entry := range entries {
		f.noteApplied(entry.Data)
	}
	return nil
}

// holdsUpTo returns the last entry the state holds, of those up to handed, the
// last one Raft has handed over. Raft counts an entry as applied when it goes
// into the queue of the state machine, and that queue has room for thousands:
// a node that gets a long log at once is behind it for seconds.
//
// Entries without writes never get here (hasWrites). The state holds them when
// it holds every write before them, so the log says how far it is. It holds what
// the log does not have any more too: the log is only cut off behind a snapshot
// of the state.
//
// While a snapshot replaces the state, the state holds nothing. While the log is
// applied to it again, this is how far that has come.
func (f *fsm) holdsUpTo(handed uint64) uint64 {
	f.reading.RLock()
	defer f.reading.RUnlock()
	reached := f.reached.Load()
	if f.closed || unfinished(f.view.Load()) && f.through.Load() == 0 {
		return min(reached, handed)
	}
	// The log of a cluster that comes from a backup begins far above zero.
	first, err := f.log.FirstIndex()
	if err != nil {
		return min(reached, handed)
	}
	if first == 0 {
		return handed
	}
	for i := max(reached+1, first); i <= handed; i++ {
		var entry hraft.Log
		err := f.log.GetLog(i, &entry)
		if errors.Is(err, hraft.ErrLogNotFound) {
			continue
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

// noteApplied reports a change of the store. nil stands for any change. Nobody can
// read the store while the state is unfinished, so finish reports for all of that
// time.
func (f *fsm) noteApplied(writes []byte) {
	if f.applied != nil && !unfinished(f.view.Load()) {
		f.applied(writes)
	}
}

// unfinished reports whether a view is one of a state that is not whole.
func unfinished(view uint64) bool { return view%2 != 0 }

// goBack says that the state is one from before entry through and that Raft hands over
// the log again up to that entry. The state is unfinished until then. Zero says that it
// lacks nothing.
func (f *fsm) goBack(through uint64) {
	if through == 0 {
		return
	}
	f.through.Store(through)
	if !unfinished(f.view.Load()) {
		f.view.Add(1)
	}
}

// finish ends what clear or goBack has begun: the state is whole again.
func (f *fsm) finish() {
	f.view.Add(1)
	if f.through.Swap(0) != 0 {
		f.logger.Info("raft voter has applied its log again and answers reads", "event", "codeq_raft_replayed",
			"appliedIndex", max(f.reached.Load(), f.resume.index))
	}
	f.noteApplied(nil)
}

// errResuming refuses a snapshot while Raft hands out entries the state
// already holds. Raft labels a snapshot with the last entry it has handed
// over, and the state is ahead of it. Raft tries again later.
var errResuming = errors.New("the state is ahead of the log entries handed over since the start")

// errUnfinished refuses a snapshot of a state that a snapshot of the leader should
// have replaced, and that could not be loaded to its end.
var errUnfinished = errors.New("a snapshot of the leader was not loaded to its end")

// errReplaying refuses a snapshot while the log is applied to the state again. The
// state is a mix of two then, so whoever restored the snapshot would read one that no
// node ever had. Raft tries again later.
var errReplaying = errors.New("the log is being applied to the state again")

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
	switch {
	case f.through.Load() != 0:
		return nil, errReplaying
	case unfinished(f.view.Load()):
		return nil, errUnfinished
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
	// After the snapshot that a start restores, Raft hands over the log again. One
	// that the leader sends is ahead of the log.
	through, err := f.lastWriteBehind(snapshot)
	if err != nil {
		return fmt.Errorf("fsm restore: %w", err)
	}
	if err := f.restore(rc, snapshot.index); err != nil {
		return err
	}
	if f.goBack(through); through == 0 {
		f.finish()
	}
	return nil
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
	if f.beforeLoad != nil {
		f.beforeLoad()
	}
	if err := statecopy.Load(entries, f.writer, nil); err != nil {
		return fmt.Errorf("fsm restore: %w", err)
	}
	f.reached.Store(at)
	f.recording.Store(f.opener != 0)
	return nil
}

// clear empties the state and drops the record in one batch. From here on the state
// is unfinished. The caller fills it and calls finish or goBack; when that fails it
// stays unfinished until the next attempt. The caller holds f.mu.
func (f *fsm) clear() error {
	if !unfinished(f.view.Load()) {
		f.view.Add(1)
	}
	f.through.Store(0)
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
