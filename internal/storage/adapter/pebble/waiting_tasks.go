package pebble

import (
	"bytes"
	"errors"
	"sync"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/storage/queuekey"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// WaitingCount is how many tasks of one queue wait for a worker.
type WaitingCount struct {
	// Ready tasks can be claimed now.
	Ready int64
	// Delayed tasks can be claimed later: they were created with a delay, or
	// they wait for the next delivery after a failed one.
	Delayed int64
}

// Total is Ready and Delayed together.
func (c WaitingCount) Total() int64 { return c.Ready + c.Delayed }

func (c *WaitingCount) add(delayed bool, n int64) {
	if delayed {
		c.Delayed += n
	} else {
		c.Ready += n
	}
}

// WaitingQueue is a queue with waiting tasks. Its command is in lower case, as
// the queue index spells it.
type WaitingQueue struct {
	Command  domain.Command
	TenantID string
	WaitingCount
}

// WaitingTasks counts the waiting tasks of every queue, a queue being one
// (command, tenant). The shards of a node share one count, because the tasks of
// a queue are spread over all of them.
//
// The numbers follow the queue index. Every commit that adds or removes the
// entry of a waiting task changes them, whatever it is for (DB.commitCounted),
// so nobody else has to keep them right, and they are exact once the commit has
// returned. They are held in memory only. The scan that builds the dispatch
// index, when a store opens and when this node becomes the leader of a shard,
// counts the entries again.
//
// A node counts the shards it leads and leaves out the others.
type WaitingTasks struct {
	mu     sync.Mutex
	shards int
	queues map[queueRef]*queueCount // only queues with something in them
}

// queueCount holds the numbers of one queue. While commits are on their way they
// can be off for a moment, below zero even: a worker may claim a task before the
// create of it has returned.
type queueCount struct {
	ref     queueRef
	all     WaitingCount
	byShard []WaitingCount
}

// NewWaitingTasks returns an empty count. DB.CountWaitingIn adds the shards.
func NewWaitingTasks() *WaitingTasks {
	return &WaitingTasks{queues: map[queueRef]*queueCount{}}
}

// Of returns the numbers of one queue.
func (w *WaitingTasks) Of(cmd domain.Command, tenantID string) WaitingCount {
	w.mu.Lock()
	defer w.mu.Unlock()
	if q := w.queues[refOf(cmd, tenantID)]; q != nil {
		return q.shown()
	}
	return WaitingCount{}
}

// Queues returns every queue that has waiting tasks, in no order.
func (w *WaitingTasks) Queues() []WaitingQueue {
	w.mu.Lock()
	defer w.mu.Unlock()
	queues := make([]WaitingQueue, 0, len(w.queues))
	for ref, q := range w.queues {
		n := q.shown()
		if n == (WaitingCount{}) {
			continue
		}
		tenantID := ref.tenant
		if tenantID == emptyTenant {
			tenantID = ""
		}
		queues = append(queues, WaitingQueue{Command: ref.cmd, TenantID: tenantID, WaitingCount: n})
	}
	return queues
}

// shown is the numbers without the moment in which they are below zero.
func (q *queueCount) shown() WaitingCount {
	return WaitingCount{Ready: max(q.all.Ready, 0), Delayed: max(q.all.Delayed, 0)}
}

// queueLocked returns the numbers of ref, to change them. The caller holds mu,
// and calls tidyLocked when it is done.
func (w *WaitingTasks) queueLocked(ref queueRef) *queueCount {
	q := w.queues[ref]
	if q == nil {
		q = &queueCount{ref: ref, byShard: make([]WaitingCount, w.shards)}
		w.queues[ref] = q
	}
	return q
}

// tidyLocked forgets q if nothing is left in it. The caller holds mu.
func (w *WaitingTasks) tidyLocked(q *queueCount) {
	if q.all != (WaitingCount{}) {
		return
	}
	for _, n := range q.byShard {
		if n != (WaitingCount{}) {
			return
		}
	}
	delete(w.queues, q.ref)
}

// shardCount is the part of one store in a WaitingTasks.
type shardCount struct {
	tasks *WaitingTasks
	index int

	// commits is held for reading from before a commit that changes the queue
	// index until the numbers have followed it, and for writing while the index
	// is counted. So a scan meets such a commit as a whole or not at all. It is
	// taken inside TaskRepository.dispatchMu, a stripe and DB.absoluteMu, and
	// whoever holds it takes none of them.
	commits sync.RWMutex
	// counted says that the numbers of this shard are in tasks. Guarded by
	// commits.
	counted bool

	// held are the entries that a commit on its way changes (hold).
	heldMu sync.Mutex
	freed  *sync.Cond
	held   map[string]struct{}
}

// CountWaitingIn makes d one of the shards that w counts. A store that is not
// told has a count of its own. It must run before a repository uses d.
func (d *DB) CountWaitingIn(w *WaitingTasks) { d.waiting = w.newShard() }

func (w *WaitingTasks) newShard() *shardCount {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := &shardCount{tasks: w, index: w.shards, held: map[string]struct{}{}}
	s.freed = sync.NewCond(&s.heldMu)
	w.shards++
	for _, q := range w.queues {
		q.byShard = append(q.byShard, WaitingCount{})
	}
	return s
}

// of returns the numbers of a queue in this shard alone.
func (s *shardCount) of(cmd domain.Command, tenantID string) WaitingCount {
	s.tasks.mu.Lock()
	defer s.tasks.mu.Unlock()
	if q := s.tasks.queues[refOf(cmd, tenantID)]; q != nil {
		return q.byShard[s.index]
	}
	return WaitingCount{}
}

// recount replaces the numbers of this shard by what scan finds. scan calls
// count with the entry of every waiting task. If it fails, the shard is not
// counted.
func (s *shardCount) recount(scan func(count func(entry queuekey.Entry)) error) error {
	s.commits.Lock()
	defer s.commits.Unlock()
	s.dropLocked()
	found := map[queueRef]*WaitingCount{}
	err := scan(func(entry queuekey.Entry) {
		cmd, tenant := namesOf(entry)
		n := found[queueRef{cmd: domain.Command(cmd), tenant: string(tenant)}]
		if n == nil {
			n = &WaitingCount{}
			found[queueRef{cmd: domain.Command(cmd), tenant: string(tenant)}] = n
		}
		n.add(entry.State == domain.QueueStateDelayed, 1)
	})
	if err != nil {
		return err
	}
	s.tasks.mu.Lock()
	defer s.tasks.mu.Unlock()
	for ref, n := range found {
		q := s.tasks.queueLocked(ref)
		q.byShard[s.index] = *n
		q.all.Ready += n.Ready
		q.all.Delayed += n.Delayed
	}
	s.counted = true
	return nil
}

// forget takes out the numbers of this shard, because this node does not lead
// it. Commits do not change them again before the next recount.
func (s *shardCount) forget() {
	s.commits.Lock()
	defer s.commits.Unlock()
	s.dropLocked()
}

// dropLocked is forget for a caller that holds commits for writing.
func (s *shardCount) dropLocked() {
	s.counted = false
	s.tasks.mu.Lock()
	defer s.tasks.mu.Unlock()
	for _, q := range s.tasks.queues {
		n := &q.byShard[s.index]
		q.all.Ready -= n.Ready
		q.all.Delayed -= n.Delayed
		*n = WaitingCount{}
		s.tasks.tidyLocked(q)
	}
}

// entryChange is what a batch does to the entry of one waiting task. The slices
// point into the batch.
type entryChange struct {
	key         []byte
	cmd, tenant []byte
	delayed     bool
	added       bool // removed otherwise
}

var noTenantName = []byte(emptyTenant)

// namesOf returns the command and the tenant of an entry as a queueRef has them.
func namesOf(entry queuekey.Entry) (cmd, tenant []byte) {
	if len(entry.Tenant) == 0 {
		return entry.Command, noTenantName
	}
	return entry.Command, entry.Tenant
}

// errUncountable refuses a write to the queue index whose effect on the numbers
// cannot be told from the batch, a range deletion for example.
var errUncountable = errors.New("pebble: the queue index is written one entry at a time, by Set and Delete")

var (
	queueKeysStart = []byte(pQueue)
	queueKeysEnd   = prefixUpper(queueKeysStart)
)

// waitingEntries returns what b does to the entries of waiting tasks, in the
// order of the batch.
func (d *DB) waitingEntries(b *pebbledb.Batch) ([]entryChange, error) {
	var changes []entryChange
	reader := b.Reader()
	for {
		kind, key, value, ok, err := reader.Next()
		if err != nil || !ok {
			return changes, err
		}
		if !touchesQueues(kind, key, value) {
			continue
		}
		if kind != pebbledb.InternalKeyKindSet && kind != pebbledb.InternalKeyKindDelete {
			return nil, errUncountable
		}
		if change, ok := d.changeOf(key); ok {
			change.added = kind == pebbledb.InternalKeyKindSet
			changes = append(changes, change)
		}
	}
}

// touchesQueues reports whether an operation of a batch writes to the queue
// index. A range deletion goes from key to value.
func touchesQueues(kind pebbledb.InternalKeyKind, key, value []byte) bool {
	if kind == pebbledb.InternalKeyKindRangeDelete {
		return bytes.Compare(key, queueKeysEnd) < 0 && bytes.Compare(value, queueKeysStart) > 0
	}
	return bytes.HasPrefix(key, queueKeysStart)
}

// changeOf names the queue of the entry at key. It is false unless the entry is
// that of a waiting task.
func (d *DB) changeOf(key []byte) (entryChange, bool) {
	entry, ok := d.entryOf(key)
	if !ok || (entry.State != domain.QueueStateReady && entry.State != domain.QueueStateDelayed) {
		return entryChange{}, false
	}
	cmd, tenant := namesOf(entry)
	return entryChange{key: key, cmd: cmd, tenant: tenant, delayed: entry.State == domain.QueueStateDelayed}, true
}

// lastOfEach returns the last change of every entry, which is the one that
// decides.
func lastOfEach(changes []entryChange) []entryChange {
	last := make(map[string]int, len(changes))
	for i, c := range changes {
		last[string(c.key)] = i
	}
	kept := changes[:0]
	for i, c := range changes {
		if last[string(c.key)] == i {
			kept = append(kept, c)
		}
	}
	return kept
}

// countedCommit is a commit on its way and what it does to the numbers. nil is
// a commit that does nothing to them.
type countedCommit struct {
	shard   *shardCount
	changes []entryChange
	held    []entryChange
}

// begin finds out what the commit of b will do to the numbers. The caller calls
// end when the commit is done.
//
// An entry counts by whether it is in the index before the commit and after it.
// So begin looks each one up, and holds it until end, because the stripe of a
// task does not keep every other commit away from its entries: the retirement
// of tasks past their absolute deadline has a lock of its own.
//
// known says that there is no need to look: every entry b adds is new, every
// entry it removes is there, and nobody else can change them before this commit.
// A create and a claim know that. They decide the throughput of a queue, and
// looking would cost each of them a read.
func (s *shardCount) begin(d *DB, b *pebbledb.Batch, known bool) (*countedCommit, error) {
	changes, err := d.waitingEntries(b)
	if err != nil || len(changes) == 0 {
		return nil, err
	}
	s.commits.RLock()
	if !s.counted {
		s.commits.RUnlock()
		return nil, nil
	}
	c := &countedCommit{shard: s, changes: changes}
	if known {
		return c, nil
	}
	c.held = lastOfEach(changes)
	s.hold(d, c.held)
	c.changes = make([]entryChange, 0, len(c.held))
	for _, change := range c.held {
		there, err := d.Has(change.key)
		if err != nil {
			c.end(false)
			return nil, err
		}
		if there != change.added {
			c.changes = append(c.changes, change)
		}
	}
	return c, nil
}

// end lets the numbers follow the commit, if it was made.
func (c *countedCommit) end(committed bool) {
	if c == nil {
		return
	}
	if committed {
		c.shard.follow(c.changes)
	}
	c.shard.release(c.held)
	c.shard.commits.RUnlock()
}

func (s *shardCount) follow(changes []entryChange) {
	w := s.tasks
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, c := range changes {
		// Written like this, the lookup does not allocate.
		q := w.queues[queueRef{cmd: domain.Command(c.cmd), tenant: string(c.tenant)}]
		if q == nil {
			q = w.queueLocked(queueRef{cmd: domain.Command(c.cmd), tenant: string(c.tenant)})
		}
		n := int64(1)
		if !c.added {
			n = -1
		}
		q.all.add(c.delayed, n)
		q.byShard[s.index].add(c.delayed, n)
		w.tidyLocked(q)
	}
}

// hold waits until no other commit on its way changes one of the entries, and
// makes the next one that does wait for release. It takes all of them at once
// and never waits with some in hand.
func (s *shardCount) hold(d *DB, changes []entryChange) {
	s.heldMu.Lock()
	defer s.heldMu.Unlock()
	for s.anyHeldLocked(changes) {
		d.stripes.noteWait()
		s.freed.Wait()
	}
	for _, c := range changes {
		s.held[string(c.key)] = struct{}{}
	}
}

func (s *shardCount) anyHeldLocked(changes []entryChange) bool {
	for _, c := range changes {
		if _, held := s.held[string(c.key)]; held {
			return true
		}
	}
	return false
}

func (s *shardCount) release(changes []entryChange) {
	if len(changes) == 0 {
		return
	}
	s.heldMu.Lock()
	defer s.heldMu.Unlock()
	for _, c := range changes {
		delete(s.held, string(c.key))
	}
	s.freed.Broadcast()
}
