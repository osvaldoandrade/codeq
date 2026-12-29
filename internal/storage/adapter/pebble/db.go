package pebble

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	pebbledb "github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"

	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
	"github.com/osvaldoandrade/codeq/internal/storage/queuekey"
	"github.com/osvaldoandrade/codeq/internal/storage/storeopen"
	"github.com/osvaldoandrade/codeq/internal/storage/walsync"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Replicator is satisfied by anything that knows how to ship a
// pebble.Batch.Repr through a replication protocol (raft, etc.) and
// wait for it to apply locally. When AttachReplicator is called on DB,
// every write — Set, Delete, CommitBatch — flows through Replicate
// instead of committing the local pebble.Batch directly. The same
// pebble store backs both ends (the FSM on the receive side applies to
// d.db), so local reads via Get/Iter still see the replicated state.
type Replicator interface {
	IsLeader() bool
	// Replicate returns nil once the batch is committed and applied here.
	// The error of a batch that never entered the log has the code
	// domain.ErrLeaderUnavailable, and the error of a batch that may still
	// take effect has the code domain.ErrOutcomeUnknown.
	Replicate(repr []byte) error
	// LeaderHTTPAddr returns the leader's HTTP base URL (per the
	// configured peer map) when known, or "" otherwise. Used to fill
	// the LeaderURL on NotLeaderError so the HTTP layer can forward the
	// request.
	LeaderHTTPAddr() string
}

// ErrNotLeader is the sentinel returned by write APIs when this DB is
// attached to a replicator and the local node isn't the leader. The
// concrete return value is a *NotLeaderError, which carries the
// leader hint; bare errors.Is(err, ErrNotLeader) still works because
// NotLeaderError.Is matches the sentinel.
var ErrNotLeader = errors.New("pebble: not leader")

// NotLeaderError is the typed error returned by write APIs in raft
// mode when the local node isn't the leader and nothing was written.
// LeaderURL is the leader's HTTP base URL when known (resolved from the
// configured peer map); the HTTP layer forwards the request to it.
//
// Satisfies pkg/domain.LeaderHint via the LeaderHTTPAddr() method, and has
// the code of domain.ErrLeaderUnavailable for a caller that cannot forward.
type NotLeaderError struct {
	LeaderURL string
	// db is the store of the group.
	db *DB
}

func (e *NotLeaderError) Error() string {
	if e.LeaderURL != "" {
		return "pebble: not leader (try " + e.LeaderURL + ")"
	}
	return "pebble: not leader"
}

// LeaderHTTPAddr returns the configured HTTP URL for the current
// leader, or "" if unknown. Satisfies pkg/domain.LeaderHint.
func (e *NotLeaderError) LeaderHTTPAddr() string { return e.LeaderURL }

// RequireWriteLeader asks the group again: it returns nil once this node leads it, and an
// error that names the leader of that time until then. The HTTP layer waits with it for
// the next leader.
func (e *NotLeaderError) RequireWriteLeader() error {
	if e.db == nil {
		return e
	}
	return e.db.RequireWriteLeader()
}

// Is matches the package-level ErrNotLeader sentinel so existing
// errors.Is callers keep working without code changes.
func (e *NotLeaderError) Is(target error) bool { return target == ErrNotLeader }

// Unwrap gives the error its code.
func (e *NotLeaderError) Unwrap() error { return domain.ErrLeaderUnavailable }

// DB wraps a *pebble.DB with the helpers the repository implementations
// need: a process-wide monotonic sequence counter (used to order pending
// queue entries within a priority bucket) and a few convenience methods
// for atomic batch writes.
//
// DB is safe for concurrent use; pebble itself is goroutine-safe and the
// seq counter uses atomics.
//
// Group commit: CommitBatch submits to a single coalescer goroutine that
// merges concurrently-arriving batches into one larger Pebble batch
// before calling Commit. Phase 0 profiling pinned Pebble's internal
// commitPipeline mutex at 96% of mutex profile and 44% of block profile
// at 26k req/s — every Commit() acquires that global lock. Merging N
// batches into one Commit collapses N lock acquisitions into one, which
// is the primary throughput lever on the Pebble write path.
//
// Replication: when AttachReplicator is called, the coalescer is
// bypassed and every write goes through repl.Replicate(batch.Repr()).
// The replicator (raft) does its own batching at the log-entry level,
// so coalescing on top would just add latency.
type DB struct {
	store    *storeopen.Store
	db       *pebbledb.DB    // the store's Pebble; closed through store
	writer   *walsync.Writer // makes every commit to it, Raft's included
	seq      atomic.Uint64
	commitCh chan *commitReq
	stopCh   chan struct{}
	stopped  chan struct{}

	// lifecycle guards repository work that reads Pebble outside a request
	// (the leadership watcher's dispatch rebuild). Close refuses new work and
	// waits for running work, so a rebuild racing shutdown never iterates a
	// closed Pebble ("pebble: closed" panic).
	lifecycle sync.RWMutex
	closing   bool

	// repl is the optional replication delegate. nil = direct pebble
	// mode (the standalone path the bench harness uses). Set by
	// AttachReplicator after construction.
	repl Replicator
	// state is the replicator when it can replace the state in the store. Raft
	// runs before it is attached, and NoteApplied reads the store.
	state atomic.Pointer[replicatedState]
	// old names the commands that a tenant's queue list has to look for.
	old oldCommandList
	// gate keeps a new leader from deciding writes before its store holds
	// what the previous leaders committed (RequireCurrentLeader).
	gate leaderGate
	// confirmed keeps a leader from answering a write without a commit before
	// a majority has confirmed that it leads (ConfirmLeadership).
	confirmed confirmations

	// Leases is the Phase 6 / M2 in-memory lease table, shared between
	// TaskRepository (writer) and ResultRepository (clearer on submit).
	// Lives on DB so both repos see the same instance without an extra
	// wiring layer. Recovery from KeyInprog runs in
	// TaskRepository.recoverLeases at NewTaskRepository time.
	Leases *leaseTable

	// activity wakes the claims that wait for a queue of this shard. See
	// NoteQueueActivity.
	activity queueActivity

	// dispatchLimitsOn, when set, says whether the dispatch limits apply
	// (SetDispatchLimits).
	dispatchLimitsOn func() bool

	// stripes keep two changes of one task apart (lockTask), and keyStripes two
	// creates with one key (lockKey).
	stripes, keyStripes stripes
	// keysAdded counts the idempotency keys that creates have added since the store was
	// opened. The walk that removes them goes by it (keyWalk).
	keysAdded atomic.Int64
	// tasksFinished counts the tasks that have finished since then. The walk that removes
	// them later goes by it (retentionWalk), and behind says how far it has not come.
	tasksFinished atomic.Int64
	behind        retentionBehind

	// waiting counts the tasks of this shard that wait for a worker, and its dead
	// letters.
	waiting *shardCount

	// Absolute-only coordination. Legacy batches never acquire this lock.
	absoluteMu         sync.Mutex
	policyReader       TopicPolicyReader
	expiryNow          func() time.Time
	absoluteSweepAfter []byte
	absoluteCapacity   int64
	absoluteShard      string

	// policyDefaults is the policy of a queue without a topic (policyFor).
	policyDefaults queuetopic.Policy
	// enforcement answers whether the cluster enforces topic policies. Nil
	// means no. See SetPolicyEnforcement.
	enforcement func() bool
	// owns reports whether a task with the ID is kept in this shard. Nil means
	// that every task is.
	owns func(id string) bool
	// onRouted makes a task claimable that the routing of dead letters has
	// added. The repository of the store sets it.
	onRouted func(deadLetterRoute)
	// unrouted keeps the warnings of dead letters that go nowhere few.
	unrouted *topicWarnings
	// topics is the cache of the topic catalog, in the shard that holds the
	// catalog. It is nil in the others.
	topics atomic.Pointer[topicCache]
	// paused is the set of paused queues, the same one in every shard of a
	// node. It is nil until OpenQueueStateStore, and no queue is paused then.
	paused atomic.Pointer[pausedQueues]
	// members is the cache of the member records of the cluster, which are in
	// the same shard as the topics. It is nil in the others and without Raft.
	members atomic.Pointer[memberCache]

	// finishedIndex says why the cluster does not keep the finished index and
	// the attempt logs, or returns nil when it does. Without it the store does
	// not keep them. See SetFinishedIndex.
	finishedIndex func() error

	// callbackOutbox says whether the cluster keeps the callbacks it owes in
	// the outbox. Without it the store does not. See SetCallbackOutbox.
	callbackOutbox func() bool
	// onOwed is told of every callback that becomes due (Outbox.OnOwed).
	onOwed atomic.Pointer[func(lane callback.Lane, dueAt time.Time)]

	// createAdmission, when set, decides whether a NEW task may be
	// written (data-volume guard). Only task creation consults it; claims,
	// lease renewals, completions, deletions, cleanup and Raft apply never
	// do, so the queue keeps draining while new work is refused.
	createAdmission func() error

	// onWrite, when set, runs before every write this DB submits (a batch
	// commit, Set or Delete; replicated or local). Tests count commits with
	// it; production leaves it nil.
	onWrite func()
}

func (d *DB) noteWrite() {
	if d.onWrite != nil {
		d.onWrite()
	}
}

// SetCreateAdmission installs the new-task admission hook. Like
// AttachReplicator it must run before repositories start writing.
func (d *DB) SetCreateAdmission(admit func() error) { d.createAdmission = admit }

// admitCreate consults the admission hook; nil admits.
func (d *DB) admitCreate() error {
	if d.createAdmission == nil {
		return nil
	}
	return d.createAdmission()
}

// AttachReplicator hooks a replication delegate (typically *raft.DB)
// onto this DB. After this call returns, every Set / Delete /
// CommitBatch flows through r.Replicate instead of the local coalescer.
// Reads are unaffected (always local). Must be called before any
// repositories start writing — concurrent attach + write is not safe.
func (d *DB) AttachReplicator(r Replicator) {
	d.repl = r
	d.state.Store(nil)
	if state, ok := r.(replicatedState); ok {
		d.state.Store(&state)
	}
}

// replicatedState is the piece of *raft.DB that replaces the state in the store,
// when a snapshot of the leader arrives for example. It lives here so this
// package does not import raft.
type replicatedState interface {
	// View returns a number that changes when the state is replaced, and an
	// error while that goes on, because the store holds a part of it then.
	View() (uint64, error)
}

// view returns the number of the state that the store holds, or why it holds none.
// Whoever reads the store asks before the read, and after it with still.
func (d *DB) view() (uint64, error) {
	state := d.state.Load()
	if state == nil {
		return 0, nil
	}
	return (*state).View()
}

// still returns nil if the store has held the state with that number all the time.
func (d *DB) still(view uint64) error {
	now, err := d.view()
	if err == nil && now != view {
		return errStateReplaced
	}
	return err
}

// errStateReplaced is what a read gets that began before the state was replaced
// and ended after it. Nothing was written, so the client repeats the request.
var errStateReplaced = domain.ErrLeaderUnavailable.Withf("this node has just loaded a snapshot of the shard; repeat the request")

// stateReplaced reports whether a read failed only because a snapshot replaces the state
// of the shard, or has just done so. A node that starts far behind gets one as soon as
// its Raft group is open, and that must not end the start: NoteApplied has everything
// that is kept in memory read again when the new state is there.
func stateReplaced(err error) bool { return errors.Is(err, domain.ErrLeaderUnavailable) }

// RequireWriteLeader rejects a write when this DB is attached to a raft
// follower. Standalone Pebble always passes. Callers still use
// Set/Delete/CommitBatch for the actual write, which performs the same check
// again in case leadership changes between the gate and commit.
//
// It says who may write, not that the store is current: a write decided from
// what the store holds goes through RequireCurrentLeader before the read.
func (d *DB) RequireWriteLeader() error {
	if d.repl != nil && !d.repl.IsLeader() {
		return &NotLeaderError{LeaderURL: d.repl.LeaderHTTPAddr(), db: d}
	}
	return nil
}

// commitReq carries a single submitter's batch through the coalescer.
// done is buffered so the coalescer never blocks on fan-out.
type commitReq struct {
	batch *pebbledb.Batch
	done  chan error
}

const (
	// maxMergeBatch caps the number of batches merged into a single
	// Pebble commit. Higher values amortize the commitPipeline mutex
	// over more ops but also increase tail latency for late joiners and
	// the merged batch's memory footprint. 64 is a guess we can tune.
	maxMergeBatch = 64
	// commitChanBuf bounds the queue depth between producers and the
	// coalescer goroutine. Sized to absorb several commit cycles' worth
	// of in-flight batches at peak load (k6 saturation around 26-30k
	// req/s × 3 commits/task ≈ ~90k commits/s; the coalescer drains
	// fast enough that 1024 hasn't blocked in practice).
	commitChanBuf = 1024
)

// Options is a thin facade over pebble.Options so callers don't need to
// import pebble directly for basic open/close.
type Options struct {
	Path string
	// FsyncOnCommit syncs KV/batch commits, including attached Raft storage.
	// Default false preserves legacy behavior; absoluteExpiry requires true.
	FsyncOnCommit bool
	// CacheBytes sizes the block cache. Zero keeps the legacy 256 MiB; the
	// server derives it from the container memory limit.
	CacheBytes int64
	// MemTableBytes sizes each memtable. Zero keeps the legacy 64 MiB.
	MemTableBytes uint64
	// L0StopWritesThreshold stops writes at this many L0 files. Zero keeps
	// the legacy 64.
	L0StopWritesThreshold int
	// FS is where the store is. Nil is the file system of the machine; tests
	// bring one that they can hold back.
	FS vfs.FS
}

const (
	// DefaultCacheBytes is the legacy block cache size.
	DefaultCacheBytes = int64(256 << 20)
	// DefaultMemTableBytes is the legacy memtable size.
	DefaultMemTableBytes = uint64(64 << 20)
	// DefaultL0StopWritesThreshold is the legacy L0 write stop.
	DefaultL0StopWritesThreshold = 64
)

// withDefaults fills zero sizes with the legacy values, so embedders and
// benchmarks that pass only a path keep their behavior.
func (o Options) withDefaults() Options {
	if o.CacheBytes <= 0 {
		o.CacheBytes = DefaultCacheBytes
	}
	if o.MemTableBytes == 0 {
		o.MemTableBytes = DefaultMemTableBytes
	}
	if o.L0StopWritesThreshold <= 0 {
		o.L0StopWritesThreshold = DefaultL0StopWritesThreshold
	}
	return o
}

// Open creates or opens the Pebble database at opts.Path. Pebble acquires
// an exclusive lock on the directory — only one process may hold it.
func Open(opts Options) (*DB, error) {
	opts = opts.withDefaults()
	// Pebble takes its own reference; drop ours once Open returns so the
	// cache is freed with the DB instead of leaking past Close.
	cache := pebbledb.NewCache(opts.CacheBytes)
	defer cache.Unref()
	pOpts := &pebbledb.Options{
		Cache: cache,
		// A 4 MiB memtable fills in a fraction of a second at the create
		// rate, and Pebble stops writes once 12 L0 files are waiting on
		// compaction. The 6s profile spent its Pebble time in compaction
		// while commitLoop was under 3%. A larger memtable and a higher
		// stop keep that ingest from waiting on the compactor. Both are
		// bounded by the container memory budget (see internal/memlimit).
		MemTableSize:          opts.MemTableBytes,
		L0StopWritesThreshold: opts.L0StopWritesThreshold,
		// Never left to Pebble's default: see datadir.PebbleFormat for when
		// it may be raised.
		FormatMajorVersion: datadir.PebbleFormat,
		FS:                 opts.FS,
	}
	store, err := storeopen.Open(opts.Path, pOpts)
	if err != nil {
		return nil, fmt.Errorf("pebble open %s: %w", opts.Path, err)
	}

	wrapper := &DB{
		store:    store,
		db:       store.DB(),
		writer:   walsync.NewWriter(store.DB(), opts.FsyncOnCommit),
		commitCh: make(chan *commitReq, commitChanBuf),
		stopCh:   make(chan struct{}),
		stopped:  make(chan struct{}),
		Leases:   newLeaseTable(),
		unrouted: newTopicWarnings(),
	}
	wrapper.ShareInFlight(wrapper.Leases.inFlight)
	wrapper.CountWaitingIn(NewWaitingTasks(limits.Limits{}))
	if err := wrapper.recoverSeq(); err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("recover seq: %w", err)
	}
	// A new leader trusts nothing it remembers from before its barrier.
	wrapper.gate.entered = func() { wrapper.NoteApplied(nil) }
	go wrapper.commitLoop()
	return wrapper, nil
}

func (d *DB) Close() error {
	if d == nil || d.db == nil {
		return nil
	}
	// Refuse new background work and wait for running work first; it may
	// still need the coalescer below.
	d.lifecycle.Lock()
	d.closing = true
	d.lifecycle.Unlock()
	// Stop the coalescer first so any in-flight CommitBatch caller gets
	// its response (or db-closed error) before pebble.Close yanks the DB
	// out from under it.
	close(d.stopCh)
	<-d.stopped
	err := d.writer.Close()
	if closing := d.store.Close(); err == nil {
		err = closing
	}
	return err
}

// runOpen runs fn unless the DB is closing, and reports whether it ran.
// Close waits for a running fn to return. fn must not call runOpen.
func (d *DB) runOpen(fn func()) bool {
	d.lifecycle.RLock()
	defer d.lifecycle.RUnlock()
	if d.closing {
		return false
	}
	fn()
	return true
}

// WhileOpen runs fn on the store itself, for what belongs to this node alone and
// is not replicated. It fails with ErrClosed once the DB is closing, and Close
// waits for a running fn to return.
func (d *DB) WhileOpen(fn func(store *pebbledb.DB) error) (err error) {
	if !d.runOpen(func() { err = fn(d.db) }) {
		return ErrClosed
	}
	return err
}

// Raw exposes the underlying pebble.DB for advanced callers (tests,
// migrations). Production repository code should go through the helpers.
func (d *DB) Raw() *pebbledb.DB { return d.db }

// Writer makes every commit to this store. Raft keeps its log and its vote in
// the same store and commits through it as well, and a walsync.Loop syncs it
// when commits do not.
func (d *DB) Writer() *walsync.Writer { return d.writer }

// OpenMarks names this open of the store and the one before it. Raft uses it
// to tell whether anybody else has written the store since its last run.
func (d *DB) OpenMarks() storeopen.Marks { return d.store.Marks() }

// NextSeq returns a monotonically increasing uint64 used to order entries
// within a pending priority bucket. Sequence numbers are unique within a
// process lifetime; on restart we recover the high-water mark from the
// existing pending keys so new enqueues sort after old ones.
func (d *DB) NextSeq() uint64 { return d.seq.Add(1) }

// RaiseSeq moves the pending-sequence high-water mark up to floor when
// the current value is lower. Leadership rebuild uses it so a new
// leader does not reuse sequence numbers already committed by the
// previous one. It never moves the counter backwards.
func (d *DB) RaiseSeq(floor uint64) {
	for {
		cur := d.seq.Load()
		if cur >= floor {
			return
		}
		if d.seq.CompareAndSwap(cur, floor) {
			return
		}
	}
}

// recoverSeq scans all pending keys and sets seq to max+1. Linear in the
// pending-queue size at startup; for very large queues we could persist a
// checkpoint, but the workloads we care about fit comfortably.
func (d *DB) recoverSeq() error {
	var maxSeq uint64
	err := d.eachEntry(func(entry queuekey.Entry, _ []byte) { maxSeq = max(maxSeq, entry.Order) }, domain.QueueStateReady)
	d.seq.Store(maxSeq)
	return err
}

func beUint64(b []byte) uint64 {
	if len(b) < 8 {
		return 0
	}
	return uint64(b[0])<<56 | uint64(b[1])<<48 | uint64(b[2])<<40 | uint64(b[3])<<32 |
		uint64(b[4])<<24 | uint64(b[5])<<16 | uint64(b[6])<<8 | uint64(b[7])
}

// ---------- basic KV ops (thin wrappers) ----------

// Get returns the value at key. Returns (nil, ErrNotFound) on miss.
func (d *DB) Get(key []byte) ([]byte, error) {
	view, err := d.view()
	if err != nil {
		return nil, err
	}
	v, closer, err := d.db.Get(key)
	if replaced := d.still(view); replaced != nil {
		if err == nil {
			closer.Close()
		}
		return nil, replaced
	}
	if errors.Is(err, pebbledb.ErrNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	// Copy out before closer.Close() — pebble may reuse the buffer.
	out := make([]byte, len(v))
	copy(out, v)
	closer.Close()
	return out, nil
}

// Has reports membership without copying the value. Pebble has no direct
// Exists, so we do a Get and discard.
func (d *DB) Has(key []byte) (bool, error) {
	view, err := d.view()
	if err != nil {
		return false, err
	}
	_, closer, err := d.db.Get(key)
	if err == nil {
		closer.Close()
	}
	if replaced := d.still(view); replaced != nil {
		return false, replaced
	}
	if errors.Is(err, pebbledb.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// replicate hands b to the replicator and keeps the error of a failed write:
// its code says whether b can still take effect. Only a write refused because
// the leadership moved after RequireWriteLeader changes: it becomes the
// NotLeaderError it would have been a moment later, so that the request is
// forwarded to the new leader.
//
// term is the leadership that b was written in, when the replicator says so
// (confirmer), and 0 otherwise.
func (d *DB) replicate(b *pebbledb.Batch) (term uint64, err error) {
	if src, ok := d.repl.(confirmer); ok {
		term, err = src.ReplicateIn(b.Repr())
	} else {
		err = d.repl.Replicate(b.Repr())
	}
	if errors.Is(err, domain.ErrLeaderUnavailable) && !d.repl.IsLeader() {
		return 0, &NotLeaderError{LeaderURL: d.repl.LeaderHTTPAddr(), db: d}
	}
	return term, err
}

// Set writes a single key/value, as a batch of one operation.
func (d *DB) Set(key, value []byte) error {
	b := d.db.NewBatch()
	defer b.Close()
	if err := b.Set(key, value, nil); err != nil {
		return err
	}
	return d.commitBatchRaw(b)
}

// Delete removes a key, as a batch of one operation.
func (d *DB) Delete(key []byte) error {
	b := d.db.NewBatch()
	defer b.Close()
	if err := b.Delete(key, nil); err != nil {
		return err
	}
	return d.commitBatchRaw(b)
}

// Batch returns a fresh batch the caller can populate and commit. Callers
// MUST call b.Close() (defer) and either b.Commit(...) or discard.
func (d *DB) Batch() *pebbledb.Batch {
	return d.db.NewBatch()
}

// CommitBatch hands the batch to the group-commit coalescer and blocks
// until the merged commit finishes. From the caller's perspective the
// contract is identical to before (synchronous, atomic, returns the
// commit error if any). Under the hood up to maxMergeBatch concurrent
// callers share a single Pebble Commit, slashing commitPipeline mutex
// contention.
//
// Caller still owns the original batch and MUST Close it after this
// returns (typical defer b.Close()). Apply() copies the ops out, so
// closing the caller's batch does not affect the merged commit.
func (d *DB) CommitBatch(b *pebbledb.Batch) error {
	return d.commitBatchContext(context.Background(), b)
}

// Claims may wait behind absolute-expiry retirement. Recheck their request
// after that coordination, before committing a lease nobody can receive.
// Once replication starts, its durable outcome remains authoritative.
func (d *DB) commitBatchContext(ctx context.Context, b *pebbledb.Batch) error {
	return d.commitBatchKnown(ctx, b, false, nil)
}

// commitBatchKnown is commitBatchContext for a caller that may know what b does
// to the queue index. For known and places see shardCount.begin.
func (d *DB) commitBatchKnown(ctx context.Context, b *pebbledb.Batch, known bool, places []*place) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	unlock, err := d.prepareAbsoluteBatch(b)
	if err != nil {
		return err
	}
	if unlock != nil {
		defer unlock()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	err = d.commitCounted(b, known, places)
	if err == nil && unlock != nil {
		d.observeAbsoluteCount()
	}
	return err
}

func (d *DB) commitBatchRaw(b *pebbledb.Batch) error { return d.commitCounted(b, false, nil) }

// commitCounted is the one way a write leaves this DB, and the numbers of
// waiting tasks follow it. For known and places see shardCount.begin.
//
// The HTTP server survives a handler that panics. When it did so in the middle of
// a write, nobody knows whether the write was made, and the numbers do not follow
// it. The next recount puts them right, and it must not wait for this write.
func (d *DB) commitCounted(b *pebbledb.Batch, known bool, places []*place) error {
	d.noteWrite()
	counted, err := d.waiting.begin(b, known, places)
	if err != nil {
		return err
	}
	written := false
	defer func() { counted.end(written) }()
	err = d.write(b)
	written = err == nil
	return err
}

func (d *DB) write(b *pebbledb.Batch) error {
	if d.repl != nil {
		if err := d.RequireWriteLeader(); err != nil {
			return err
		}
		// Replicator owns serialization; the local pebble write happens
		// on every node via the FSM. The caller still owns b and must
		// Close it (the standard defer-Close pattern).
		//
		// A write that a majority takes is also the proof that this node led
		// after the write began, for every answer that waits for one.
		number := d.confirmed.begin()
		term, err := d.replicate(b)
		if err == nil {
			d.confirmed.succeeded(term, number)
		}
		return err
	}
	req := &commitReq{batch: b, done: make(chan error, 1)}
	select {
	case d.commitCh <- req:
	case <-d.stopCh:
		return ErrClosed
	}
	select {
	case err := <-req.done:
		return err
	case <-d.stopped:
	}
	// The commit loop has answered everything that it took before it ended. This
	// request may have come into the queue after that, and then nobody takes it.
	select {
	case err := <-req.done:
		return err
	default:
		return ErrClosed
	}
}

// commitLoop is the single goroutine that owns the Pebble write side.
// It pops the first queued request (blocking), opportunistically drains
// additional requests already queued, merges them all into one batch,
// and issues a single Commit. Errors fan out to every joined submitter.
//
// Tail-latency note: a submitter that arrives just after the coalescer
// committed pays one merge cycle of wait. With maxMergeBatch=64 and a
// per-commit cost on the order of microseconds, this is the same order
// of magnitude as the lock wait we were already paying pre-coalescer.
// We're betting throughput here, not latency.
func (d *DB) commitLoop() {
	defer close(d.stopped)
	for {
		var first *commitReq
		select {
		case <-d.stopCh:
			// Drain any queued requests with a closed-DB error so
			// callers don't block forever.
			for {
				select {
				case req := <-d.commitCh:
					req.done <- ErrClosed
				default:
					return
				}
			}
		case first = <-d.commitCh:
		}

		merged := d.db.NewBatch()
		if err := merged.Apply(first.batch, nil); err != nil {
			first.done <- err
			_ = merged.Close()
			continue
		}
		reqs := []*commitReq{first}

	drain:
		for len(reqs) < maxMergeBatch {
			select {
			case more := <-d.commitCh:
				if err := merged.Apply(more.batch, nil); err != nil {
					// Stop merging on Apply failure; this submitter
					// gets the error directly, and we commit whatever
					// merged so far.
					more.done <- err
					break drain
				}
				reqs = append(reqs, more)
			default:
				break drain
			}
		}

		err := d.writer.Commit(merged)
		_ = merged.Close()
		for _, r := range reqs {
			r.done <- err
		}
	}
}

// Iter returns a new iterator scoped to [lower, upper). Caller MUST Close.
func (d *DB) Iter(lower, upper []byte) (*pebbledb.Iterator, error) {
	view, err := d.view()
	if err != nil {
		return nil, err
	}
	it, err := d.db.NewIter(&pebbledb.IterOptions{LowerBound: lower, UpperBound: upper})
	if err != nil {
		return nil, err
	}
	// It shows the store as it was when the iterator was made.
	if replaced := d.still(view); replaced != nil {
		return nil, errors.Join(replaced, it.Close())
	}
	return it, nil
}

// snapshot returns the store as it is now. Caller MUST Close.
func (d *DB) snapshot() (*pebbledb.Snapshot, error) {
	view, err := d.view()
	if err != nil {
		return nil, err
	}
	snap := d.db.NewSnapshot()
	if replaced := d.still(view); replaced != nil {
		return nil, errors.Join(replaced, snap.Close())
	}
	return snap, nil
}

// ErrClosed is returned by a write, and by Health, for a store that was never
// opened or that Close has started to close. The write is not stored.
var ErrClosed = errors.New("pebble: store is closed")

// healthKey is a key the server never writes; reading it exercises the
// engine without touching data.
var healthKey = []byte("codeq/__health__")

// Health reports whether the store is open and answers a read. The readiness
// probe calls it while requests are served, so it is safe to call during and
// after Close: a closed store is an error, never Pebble's "closed" panic.
func (d *DB) Health(context.Context) error {
	if d == nil || d.db == nil {
		return ErrClosed
	}
	var err error
	if !d.runOpen(func() { err = d.readHealthKey() }) {
		return ErrClosed
	}
	return err
}

func (d *DB) readHealthKey() error {
	_, closer, err := d.db.Get(healthKey)
	if errors.Is(err, pebbledb.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return closer.Close()
}

// ErrNotFound is the sentinel returned by Get/Has when a key is missing, so
// callers don't need to import pebbledb.
var ErrNotFound = pebbledb.ErrNotFound
