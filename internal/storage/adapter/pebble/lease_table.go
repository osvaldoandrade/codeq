package pebble

import (
	"sync"
	"time"

	"github.com/bytedance/sonic"

	"github.com/osvaldoandrade/codeq/internal/storage/queuekey"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// leaseEntry is the in-memory record for one in-progress task's lease.
// Kept tiny because the reaper iterates the whole table on every sweep
// — 64 bytes per active task × 1M concurrent leases = 64 MiB cap.
type leaseEntry struct {
	workerID string
	cmd      domain.Command // for reaper's per-(cmd,tenant) backoff bookkeeping
	tenantID string
	untilU   int64 // unix seconds; reaper compares against time.Now().Unix()
	// place is where InFlight counts the lease. It is nil in a table that does
	// not count.
	place *queueLoad
}

// leaseTable is the Phase 6 / M2 replacement for the on-disk KeyLease
// index. Every Claim sets an entry; every Heartbeat extends it; every
// Submit / Nack / Abandon clears it; the reaper sweeps in-memory for
// expired entries and Nacks via the existing requeueExpiredOne path.
//
// Crash recovery: the lease table is volatile by design. On Open() we
// scan KeyInprog and rebuild the table from each task's persisted
// LeaseUntil RFC3339 timestamp. Workers whose lease is recovered get
// to keep running until their lease expires for real; workers whose
// lease has already passed get their task requeued by the reaper's
// first sweep — exactly the behavior an expired lease ALWAYS had,
// just without 1 KeyLease Set per Claim and 1 Get per reaper tick.
//
// Concurrency: sync.RWMutex around a plain map. Tried sync.Map; it
// makes ForEach iteration (reaper) much more expensive because of
// the load-then-CAS-replace pattern, and reaper iteration cost is
// the hot path we're trying to win back from Pebble.
//
// Every entry is also a place in inFlight, and room in the concurrency key of its
// task, so every way in and out of the table keeps the counts right. The limits
// hold what this node dispatches, so the table of a shard that it does not lead
// does not count: its entries are those of an earlier leadership, or of the store
// as it was opened.
type leaseTable struct {
	inFlight *InFlight // set before the first use of the table

	mu     sync.RWMutex
	m      map[string]leaseEntry
	counts bool
	// perQueue is how many leases with a place each queue has in this table.
	// InFlight counts the places of all shards together, and those of the claims
	// that have no lease yet.
	perQueue map[*queueLoad]int64
	// keys is the room that the tasks take in their concurrency keys. It
	// follows the leases as the places do.
	keys keyRooms
	// ended holds the tasks whose lease ended while recoverLeases runs, and is
	// nil otherwise (recover).
	ended map[string]struct{}
}

func newLeaseTable() *leaseTable {
	return &leaseTable{
		inFlight: NewInFlight(0),
		m:        make(map[string]leaseEntry, 1024),
		counts:   true,
		perQueue: make(map[*queueLoad]int64),
	}
}

// Set installs a lease of a task without a concurrency key, replacing any
// previous entry. The caps have no say in it.
func (t *leaseTable) Set(taskID, workerID string, cmd domain.Command, tenantID string, untilU int64) {
	t.grant(taskID, leaseEntry{workerID: workerID, cmd: cmd, tenantID: tenantID, untilU: untilU}, nil)
}

// grant installs the lease e, replacing any previous entry. A claim hands over
// the place it took in e.place, and the room it entered in the key of the task.
func (t *leaseTable) grant(taskID string, e leaseEntry, room *keyLoad) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.putLocked(taskID, e)
	t.occupyLocked(taskID, room)
}

// restore installs the lease that the store says the task has.
func (t *leaseTable) restore(task *domain.Task, untilU int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.restoreLocked(task, untilU)
}

func (t *leaseTable) restoreLocked(task *domain.Task, untilU int64) {
	t.putLocked(task.ID, leaseEntry{workerID: task.WorkerID, cmd: task.Command, tenantID: task.TenantID, untilU: untilU})
	if t.counts {
		t.occupyLocked(task.ID, t.enterAnywayLocked(keyOf(task)))
	}
}

func (t *leaseTable) putLocked(taskID string, e leaseEntry) {
	delete(t.ended, taskID)
	replaced := t.m[taskID].place
	if t.counts && e.place == nil {
		e.place = t.inFlight.add(e.cmd, refOf(e.cmd, e.tenantID))
	}
	if !t.counts {
		// The shard went to another leader while the claim committed.
		replaced, e.place = e.place, nil
	} else {
		t.countLocked(replaced, -1)
		t.countLocked(e.place, 1)
	}
	t.m[taskID] = e
	t.inFlight.giveUp(replaced)
}

// countLocked changes the number of leases in the queue of place, unless there is
// no place. Caller holds mu.
func (t *leaseTable) countLocked(place *queueLoad, n int64) {
	if place == nil {
		return
	}
	if t.perQueue[place] += n; t.perQueue[place] == 0 {
		delete(t.perQueue, place)
	}
}

// queues returns how many tasks of each queue are in progress in this shard. It
// has none while this node does not lead the shard.
func (t *leaseTable) queues() map[queueRef]int64 {
	t.mu.RLock()
	defer t.mu.RUnlock()
	leases := make(map[queueRef]int64, len(t.perQueue))
	for place, n := range t.perQueue {
		leases[place.queue] += n
	}
	return leases
}

// Delete drops the entry for taskID, and its room or its hold on its
// concurrency key. Idempotent.
func (t *leaseTable) Delete(taskID string) {
	t.mu.Lock()
	place := t.dropLocked(taskID)
	t.endRoomLocked(taskID)
	t.mu.Unlock()
	t.inFlight.giveUp(place)
}

// drop is Delete for a task that is not in progress any more, says the store. If
// it is delayed and holds its concurrency key it keeps the key.
func (t *leaseTable) drop(taskID string) {
	t.mu.Lock()
	place := t.dropLocked(taskID)
	if !t.keys.tasks[taskID].held {
		t.endRoomLocked(taskID)
	}
	t.mu.Unlock()
	t.inFlight.giveUp(place)
}

// dropLocked removes the entry for taskID and returns its place, which the
// caller gives up.
func (t *leaseTable) dropLocked(taskID string) *queueLoad {
	place := t.m[taskID].place
	t.countLocked(place, -1)
	delete(t.m, taskID)
	if t.ended != nil {
		t.ended[taskID] = struct{}{}
	}
	return place
}

// Get returns the entry and whether it exists. Reaper uses this to
// double-check at requeue time so a Heartbeat that arrived between
// the sweep snapshot and the requeue doesn't lose its task.
func (t *leaseTable) Get(taskID string) (leaseEntry, bool) {
	t.mu.RLock()
	e, ok := t.m[taskID]
	t.mu.RUnlock()
	return e, ok
}

// LeaseHolder is a worker that has a task in progress.
type LeaseHolder struct{ WorkerID, TenantID string }

// holders adds the workers with a lease of this shard that is not over at now. It adds
// none while this node does not lead the shard.
func (t *leaseTable) holders(now int64, to map[LeaseHolder]struct{}) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if !t.counts {
		return
	}
	for _, e := range t.m {
		if e.untilU >= now {
			to[LeaseHolder{e.workerID, e.tenantID}] = struct{}{}
		}
	}
}

// AddLeaseHolders adds the workers to a set that have a task of this store in progress.
// Only the leader of the shard knows them.
func (d *DB) AddLeaseHolders(now time.Time, to map[LeaseHolder]struct{}) {
	d.Leases.holders(now.Unix(), to)
}

// Extend updates untilU for taskID, but only if workerID of tenantID still
// owns the entry: a lease belongs to a worker inside a tenant, so the same
// worker ID in another tenant is another holder. Returns false if the task
// isn't owned by that holder (or has no lease anymore — e.g. another worker
// re-claimed after expiry).
func (t *leaseTable) Extend(taskID, workerID, tenantID string, untilU int64) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.m[taskID]
	if !ok || e.workerID != workerID || e.tenantID != tenantID {
		return false
	}
	e.untilU = untilU
	t.m[taskID] = e
	return true
}

// SnapshotExpired returns IDs whose untilU is in the past (≤ now).
// Caller is the reaper; it iterates the returned slice and Nacks
// each one. Bounded by `limit` so a huge table doesn't lock the
// reaper for too long per sweep — subsequent sweeps catch the rest.
func (t *leaseTable) SnapshotExpired(now int64, limit int) []string {
	if limit <= 0 {
		limit = 256
	}
	out := make([]string, 0, limit)
	t.mu.RLock()
	for id, e := range t.m {
		if e.untilU <= now {
			out = append(out, id)
			if len(out) >= limit {
				break
			}
		}
	}
	t.mu.RUnlock()
	return out
}

// Clear drops every entry. Leadership rebuild calls it before
// recoverLeases so a stale process-local table cannot hide replicated
// in-progress tasks or, worse, disagree with them.
func (t *leaseTable) Clear() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.uncountLocked()
	t.m = make(map[string]leaseEntry, 1024)
}

// setCounting says whether the leases of the table count toward the caps, which
// they do while this node leads the shard.
func (t *leaseTable) setCounting(counts bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !counts {
		t.uncountLocked()
	}
	t.counts = counts
}

// counting reports whether this node dispatches the tasks of the shard and
// knows their leases.
func (t *leaseTable) counting() bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.counts
}

// uncountLocked gives up the places and the room of every entry. Caller holds
// mu.
func (t *leaseTable) uncountLocked() {
	t.forgetRoomsLocked()
	clear(t.perQueue)
	for id, e := range t.m {
		if e.place != nil {
			t.inFlight.giveUp(e.place)
			e.place = nil
			t.m[id] = e
		}
	}
}

// recovering starts a scan of the store for leases or holds, and the returned
// function ends it.
func (t *leaseTable) recovering() func() {
	t.mu.Lock()
	t.ended = make(map[string]struct{})
	t.mu.Unlock()
	return func() {
		t.mu.Lock()
		t.ended = nil
		t.mu.Unlock()
	}
}

// recover installs a lease that a scan found. The scan is not alone: a result
// that passed the leader gate commits next to it. If the lease has ended since
// the scan read the task, its entry would come back here after Delete took it,
// and hold a place until the lease would have run out.
func (t *leaseTable) recover(task *domain.Task, untilU int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, over := t.ended[task.ID]; !over {
		t.restoreLocked(task, untilU)
	}
}

// Len returns the current entry count. Used by tests and metrics.
func (t *leaseTable) Len() int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.m)
}

// recoverLeases rebuilds the in-memory lease table from the on-disk
// inprog index. Runs once at Open(). Walks every key under codeq/q/
// .../inprog/, fetches the task body, and uses its LeaseUntil
// timestamp to seed the table. Tasks whose LeaseUntil is in the
// past land in the table with an already-expired entry — the
// reaper's first sweep picks them up and Nacks via the existing
// requeueExpiredOne path. Net effect: a restart is transparent to
// workers whose lease hasn't expired and indistinguishable from
// "the reaper noticed the expiry one tick later" for those whose
// lease has.
//
// Errors are best-effort: a corrupt entry skips, doesn't abort the
// whole recovery. The on-disk inprog set + task bodies are the
// source of truth; this is only the in-memory cache.
func (r *TaskRepository) recoverLeases() error {
	if r.leases == nil {
		r.leases = r.db.Leases
	}
	defer r.leases.recovering()()
	return r.db.eachEntry(func(entry queuekey.Entry, value []byte) {
		r.db.RaiseSeq(readNote(value).seq) // the task can come back with it
		id := string(entry.ID)
		taskJSON, err := r.db.Get(KeyTask(id))
		if err != nil {
			return
		}
		var t domain.Task
		if err := sonic.Unmarshal(taskJSON, &t); err != nil {
			return
		}
		if until, leased := storedLeaseEnd(&t); leased {
			r.leases.recover(&t, until)
		}
	}, domain.QueueStateInProgress)
}

// dropRetiredLease drops the lease of t again if t is gone. Whoever puts a lease
// into the table holds the stripe of the task, but the retirement of a task past its
// absolute deadline does not take it (taskStripes). It can come between the commit
// of a claim and the lease, and finds none to drop. The retirement removes the task
// first and its lease second. So either the task is gone by now, or the retirement
// will find the lease. A task that is there is still t: the ID of a retired one stays
// taken for absoluteReplayWindow.
func (d *DB) dropRetiredLease(t *domain.Task) {
	if t.ExpiresAt == nil {
		return
	}
	// After an error the sweep of the leases does this, as soon as the lease ends.
	if stored, err := d.Has(KeyTask(t.ID)); err == nil && !stored {
		d.Leases.Delete(t.ID)
	}
}

// storedLeaseEnd returns when the lease in the body of t ends, in the seconds
// the lease table counts. The table is a copy of this: whoever ends a lease
// decides from the body. A body without a worker or without a readable end has
// no lease to wait for.
func storedLeaseEnd(t *domain.Task) (int64, bool) {
	if t.LeaseUntil == "" || t.WorkerID == "" {
		return 0, false
	}
	until, err := time.Parse(time.RFC3339, t.LeaseUntil)
	if err != nil {
		return 0, false
	}
	return taskLeaseUnix(until), true
}
