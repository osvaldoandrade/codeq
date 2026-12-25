// Package walsync decides when the commits of a Pebble store reach the disk.
//
// A commit that asks for no sync is in the write-ahead log only in name.
// Pebble keeps the end of the log in the memory of the process: the last block
// of 32 KiB until later commits fill it, and full blocks until its own writer
// gets to them. The kernel writes what it was given when it sees fit. On a quiet
// server an acknowledged write stays in memory for as long as nothing else is
// written, and a process that is killed takes it along (#837).
//
// Whoever writes to a store commits through its one Writer, or syncs the
// commit. A durable Writer syncs every commit. Any other notes that the store
// has unsynced commits, and a Loop syncs the stores that have some.
package walsync

import (
	"sync"
	"sync/atomic"

	"github.com/cockroachdb/pebble"
)

// Writer commits to one Pebble store. A store has one Writer, shared by all
// who write to it: an unsynced commit made around it is one no Loop knows of.
type Writer struct {
	db      *pebble.DB
	options *pebble.WriteOptions
	// unsynced is whether anything was committed since the last sync began.
	unsynced atomic.Bool
	// loop is woken by the first unsynced commit; nil until one is started.
	loop atomic.Pointer[Loop]

	// syncing is held during a sync, so that Close can wait for its end.
	syncing sync.Mutex
	closed  bool
}

// NewWriter returns the Writer of db. With durable set every commit reaches
// the disk before it returns.
func NewWriter(db *pebble.DB, durable bool) *Writer {
	w := &Writer{db: db, options: pebble.NoSync}
	if durable {
		w.options = pebble.Sync
	}
	return w
}

// DB is the store, to read from and to make batches with.
func (w *Writer) DB() *pebble.DB { return w.db }

// Durable reports whether every commit reaches the disk before it returns.
func (w *Writer) Durable() bool { return w.options.Sync }

// Unsynced reports whether the store holds commits that no sync has covered.
func (w *Writer) Unsynced() bool { return w.unsynced.Load() }

// Commit commits a batch of the store.
func (w *Writer) Commit(b *pebble.Batch) error { return w.noted(b.Commit(w.options)) }

// Set commits a single key.
func (w *Writer) Set(key, value []byte) error { return w.noted(w.db.Set(key, value, w.options)) }

// Delete commits the removal of a single key.
func (w *Writer) Delete(key []byte) error { return w.noted(w.db.Delete(key, w.options)) }

// DeleteRange commits the removal of the keys in [start, end).
func (w *Writer) DeleteRange(start, end []byte) error {
	return w.noted(w.db.DeleteRange(start, end, w.options))
}

// noted takes the outcome of a commit and marks the store as unsynced. The
// mark comes after the commit, never before: a sync clears it first and then
// covers whatever is in the log, so a commit whose mark was cleared is in the
// log by then. Under load the mark is set already, and costs one atomic load.
func (w *Writer) noted(err error) error {
	if w.options.Sync || w.unsynced.Load() || w.unsynced.Swap(true) {
		return err
	}
	if l := w.loop.Load(); l != nil {
		l.wakeUp()
	}
	return err
}

// Sync writes everything committed so far to the disk. Commits go on
// meanwhile: Pebble gives them new blocks while it syncs. A stall of Pebble's
// own (a flush or a compaction that cannot keep up) holds a sync back like any
// commit. It calls onDisk once that is over and only the disk is left to wait
// for.
//
// After an error the write-ahead log is lost for good, see giveUp.
func (w *Writer) Sync(onDisk func()) error {
	w.syncing.Lock()
	defer w.syncing.Unlock()
	if w.closed {
		return nil // closing the store syncs it
	}
	w.unsynced.Store(false)
	// Pebble syncs its log only for a commit that asks for it. This one
	// carries an empty log record, which changes no key. Waiting for the sync
	// apart from the commit is what returns its error instead of ending the
	// process.
	b := w.db.NewBatch()
	err := b.LogData(nil, nil)
	if err == nil {
		err = w.db.ApplyNoSyncWait(b, pebble.Sync)
	}
	if err == nil {
		onDisk()
		err = b.SyncWait()
	}
	if err != nil {
		w.unsynced.Store(true)
		return err
	}
	return b.Close()
}

// giveUp ends the process after a failed sync, the way Pebble ends it when a
// commit cannot be written (Options.Logger, Fatalf). Pebble's log never
// recovers from a failed sync, yet it takes unsynced commits until the block
// in memory is full: every one of them would be acknowledged and lost.
func (w *Writer) giveUp() {
	w.syncing.Lock()
	defer w.syncing.Unlock()
	if !w.closed {
		_ = w.db.LogData(nil, pebble.Sync)
	}
}

// Close waits for a running sync and refuses later ones. It comes before the
// store is closed, which writes and syncs the rest of the log.
func (w *Writer) Close() {
	w.syncing.Lock()
	defer w.syncing.Unlock()
	w.closed = true
}
