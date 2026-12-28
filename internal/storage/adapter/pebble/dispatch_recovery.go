package pebble

import (
	"context"
	"errors"
	"log/slog"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// leadershipSource is the piece of *raft.DB the dispatch index needs.
// It lives here so this package does not import raft.
type leadershipSource interface {
	IsLeader() bool
	LeaderObservation() <-chan bool
	LeadershipEpoch() uint64
	Barrier(ctx context.Context) error
}

// ensureLeaderDispatch makes this process the owner of the in-memory
// dispatch index before a write. Standalone Pebble returns immediately.
// A Raft follower returns NotLeaderError. A new leader waits until a
// barrier has applied the log and the pending/delayed/lease indexes
// have been rebuilt from that log. It implies RequireCurrentLeader: what the
// caller reads from the store after it may decide a write.
func (r *TaskRepository) ensureLeaderDispatch(ctx context.Context) error {
	if r.db.repl == nil {
		return nil
	}
	for {
		done, err := r.dispatchPass(ctx)
		if done {
			return err
		}
	}
}

// EnsureLeaderDispatch is ensureLeaderDispatch for background work outside
// this package's request paths: it returns once this process leads, a
// barrier has applied every entry committed before its term, and the
// dispatch index has been rebuilt from that state. Standalone Pebble
// returns immediately.
func (r *TaskRepository) EnsureLeaderDispatch(ctx context.Context) error {
	return r.ensureLeaderDispatch(ctx)
}

// dispatchPass finishes the leadership check, rebuilds the index, or waits
// for the goroutine already rebuilding. done is false when the caller should
// check again because a rebuild, its own or another's, completed.
func (r *TaskRepository) dispatchPass(ctx context.Context) (bool, error) {
	r.dispatchMu.Lock()
	if err := ctx.Err(); err != nil {
		r.dispatchMu.Unlock()
		return true, err
	}
	if !r.db.repl.IsLeader() {
		url := r.db.repl.LeaderHTTPAddr()
		r.dispatchMu.Unlock()
		return true, &NotLeaderError{LeaderURL: url, db: r.db}
	}
	if epoch := r.leadershipEpoch(); r.dispatchReady && r.rebuiltEpoch == epoch {
		r.dispatchMu.Unlock()
		r.db.noteLeadership(ctx, epoch)
		return true, nil
	}
	if r.rebuilding {
		r.dispatchCond.Wait()
		r.dispatchMu.Unlock()
		return false, nil
	}
	r.rebuilding = true
	r.dispatchMu.Unlock()
	// A rebuild that succeeded is checked like any other: the leadership may
	// have changed while it scanned.
	err := r.completeRebuild(ctx)
	return err != nil, err
}

// completeRebuild waits for the barrier of the current leadership and then
// rebuilds the dispatch index. The index belongs to the leadership whose
// barrier came before the scan, whatever this node leads once it is done.
func (r *TaskRepository) completeRebuild(ctx context.Context) error {
	epoch, err := r.db.currentLeadership(ctx)
	r.dispatchMu.Lock()
	defer r.dispatchMu.Unlock()
	if err == nil {
		err = r.rebuildLocked()
	}
	if err == nil {
		r.rebuiltEpoch = epoch
		r.dispatchReady = true
		r.db.waiting.leadership.Store(epoch + 1)
		// The rebuild may have found tasks an earlier leader accepted.
		r.db.activity.signalAll()
	}
	r.rebuilding = false
	r.dispatchCond.Broadcast()
	return err
}

func (r *TaskRepository) leadershipEpoch() uint64 {
	src, ok := r.db.repl.(leadershipSource)
	if !ok {
		return 0
	}
	return src.LeadershipEpoch()
}

// rebuildWarnEvery rate-limits the warning of a failed election-time
// rebuild; claims and reaper ticks retry the rebuild meanwhile.
const rebuildWarnEvery = 5 * time.Minute

// watchLeadership rebuilds the dispatch index on each election win and
// drops it on each loss. The goroutine exits when LeaderObservation is
// closed, which raft.DB.Close does by closing stopCh.
func (r *TaskRepository) watchLeadership(src leadershipSource) {
	var lastWarn time.Time
	// The rebuild reads Pebble outside any request; runOpen keeps it from
	// racing DB.Close during shutdown.
	rebuild := func() bool {
		return r.db.runOpen(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			err := r.ensureLeaderDispatch(ctx)
			cancel()
			if warnRebuildFailure(err, time.Now(), &lastWarn) {
				slog.Warn("codeq: election-time dispatch rebuild failed; claims and reaper sweeps wait for it and retry",
					"event", "codeq_dispatch_rebuild_failed", "errorClass", dispatchErrorClass(err))
			}
		})
	}
	if src.IsLeader() && !rebuild() {
		return
	}
	for {
		leader, ok := <-src.LeaderObservation()
		if !ok {
			return
		}
		if !leader && !src.IsLeader() {
			r.dispatchMu.Lock()
			r.dispatchReady = false
			// The new leader counts them now.
			r.leases.setCounting(false)
			r.db.waiting.forget()
			r.dropLinesLocked()
			r.dispatchCond.Broadcast()
			r.dispatchMu.Unlock()
			// Waiting claims learn that this node no longer serves them
			// and are answered, or forwarded, with the new leader.
			r.db.activity.signalAll()
			continue
		}
		if !rebuild() {
			return
		}
	}
}

// warnRebuildFailure reports whether a failed election-time rebuild should
// be logged now: not for success or a lost leadership, and at most once per
// rebuildWarnEvery. Only the watcher goroutine uses lastWarn.
func warnRebuildFailure(err error, now time.Time, lastWarn *time.Time) bool {
	var notLeader *NotLeaderError
	if err == nil || errors.As(err, &notLeader) {
		return false
	}
	if !lastWarn.IsZero() && now.Sub(*lastWarn) < rebuildWarnEvery {
		return false
	}
	*lastWarn = now
	return true
}

// Fixed classes of a leader-readiness failure; logs carry these instead of
// the error text.
const (
	errClassNone      = "none"
	errClassNotLeader = "not_leader"
	errClassTimeout   = "timeout"
	errClassCanceled  = "canceled"
	errClassOther     = "barrier_or_storage"
)

// dispatchErrorClass is the fixed class of a leader-readiness failure.
func dispatchErrorClass(err error) string {
	var notLeader *NotLeaderError
	switch {
	case err == nil:
		return errClassNone
	case errors.As(err, &notLeader), errors.Is(err, ErrNotLeader):
		return errClassNotLeader
	case errors.Is(err, context.DeadlineExceeded):
		return errClassTimeout
	case errors.Is(err, context.Canceled):
		return errClassCanceled
	default:
		return errClassOther
	}
}

// rebuildLocked replaces process-local dispatch state with a scan of
// the replicated Pebble keyspace. Caller holds dispatchMu.
//
// Calls that passed the leader gate in an earlier leadership of this node can
// still commit while it scans, and get to the lines and the leases only after it.
// So the leases are read first, and then the waiting tasks in one piece. A task
// that is given back meanwhile is in one of the scans or in both, and its room in
// its concurrency key is taken until that call has put it in its line: nobody of
// the key passes it. The other way round it could be in neither. A claim takes a
// task in the other direction, but it has the room and the place of the task in
// its own hands, and they count all the time.
func (r *TaskRepository) rebuildLocked() error {
	defer r.noteFootprintLocked()
	r.drainHintsLocked()
	r.leases.Clear()
	r.leases.setCounting(true)
	if err := r.recoverLeases(); err != nil {
		return err
	}
	if r.betweenScans != nil {
		r.betweenScans()
	}
	return r.db.waiting.recount(r.recoverQueues)
}

// drainHintsLocked drops every hint queue and overflow mark, the lines of the
// concurrency keys, and the hints kept for tasks in flight. The rebuild that
// follows scans the pending keys back, and theirs may be others by now: another
// leader counts its sequences on its own. Caller holds dispatchMu.
func (r *TaskRepository) drainHintsLocked() {
	clear(r.queues)
	clear(r.overflow)
	r.dropLinesLocked()
	r.queued = make(map[pendingHint]struct{})
	r.hintKeys = make(map[string]keyedHint)
	for id, f := range r.inflight {
		r.inflight[id] = flight{own: f.own, key: f.key}
	}
}

// sendHintLocked publishes one hint of a task without a concurrency key
// (sendKeyedLocked is for the others). The queue of (cmd, tenant, prio) is
// created on its first hint. It reports false when the hint was not queued,
// because the queue holds as many as it may or has overflowed before this
// entry. Either way the pending key is read back in key order once the queue
// drains. Caller holds dispatchMu (NewTaskRepository's recovery runs before any
// other goroutine can see the repository).
func (r *TaskRepository) sendHintLocked(cmd domain.Command, tenantID string, prio int, seq uint64, id string) bool {
	if _, busy := r.inflight[id]; busy {
		r.keepHintLocked(cmd, tenantID, prio, seq, id)
		return true
	}
	return r.queueHintLocked(bucketRef{cmd: cmd, tenantID: tenantID, prio: prio}, pendingHint{seq: seq, id: id}, hintKey{})
}

func (r *TaskRepository) queueHintLocked(b bucketRef, h pendingHint, k hintKey) bool {
	if _, ok := r.queued[h]; ok {
		return true
	}
	key := b.key()
	defer r.noteFootprintLocked()
	if o, over := r.overflow[key]; over && h.seq >= o.from {
		return false
	}
	if !r.pushHintLocked(key, h, k) {
		// Also when the queue had overflowed. Then this is the hint of a claim
		// that failed, or of a create that was overtaken by later ones.
		r.overflow[key] = overflowQueue{bucketRef: b, from: h.seq}
		return false
	}
	return true
}

// flight is a task that a claim or an administrator has in hand.
type flight struct {
	// own is the sequence of the hint a claim popped for it, and 0, which no
	// entry has, for an administrator. The claim sends that hint back itself
	// if it does not take the task.
	own uint64
	// key is the concurrency key of the hint a claim popped, if it has one.
	key hintKey
	// missed is the latest other hint for the task: one that was published
	// meanwhile, or one a claim or a refill passed over. It is nil when there
	// was none.
	missed *readyEntry
	// waits are the lines whose first task this is.
	waits []*keyLine
}

// keepHintLocked keeps a hint for a task that is in flight. Whoever has the task
// in hand may have looked at it before the entry behind the hint was written, or
// may leave it alone, and then this is the only hint the task has. Caller holds
// dispatchMu.
func (r *TaskRepository) keepHintLocked(cmd domain.Command, tenantID string, prio int, seq uint64, id string) {
	f := r.inflight[id]
	if seq == f.own || (f.missed != nil && f.missed.seq >= seq) {
		return
	}
	f.missed = &readyEntry{cmd: cmd, tenantID: tenantID, prio: prio, seq: seq}
	r.inflight[id] = f
}

// landLocked ends the flight of a task. It sends the hint that was kept, if any,
// gives the lines that waited for the task a turn, and wakes a claim for them:
// the ones that looked meanwhile saw nothing and may sleep. A hint that has become
// stale is dropped by the claim that meets it. Caller holds dispatchMu.
func (r *TaskRepository) landLocked(id string) {
	f := r.inflight[id]
	delete(r.inflight, id)
	if f.missed != nil {
		r.sendHintLocked(f.missed.cmd, f.missed.tenantID, f.missed.prio, f.missed.seq, id)
		r.db.NoteQueueActivity(f.missed.cmd, f.missed.tenantID)
	}
	for _, line := range f.waits {
		line.queue.offer(line)
		r.db.wakeQueue(line.queue.ref)
	}
}

// pushHintLocked appends one hint to the queue of key unless it holds as many
// as it may: hintCap, less what is parked next to it. Caller holds dispatchMu and
// has checked the dedupe sets.
func (r *TaskRepository) pushHintLocked(key string, h pendingHint, k hintKey) bool {
	q := r.queues[key]
	if q == nil {
		q = &hintQueue{}
		r.queues[key] = q
	}
	room := r.hintCap
	if lines := r.lines[key]; lines != nil {
		room -= min(lines.parked, r.hintCap/2)
	}
	if q.len() >= room {
		return false
	}
	q.push(h)
	r.queued[h] = struct{}{}
	if k.name != "" {
		r.hintKeys[h.id] = keyedHint{hintKey: k, seq: h.seq}
	}
	r.db.RaiseSeq(h.seq)
	return true
}

// prioritySet is a set of task priorities, one bit each.
type prioritySet uint16

func (s prioritySet) has(prio int) bool { return s&(1<<prio) != 0 }

// readyPriorities returns the priorities of (cmd, tenant) at which a claim
// would find a hint, in memory or, for an overflowed queue, by refilling it. A
// claim asks once and then goes only there. Trying every priority in turn took
// the dispatch lock ten times to find an empty queue.
//
// Whatever makes a claim treat a queue as empty although it has tasks belongs
// here, so that everybody who asks gets the same answer.
func (r *TaskRepository) readyPriorities(cmd domain.Command, tenantID string) prioritySet {
	lim, err := r.db.limitsOf(context.Background(), cmd, tenantID)
	if err != nil {
		// Whether a limit applies is not known. The claim that is woken for the
		// queue reads the limits again and reports the error.
		lim = dispatchLimits{queue: refOf(cmd, tenantID)}
	}
	ready, _ := r.readyWithin(cmd, tenantID, lim)
	return ready
}

// readyWithin is readyPriorities for a caller that knows the limits of the
// queue. A paused queue looks empty whatever its limits say, and the resume
// wakes a claim for it (pausedQueues). When a limit leaves no room the queue
// looks empty too, and a claim is woken for it once there is room (InFlight).
// readyWithin also says which limit it was.
func (r *TaskRepository) readyWithin(cmd domain.Command, tenantID string, lim dispatchLimits) (prioritySet, refusal) {
	if r.db.queuePause(cmd, tenantID).Paused {
		return 0, notRefused
	}
	ready := r.hintedPriorities(cmd, tenantID, lim.keys)
	if ready == 0 {
		return 0, notRefused
	}
	if refused := r.leases.inFlight.refuses(cmd, lim); refused != notRefused {
		return 0, refused
	}
	return ready, notRefused
}

// queueView is a queue as one claim finds it.
type queueView struct {
	lim dispatchLimits
	// ready are the priorities that may have a task for the claim. There are
	// none once a limit has turned the claim away.
	ready prioritySet
	reads int // from storage, by this claim (readsPerLook)
}

// lookAt is the first look of a claim at a queue.
func (r *TaskRepository) lookAt(ctx context.Context, cmd domain.Command, tenantID string) (queueView, error) {
	lim, err := r.db.limitsOf(ctx, cmd, tenantID)
	if err != nil {
		return queueView{}, err
	}
	view := queueView{lim: lim}
	var refused refusal
	if view.ready, refused = r.readyWithin(cmd, tenantID, lim); refused != notRefused {
		view.turnAway(cmd, refused)
	}
	return view, nil
}

// turnAway ends the look of a claim at the queue: a limit that leaves no room
// for this task leaves none for a task of another priority.
func (v *queueView) turnAway(cmd domain.Command, refused refusal) {
	v.ready = 0
	if refused == outOfTokens {
		metrics.DispatchThrottledTotal.WithLabelValues(metrics.Command(cmd)).Inc()
	}
}

// hintedPriorities returns the priorities of (cmd, tenant) at which there is a
// hint, in memory or in storage, that waits for nothing but a claim. keys is
// what the policy of the queue says about concurrency keys.
func (r *TaskRepository) hintedPriorities(cmd domain.Command, tenantID string, keys keyPolicy) prioritySet {
	key := []byte(queueKey(cmd, tenantID, coretask.MinPriority))
	digit := &key[len(key)-1] // a priority is one digit, the last of the key
	var ready prioritySet
	r.dispatchMu.Lock()
	defer r.dispatchMu.Unlock()
	if len(r.queues) == 0 && len(r.overflow) == 0 && len(r.lines) == 0 {
		return ready
	}
	r.offerPostedLocked()
	for prio := coretask.MinPriority; prio <= coretask.MaxPriority; prio++ {
		*digit = "0123456789"[prio]
		_, over := r.overflow[string(key)]
		if over || r.queues[string(key)] != nil || r.lines[string(key)].hasTurn(keys) {
			ready |= 1 << prio
		}
	}
	return ready
}

// takenHint is a hint that a claim has in hand, with what it took under the
// limits for the task behind it: a place under the caps, and room in the
// concurrency key if the task has one. Both are nil once the lease has them.
type takenHint struct {
	pendingHint
	place *queueLoad
	room  *keyLoad
}

// popHintWithinBudget takes the oldest hint of (cmd, tenant, prio) whose task
// nobody has in hand and whose concurrency key has room, and a place for its
// task. When a limit leaves no place the hint stays where it is. A nil budget
// preserves the batch-claim traversal. Single claims account for every removed
// hint, including a reserved task, before inspecting its body. A queue that
// drains is dropped, so an idle tuple holds no memory and a probe of an empty
// priority allocates nothing; an overflowed queue is refilled from Pebble when it
// is found empty.
func (r *TaskRepository) popHintWithinBudget(ctx context.Context, cmd domain.Command, tenantID string, prio int, view *queueView, remaining *int) (takenHint, bool) {
	l := look{bucketRef: bucketRef{cmd: cmd, tenantID: tenantID, prio: prio}, view: view, remaining: remaining}
	l.key = l.bucketRef.key()
	for ctx.Err() == nil && (remaining == nil || *remaining > 0) {
		if h, step := r.lookOnce(&l); step != lookPause {
			return h, step == lookTook
		}
	}
	return takenHint{}, false
}

// dropNextHintLocked removes the first hint of a queue. A queue that drains is
// dropped, so a queue in the map always has a hint. Caller holds dispatchMu.
func (r *TaskRepository) dropNextHintLocked(key string) {
	q := r.queues[key]
	h, _ := q.pop()
	delete(r.queued, h)
	if _, keyed := r.keyOfHintLocked(h); keyed {
		delete(r.hintKeys, h.id)
	}
	if q.len() == 0 {
		delete(r.queues, key)
	}
}

// DispatchFootprint is the leader-local claim index held in memory: hint
// queues, hints (those parked in the lines of concurrency keys among them),
// in-flight claims and leases, plus the queues whose pending keys exceed their
// cap (Overflowed). Memory is proportional to these counts. It is sampled on a
// timer for metrics and memory-pressure logs.
type DispatchFootprint struct {
	Queues     int
	Hints      int
	InFlight   int
	Leases     int
	Overflowed int
}

// DispatchFootprint samples the dispatch index without taking dispatchMu, so
// the storage monitor never waits behind a rebuild or a refill; the counters
// are stored under that lock after every change.
func (r *TaskRepository) DispatchFootprint() DispatchFootprint {
	return DispatchFootprint{
		Queues:     int(r.footprint.queues.Load()),
		Hints:      int(r.footprint.hints.Load() + r.footprint.parked.Load()),
		InFlight:   int(r.footprint.inflight.Load()),
		Leases:     r.leases.Len(),
		Overflowed: int(r.footprint.overflowed.Load()),
	}
}

// noteFootprintLocked stores the dispatch index sizes for DispatchFootprint.
// queued holds exactly the hints in the hint queues, and a lineQueue counts its
// own. Caller holds dispatchMu.
func (r *TaskRepository) noteFootprintLocked() {
	r.footprint.queues.Store(int64(len(r.queues)))
	r.footprint.hints.Store(int64(len(r.queued)))
	r.footprint.inflight.Store(int64(len(r.inflight)))
	r.footprint.overflowed.Store(int64(len(r.overflow)))
}

// ObserveDispatchMetrics publishes DispatchFootprint under the shard label
// and returns it. Sampled on the storage monitor's timer, never per request.
func (r *TaskRepository) ObserveDispatchMetrics(shard string) DispatchFootprint {
	f := r.DispatchFootprint()
	metrics.DispatchHintQueues.WithLabelValues(shard).Set(float64(f.Queues))
	metrics.DispatchHints.WithLabelValues(shard).Set(float64(f.Hints))
	metrics.DispatchInFlight.WithLabelValues(shard).Set(float64(f.InFlight))
	metrics.DispatchOverflowedQueues.WithLabelValues(shard).Set(float64(f.Overflowed))
	metrics.LeaseEntries.WithLabelValues(shard).Set(float64(f.Leases))
	return f
}

func (r *TaskRepository) finishHint(cmd domain.Command, tenantID string, prio int, h pendingHint, republish bool) {
	if republish {
		defer r.db.NoteQueueActivity(cmd, tenantID) // after the unlock
	}
	r.dispatchMu.Lock()
	defer r.dispatchMu.Unlock()
	defer r.noteFootprintLocked()
	key := r.inflight[h.id].key
	r.landLocked(h.id)
	switch {
	case !republish:
	case key.name != "":
		r.joinLocked(bucketRef{cmd: cmd, tenantID: tenantID, prio: prio}, h, key)
	default:
		r.sendHintLocked(cmd, tenantID, prio, h.seq, h.id)
	}
}

// letGo is finishHint for a claim that may still have what it took under the
// limits. That is given up last: the task is in its line by then, so on an ordered
// queue nobody gets a later one of its key.
func (r *TaskRepository) letGo(tenantID string, h heldHint, republish bool) {
	r.finishHint(h.cmd, tenantID, h.priority, h.hint.pendingHint, republish)
	r.giveBack(&h.hint)
}

// giveBack gives up the place and the room of a claim that does not start the
// task it took them for.
func (r *TaskRepository) giveBack(h *takenHint) {
	r.leases.leaveKey(h.room)
	r.leases.inFlight.cancel(h.place)
	h.room, h.place = nil, nil
}

// NoteDelayed is told of every new delayed key, once it is committed. If claims
// wait for the queue, its alarm is set for the new key when no other is due
// before it.
func (r *TaskRepository) NoteDelayed(cmd domain.Command, tenantID string) {
	if r.db.activity.waiting.Load() == 0 {
		return
	}
	if ref := refOf(cmd, tenantID); r.db.activity.waitedFor(ref) {
		r.watchDelayed(ref)
	}
}
