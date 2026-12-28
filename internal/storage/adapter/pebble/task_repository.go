package pebble

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bytedance/sonic"

	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// taskRepo is the Pebble-backed implementation of repository.TaskRepository.
// Hot-path operations build a single pebble.Batch so all writes for one
// logical action land atomically. Reads bypass batching (Pebble's MVCC
// snapshot semantics already give us point-in-time consistency).
//
// Concurrency: pebble.DB is goroutine-safe. The only mutable state owned
// here besides the underlying DB is the reconcileTracker (atomic CAS) and
// the seq counter on DB itself (atomic add).
type TaskRepository struct {
	db                 *DB
	tz                 *time.Location
	backoffPolicy      string
	backoffBaseSeconds int
	backoffMaxSeconds  int

	reconcile reconcileTracker

	// leaseDeadLetter is told of the tasks a claim ends because it found their
	// lease expired (SetDeadLetterCallback).
	leaseDeadLetter DeadLetterCallback
	// routed is told of queues that got a task from routing (SetRoutedCallback).
	routed func(cmd domain.Command, tenantID string)

	// queues is the claim fast path: one FIFO of (seq, id) hints per
	// (cmd, tenant, prio). Producers enqueue to Pebble AND publish the hint;
	// consumers pop it and commit the claim batch. Every access holds
	// dispatchMu (see hintQueue), so a plain map suffices.
	//
	// A queue exists only while it holds hints. A claim that probes a
	// priority nobody published to allocates nothing, and a queue that
	// drains is dropped, so the memory is proportional to the hints held
	// (ADR 0015). The previous fixed 100k-slot channel per tuple, created
	// for every priority a claim probed, retained 24 MiB of pointer-bearing
	// heap per claimed topic on the leader and pushed it into continuous GC
	// at its soft memory limit.
	//
	// Crash recovery: on Open we scan every pending key under
	// codeq/q/.../pending/* and re-seed the matching queue, so the fast
	// path is never out of sync with the durable state after a restart.
	queues map[string]*hintQueue

	// delayedMoves has the (cmd, tenant) whose delayed tasks somebody has
	// taken (takeDelayed). It single-flights moveDueDelayedForTenant, and is
	// NOT a mutex. Without it, two concurrent Claims can read the same delayed
	// range, both write a new KeyPending for every id, both publish a hint —
	// and the same task ends up double-claimed by two workers. With it, only
	// the first goroutine actually sweeps; losers skip the move and fall
	// through to the channel pop. The active sweeper publishes hints that the
	// losers can consume, so throughput is preserved.
	delayedMoves sync.Map // key string (cmd \x00 tenant) → struct{}

	// leases is an alias for db.Leases — the Phase 6 / M2 in-memory
	// replacement for KeyLease. Held here so the hot-path callers
	// don't dereference through r.db on every claim. Initialized in
	// NewTaskRepository.
	leases *leaseTable

	// idempoStripes serialize create-with-key on this process, for both the
	// idempotency and the deduplication key (lockCreateKey). The lookup and
	// the batch that records the key are not one Pebble compare-and-swap, so
	// two creates that both miss the key would both commit a task.
	idempoStripes [createStripeCount]sync.Mutex

	// dispatchMu guards the hint queues, queued/inflight sets, and the
	// leadership-rebuild flag. Lock order: dispatchMu, then leaseTable.mu.
	// Never acquire dispatchMu while holding leaseTable.mu.
	dispatchMu    sync.Mutex
	dispatchCond  *sync.Cond
	dispatchReady bool
	rebuilding    bool
	rebuiltEpoch  uint64
	// queued holds the hints in queues, so that none is queued twice. An ID
	// can have more than one: when a waiting task was deleted and its ID used
	// again, the hint of the old task may still be there next to the new one.
	queued map[pendingHint]struct{}
	// hintKeys holds, by task, the concurrency keys of the hints in queues whose
	// task has one. A claim puts such a hint in the line of its key
	// (key_lines.go).
	hintKeys map[string]keyedHint
	// lines holds the lines of the concurrency keys, by the key of the queue
	// they stand next to.
	lines map[string]*lineQueue
	// inflight holds the tasks a claim or an administrator has in hand. No
	// other claim takes them.
	inflight map[string]flight

	// overflow lists the queues whose durable pending keys may hold tasks
	// their hint queue does not: a hint was refused at hintCap (ADR 0015).
	// While a queue is listed it accepts no hint from behind the refused one,
	// so FIFO order stays the order of its pending keys; a claim that finds it
	// empty refills it from Pebble (refillLocked), and it leaves the list once
	// a refill reaches the end of its keys. Guarded by dispatchMu.
	overflow map[string]overflowQueue
	// hintCap is the per-queue hint cap: maxHintsPerQueue, lowered by tests.
	hintCap int
	// doneScan is maxDoneScan, lowered by tests.
	doneScan int
	// claimFallback and delayedRecheck are the constants of the same names
	// (claim_waiter.go), changed by tests.
	claimFallback, delayedRecheck time.Duration
	// footprint mirrors the sizes of the dispatch index so DispatchFootprint
	// never waits on dispatchMu, which a rebuild holds for a whole scan.
	footprint dispatchCounters

	// clock, when set, replaces time.Now for now(). Tests use it to move
	// the absolute-expiry clock at the instant a lease is stamped;
	// production leaves it nil.
	clock func() time.Time
	// betweenScans, when set, runs between the two scans of a rebuild. Tests
	// let tasks change there; production leaves it nil.
	betweenScans func()
}

// hintQueue is the FIFO of pending hints of one (cmd, tenant, prio). It is
// guarded by TaskRepository.dispatchMu. Each hint carries both the seq we
// used at Enqueue time and the id, so the consumer can rebuild the exact
// pending key (KeyPending uses (cmd, tenant, prio, seq, id)) and delete it
// in one shot — no range scan required. Its backing array grows with the
// hints it holds and is released once it drains.
type hintQueue struct {
	items []pendingHint
	head  int
	// latest is the highest sequence the queue has had since it was empty.
	latest uint64
}

// hintQueueCompactAt is the consumed prefix length after which pop copies
// the live hints down, so a long-lived busy queue does not keep its whole
// history reachable.
const hintQueueCompactAt = 1024

// len is 0 for a queue that does not exist.
func (q *hintQueue) len() int {
	if q == nil {
		return 0
	}
	return len(q.items) - q.head
}

func (q *hintQueue) push(h pendingHint) {
	q.items = append(q.items, h)
	q.latest = max(q.latest, h.seq)
}

// pop removes the oldest hint. The consumed slot is cleared so its id string
// is not kept reachable by the backing array.
func (q *hintQueue) pop() (pendingHint, bool) {
	if q.head >= len(q.items) {
		return pendingHint{}, false
	}
	h := q.items[q.head]
	q.items[q.head] = pendingHint{}
	q.head++
	switch {
	case q.head == len(q.items):
		q.items, q.head = nil, 0
	case q.head >= hintQueueCompactAt && 2*q.head >= len(q.items):
		q.items = append([]pendingHint(nil), q.items[q.head:]...)
		q.head = 0
	}
	return h, true
}

// pendingHint travels through the fast-path hint queue between a producer
// (Enqueue / Abandon / MoveDueDelayed) and a consumer (Claim).
//
// It stands for the one index entry with its sequence. That entry can go while
// the hint is queued, and the ID can be used again, so a claim looks for the
// entry before it takes the task (completeClaim, popBatch).
type pendingHint struct {
	seq uint64
	id  string
}

// maxHintsPerQueue bounds how many task IDs one (cmd, tenant, prio) queue
// stages in memory, as the former channel capacity did. A hint refused at the
// cap, whether published or met by a rebuild, leaves its pending key durable
// and marks the queue overflowed: claims refill it from Pebble in key order
// once it drains (refillLocked). Memory is paid per hint held (about 24
// bytes plus the id), never per probed tuple.
const maxHintsPerQueue = 100_000

// overflowQueue names the (cmd, tenant, prio) of an overflowed hint queue so
// a refill can scan its pending keys. from is the first sequence it has to read:
// every entry before that has got its hint.
type overflowQueue struct {
	bucketRef
	from uint64
}

// dispatchCounters are the sizes of the dispatch index, stored under
// dispatchMu after every change and read without it.
type dispatchCounters struct {
	queues, hints, inflight, overflowed atomic.Int64
	// parked are the hints in the lines of concurrency keys. The lines count
	// them.
	parked atomic.Int64
}

const (
	taskRetention       = queuetopic.DefaultRetentionSeconds * time.Second
	defaultInspectLimit = 200

	// Claims take back expired leases at most once per defaultReconcileInterval
	// per (cmd, tenant).
	defaultReconcileInterval = 500 * time.Millisecond
)

// reconcileTracker mirrors the Redis-side implementation: atomic CAS on a
// per-(cmd,tenant) last-run timestamp. A timestamp older than the interval says
// nothing any more, so forget drops it: the names of queues come from clients.
type reconcileTracker struct {
	interval time.Duration
	last     sync.Map     // key: cmd + "\x00" + tenantID → *int64
	forgot   atomic.Int64 // when forget ran last
}

// forgetInterval is how often the claims make reconcileTracker forget.
const forgetInterval = time.Minute

func (rt *reconcileTracker) shouldRun(cmd domain.Command, tenantID string) bool {
	return rt.shouldRunAt(time.Now().UnixNano(), cmd, tenantID)
}

func (rt *reconcileTracker) shouldRunAt(now int64, cmd domain.Command, tenantID string) bool {
	if rt.interval <= 0 {
		return true
	}
	key := string(cmd) + "\x00" + tenantID
	threshold := now - int64(rt.interval)
	raw, _ := rt.last.LoadOrStore(key, new(int64))
	ptr := raw.(*int64)
	last := atomic.LoadInt64(ptr)
	if last > threshold || !atomic.CompareAndSwapInt64(ptr, last, now) {
		return false
	}
	if forgot := rt.forgot.Load(); now-forgot >= int64(forgetInterval) && rt.forgot.CompareAndSwap(forgot, now) {
		rt.forget(threshold)
	}
	return true
}

// forget drops the timestamps up to threshold.
func (rt *reconcileTracker) forget(threshold int64) {
	rt.last.Range(func(key, last any) bool {
		if atomic.LoadInt64(last.(*int64)) <= threshold {
			rt.last.Delete(key)
		}
		return true
	})
}

// OpenTaskRepository wires an open Pebble DB into the TaskRepository contract
// and rebuilds the in-memory dispatch state from what is on disk. tz is used
// for the "now" timestamps embedded in task JSON.
func OpenTaskRepository(db *DB, tz *time.Location, backoffPolicy string, backoffBaseSeconds, backoffMaxSeconds int) (*TaskRepository, error) {
	return openTaskRepository(db, tz, backoffPolicy, backoffBaseSeconds, backoffMaxSeconds, maxHintsPerQueue)
}

// newTaskRepository is NewTaskRepository with the per-queue hint cap; tests
// lower it to exercise overflow without 100,000 tasks.
func openTaskRepository(db *DB, tz *time.Location, backoffPolicy string, backoffBaseSeconds, backoffMaxSeconds, hintCap int) (*TaskRepository, error) {
	if backoffBaseSeconds <= 0 {
		backoffBaseSeconds = 5
	}
	if backoffMaxSeconds <= 0 {
		backoffMaxSeconds = 900
	}
	if backoffPolicy == "" {
		backoffPolicy = "exp_full_jitter"
	}
	r := &TaskRepository{
		db:                 db,
		tz:                 tz,
		backoffPolicy:      backoffPolicy,
		backoffBaseSeconds: backoffBaseSeconds,
		backoffMaxSeconds:  backoffMaxSeconds,
		reconcile:          reconcileTracker{interval: defaultReconcileInterval},
		leases:             db.Leases,
		queues:             make(map[string]*hintQueue),
		queued:             make(map[pendingHint]struct{}),
		hintKeys:           make(map[string]keyedHint),
		lines:              make(map[string]*lineQueue),
		inflight:           make(map[string]flight),
		overflow:           make(map[string]overflowQueue),
		hintCap:            hintCap,
		doneScan:           maxDoneScan,
		claimFallback:      claimFallback,
		delayedRecheck:     delayedRecheck,
	}
	r.dispatchCond = sync.NewCond(&r.dispatchMu)
	r.db.waiting.lead = r.ensureLeaderDispatch
	// A member of a Raft group dispatches nothing before it leads, and then it
	// rebuilds all of this from the log it has applied.
	r.leases.setCounting(db.repl == nil)
	db.onRouted = r.announceCopy
	// Re-seed in-memory hint queues from any pending keys that survived a
	// previous shutdown. Has to happen before any handler starts serving
	// claims; that's why we do it in the constructor. A queue deeper than
	// the cap is seeded up to it and refilled by claims, never an error.
	if err := r.db.waiting.recount(r.recoverQueues); err != nil {
		return nil, fmt.Errorf("pebble queue recovery: %w", err)
	}
	if r.db.repl != nil {
		// This node may not lead the shard. If it does, the rebuild in front of
		// the first operation counts the tasks.
		r.db.waiting.forget()
	}
	// Phase 6 / M2: in-memory lease table replaces the on-disk
	// KeyLease index. Best-effort recovery — if it fails the worst
	// case is reaper noticing lease expiry one tick later than ideal.
	if err := r.recoverLeases(); err != nil {
		return nil, fmt.Errorf("pebble lease recovery: %w", err)
	}
	r.noteFootprintLocked()
	if src, ok := r.db.repl.(leadershipSource); ok {
		// goroutine: exits when LeaderObservation closes (raft.DB.Close).
		go r.watchLeadership(src)
	}
	return r, nil
}

// SetDeadLetterCallback sets what is told of a task that ends because a claim
// finds its lease expired. Whether a claim or the reaper finds it is a matter of
// timing, so both get the same callback (ReaperOptions.DLQCallback). It must run
// before the first claim.
func (r *TaskRepository) SetDeadLetterCallback(fn DeadLetterCallback) { r.leaseDeadLetter = fn }

// SetRoutedCallback sets who is told of a queue that got a task because one of
// another queue was dead-lettered (dead_letter_routing.go). No request created
// that task, so no service hears of it otherwise. The callback runs on its own,
// after the commit, and may take its time: the store stays open until it is
// done. Call it before anything claims or finishes tasks.
func (r *TaskRepository) SetRoutedCallback(fn func(cmd domain.Command, tenantID string)) {
	r.routed = fn
}

func (r *TaskRepository) announceCopy(route deadLetterRoute) {
	r.announceEnqueue(route.copied, false, route.seq)
	if r.routed != nil {
		go r.db.runOpen(func() { r.routed(route.copied.Command, route.copied.TenantID) })
	}
}

func (r *TaskRepository) now() time.Time {
	if r.clock != nil {
		return r.clock().In(r.tz)
	}
	return time.Now().In(r.tz)
}

// Get returns the stored task, or domain.ErrTaskNotFound. A task past its
// deadline is domain.ErrTaskExpired.
func (r *TaskRepository) Get(ctx context.Context, taskID string) (*domain.Task, error) {
	v, err := r.db.Get(KeyTask(taskID))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, domain.ErrTaskNotFound
		}
		return nil, err
	}
	var t domain.Task
	if err := sonic.Unmarshal(v, &t); err != nil {
		return nil, fmt.Errorf("unmarshal task: %w", err)
	}
	if err := r.db.checkTaskExpiry(&t); err != nil {
		return nil, err
	}
	return &t, nil
}

// queueKey is the stable string identifier used to look up the per-queue
// hint FIFO. Uses the same normalization as the on-disk keys (cmdSeg
// lowercases, tenantSeg maps "" → "_") so that recoverQueues — which
// parses the (cmd, tenant) tuple out of disk keys — and producer-side
// publishes coming in with the raw API cmd resolve to the same queue.
// Without this, recovered hints land on a different map entry from the one
// Claim later reads from, stranding the IDs.
func queueKey(cmd domain.Command, tenantID string, prio int) string {
	return cmdSeg(cmd) + "\x00" + tenantSeg(tenantID) + "\x00" + strconv.Itoa(prio)
}

// inQueue reports whether t is a task of (cmd, tenantID), by the names the index
// uses. An entry that leads to a task of another queue is stale: before v0.6.0
// an ID that was used again could leave the entry of an earlier task behind.
func inQueue(t *domain.Task, cmd domain.Command, tenantID string) bool {
	return cmdSeg(t.Command) == cmdSeg(cmd) && tenantSeg(t.TenantID) == tenantSeg(tenantID)
}

// takeDelayed takes the delayed tasks of (cmd, tenantID) until the caller
// gives them back with free. It reports false while somebody else has them.
// Same normalization rules as queueKey so concurrent callers converge on the
// same entry.
func (r *TaskRepository) takeDelayed(cmd domain.Command, tenantID string) (free func(), ok bool) {
	k := cmdSeg(cmd) + "\x00" + tenantSeg(tenantID)
	if _, taken := r.delayedMoves.LoadOrStore(k, struct{}{}); taken {
		return nil, false
	}
	return func() { r.delayedMoves.Delete(k) }, true
}
