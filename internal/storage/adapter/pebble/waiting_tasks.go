package pebble

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/storage/queuekey"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// WaitingCount is how many tasks of one queue wait for a worker, and how many
// dead letters for an administrator.
type WaitingCount struct {
	// Ready tasks can be claimed now.
	Ready int64
	// Delayed tasks can be claimed later: they were created with a delay, or
	// they wait for the next delivery after a failed one.
	Delayed int64
	// DeadLetters are the failed tasks that somebody can still put back.
	DeadLetters int64
}

// Total is how many tasks wait for a worker, now or later.
func (c WaitingCount) Total() int64 { return c.Ready + c.Delayed }

// add changes the number of the tasks in state by n.
func (c *WaitingCount) add(state domain.QueueState, n int64) {
	switch state {
	case domain.QueueStateReady:
		c.Ready += n
	case domain.QueueStateDelayed:
		c.Delayed += n
	case domain.QueueStateDLQ:
		c.DeadLetters += n
	default:
	}
}

// waits reports whether a WaitingCount has the tasks in state.
func waits(state domain.QueueState) bool {
	return state == domain.QueueStateReady || state == domain.QueueStateDelayed || state == domain.QueueStateDLQ
}

// addTimes adds the numbers of n, each of them times factor.
func (c *WaitingCount) addTimes(factor int64, n WaitingCount) {
	c.Ready += factor * n.Ready
	c.Delayed += factor * n.Delayed
	c.DeadLetters += factor * n.DeadLetters
}

// shown is the numbers without the moment in which they are below zero
// (queueCount).
func (c WaitingCount) shown() WaitingCount {
	return WaitingCount{Ready: max(c.Ready, 0), Delayed: max(c.Delayed, 0), DeadLetters: max(c.DeadLetters, 0)}
}

// WaitingTasks counts the waiting tasks of every queue and its dead letters, a
// queue being one (command, tenant). The shards of a node share one count, because
// the tasks of a queue are spread over all of them.
//
// The numbers follow the queue index. Every commit that adds or removes the
// entry of such a task changes them, whatever it is for (DB.commitCounted),
// so nobody else has to keep them right, and they are exact once the commit has
// returned. They are held in memory only. The scan that builds the dispatch
// index, when a store opens and when this node becomes the leader of a shard,
// counts the entries again.
//
// A node counts the shards it leads and leaves out the others.
//
// The count is also where limits.maxQueuedPerQueue is applied: a create takes a
// place in its queue before it writes (takePlace).
type WaitingTasks struct {
	declared limits.Limits
	shards   []*shardCount

	mu     sync.Mutex
	queues map[queueRef]*queueCount // only queues with something in them
}

// queueCount holds the numbers of one queue. While commits are on their way they
// can be off for a moment, below zero even: a worker may claim a task before the
// create of it has returned.
type queueCount struct {
	ref     queueRef
	all     WaitingCount
	byShard []WaitingCount
	// places are taken by creates that have not committed yet.
	places int64
}

// NewWaitingTasks returns an empty count that applies the quota of declared.
// DB.CountWaitingIn adds the shards.
func NewWaitingTasks(declared limits.Limits) *WaitingTasks {
	return &WaitingTasks{declared: declared, queues: map[queueRef]*queueCount{}}
}

// Of returns the numbers of one queue.
func (w *WaitingTasks) Of(cmd domain.Command, tenantID string) WaitingCount {
	w.mu.Lock()
	defer w.mu.Unlock()
	if q := w.queues[refOf(cmd, tenantID)]; q != nil {
		return q.all.shown()
	}
	return WaitingCount{}
}

// queueLocked returns the numbers of ref, to change them. The caller holds mu,
// and calls tidyLocked when it is done.
func (w *WaitingTasks) queueLocked(ref queueRef) *queueCount {
	q := w.queues[ref]
	if q == nil {
		q = &queueCount{ref: ref, byShard: make([]WaitingCount, len(w.shards))}
		w.queues[ref] = q
	}
	return q
}

// tidyLocked forgets q if nothing is left in it. The caller holds mu.
func (w *WaitingTasks) tidyLocked(q *queueCount) {
	if q.all != (WaitingCount{}) || q.places != 0 {
		return
	}
	for _, n := range q.byShard {
		if n != (WaitingCount{}) {
			return
		}
	}
	delete(w.queues, q.ref)
}

// place is a place in a queue that a create has taken for its task. It becomes
// the task when the commit is counted, in one step, so whoever looks at the
// queue sees one or the other. A nil place is that of a create without a quota.
// It belongs to one goroutine.
type place struct {
	tasks *WaitingTasks
	queue *queueCount
	left  bool
}

// takePlace takes a place for one new task in a queue, or refuses the task when
// the queue is full. The caller gives the place back if it does not come to a
// commit. Only a new task needs one: a task that is on the server goes back to
// its queue however full that is.
func (w *WaitingTasks) takePlace(ctx context.Context, cmd domain.Command, tenantID string) (*place, error) {
	if w.declared.MaxQueuedPerQueue <= 0 {
		return nil, nil
	}
	if err := w.countLed(ctx); err != nil {
		return nil, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.takePlaceLocked(refOf(cmd, tenantID))
}

// takePlaces is takePlace for tasks that belong together and are created by one or
// more commits. It returns the places of each commit, in the order of commits. If
// one of the queues is full, none of the tasks gets a place, and the error says
// which queue it is.
func (w *WaitingTasks) takePlaces(ctx context.Context, commits [][]domain.Command, tenantID string) ([][]*place, error) {
	places := make([][]*place, len(commits))
	for i, commands := range commits {
		places[i] = make([]*place, len(commands))
	}
	if w.declared.MaxQueuedPerQueue <= 0 {
		return places, nil
	}
	if err := w.countLed(ctx); err != nil {
		return nil, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for i, commands := range commits {
		for j, cmd := range commands {
			p, err := w.takePlaceLocked(refOf(cmd, tenantID))
			if err != nil {
				for _, taken := range slices.Concat(places...) {
					taken.leaveLocked()
				}
				return nil, domain.ErrQueueFull.Withf("%s: %s", cmd, domain.AsError(err).Message)
			}
			places[i][j] = p
		}
	}
	return places, nil
}

// countLed makes sure that the shards which this node leads are counted.
func (w *WaitingTasks) countLed(ctx context.Context) error {
	for _, s := range w.shards {
		if err := s.countIfLed(ctx); err != nil {
			return err
		}
	}
	return nil
}

// takePlaceLocked is takePlace for a caller that holds mu.
func (w *WaitingTasks) takePlaceLocked(ref queueRef) (*place, error) {
	q := w.queueLocked(ref)
	if err := countRefusal(quotaTasks, w.declared.Task(q.all.Total()+q.places)); err != nil {
		w.tidyLocked(q)
		return nil, err
	}
	q.places++
	return &place{tasks: w, queue: q}, nil
}

// giveBack gives up the place, unless it has become a task.
func (p *place) giveBack() {
	if p == nil || p.left {
		return
	}
	p.tasks.mu.Lock()
	defer p.tasks.mu.Unlock()
	p.leaveLocked()
}

// leaveLocked frees the place. The caller holds the mu of the count.
func (p *place) leaveLocked() {
	if p == nil || p.left {
		return
	}
	p.left = true
	p.queue.places--
	p.tasks.tidyLocked(p.queue)
}

// shardCount is the part of one store in a WaitingTasks.
type shardCount struct {
	tasks *WaitingTasks
	index int
	db    *DB
	// lead makes this node ready to act as the leader of the shard, which
	// counts it: TaskRepository.ensureLeaderDispatch.
	lead func(ctx context.Context) error
	// leadership is the epoch the shard was counted in, plus one; zero while it
	// is not counted. A standalone store has no use for it.
	leadership atomic.Uint64

	// commits is held for reading from before a commit that changes the queue
	// index until the numbers have followed it, and for writing while the index
	// is counted. So a scan meets such a commit as a whole or not at all, also one
	// that began before there were numbers. It is taken inside
	// TaskRepository.dispatchMu, a stripe and DB.absoluteMu, and whoever holds it
	// takes none of them.
	//
	// A scan can wait here for as long as Raft takes for a commit. It has
	// dispatchMu then, and for a create the stripe of a create key, but no stripe
	// of a task; the barrier is behind it. The commit needs nothing of that to end.
	// Its goroutine waits for the apply loop of Raft, or for commitLoop, which
	// write to Pebble without a method of DB, and before that at most for entries
	// that other commits hold, and those have this lock already.
	//
	// Only commitCounted takes it for reading, and nothing between begin and end
	// commits again. So no goroutine has it twice, which a waiting scan would turn
	// into a deadlock.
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
func (d *DB) CountWaitingIn(w *WaitingTasks) {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := &shardCount{tasks: w, index: len(w.shards), db: d, held: map[string]struct{}{}}
	s.freed = sync.NewCond(&s.heldMu)
	w.shards = append(w.shards, s)
	for _, q := range w.queues {
		q.byShard = append(q.byShard, WaitingCount{})
	}
	d.waiting = s
}

// countIfLed makes sure that the shard is counted if this node leads it. After a
// change of leadership the first operation on a shard counts it, and a create on
// another shard may come before that one.
func (s *shardCount) countIfLed(ctx context.Context) error {
	if s.db.repl == nil || !s.db.repl.IsLeader() || s.leadership.Load() == s.db.leadershipEpoch()+1 {
		return nil
	}
	if err := s.lead(ctx); err != nil && !isNotLeader(err) {
		return err
	}
	return nil
}

// current returns the leadership in which this shard was counted, as leadership has
// it, and zero when that one is over. A standalone store has only one.
func (s *shardCount) current() uint64 {
	if s.db.repl == nil {
		return 1
	}
	leadership := s.db.leadershipEpoch() + 1
	if !s.db.repl.IsLeader() || s.leadership.Load() != leadership {
		return 0
	}
	return leadership
}

// queues returns the numbers of every queue in this shard alone.
func (s *shardCount) queues() map[queueRef]WaitingCount {
	s.tasks.mu.Lock()
	defer s.tasks.mu.Unlock()
	queues := make(map[queueRef]WaitingCount)
	for ref, q := range s.tasks.queues {
		if n := q.byShard[s.index].shown(); n != (WaitingCount{}) {
			queues[ref] = n
		}
	}
	return queues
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
// count with the entry of every waiting task and of every dead letter. If it
// fails, the shard is not counted.
func (s *shardCount) recount(scan func(count func(entry queuekey.Entry)) error) error {
	s.commits.Lock()
	defer s.commits.Unlock()
	found := map[queueRef]*WaitingCount{}
	err := scan(func(entry queuekey.Entry) {
		cmd, tenant := namesOf(entry)
		n := found[queueRef{cmd: domain.Command(cmd), tenant: string(tenant)}]
		if n == nil {
			n = &WaitingCount{}
			found[queueRef{cmd: domain.Command(cmd), tenant: string(tenant)}] = n
			s.db.learnSpelling(entry)
		}
		n.add(entry.State, 1)
	})
	s.tasks.mu.Lock()
	defer s.tasks.mu.Unlock()
	s.dropLocked()
	if err != nil {
		return err
	}
	for ref, n := range found {
		q := s.tasks.queueLocked(ref)
		q.byShard[s.index] = *n
		q.all.addTimes(1, *n)
	}
	s.counted = true
	return nil
}

// forget takes out the numbers of this shard, because this node does not lead
// it. Commits do not change them again before the next recount.
func (s *shardCount) forget() {
	s.commits.Lock()
	defer s.commits.Unlock()
	s.tasks.mu.Lock()
	defer s.tasks.mu.Unlock()
	s.dropLocked()
}

// dropLocked is forget for a caller that holds commits for writing and the mu of
// the count.
func (s *shardCount) dropLocked() {
	s.counted = false
	s.leadership.Store(0)
	for _, q := range s.tasks.queues {
		n := &q.byShard[s.index]
		q.all.addTimes(-1, *n)
		*n = WaitingCount{}
		s.tasks.tidyLocked(q)
	}
}

// entryChange is what a batch does to the entry of one waiting task or dead
// letter. The slices point into the batch.
type entryChange struct {
	key         []byte
	cmd, tenant []byte
	state       domain.QueueState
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

// waitingEntries returns what b does to the entries of waiting tasks and dead
// letters, in the order of the batch.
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
// that of a waiting task or a dead letter.
func (d *DB) changeOf(key []byte) (entryChange, bool) {
	entry, ok := queuekey.Read(key)
	if !ok || !waits(entry.State) {
		return entryChange{}, false
	}
	cmd, tenant := namesOf(entry)
	return entryChange{key: key, cmd: cmd, tenant: tenant, state: entry.State}, true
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
// a commit that touches no entry of a waiting task or a dead letter.
type countedCommit struct {
	shard   *shardCount
	changes []entryChange
	held    []entryChange
	places  []*place // of the tasks that the commit creates
}

// begin finds out what the commit of b will do to the numbers. The caller calls
// end when the commit is done. places are those of the tasks that b creates, if
// there is a quota.
//
// An entry counts by whether it is in the index before the commit and after it.
// So begin looks each one up, and holds it until end, because the stripe of a
// task does not keep every other commit away from its entries: the retirement
// of tasks past their absolute deadline has a lock of its own.
//
// known says that there is no need to look: every entry b adds is new, every
// entry it removes is there, and nobody else can change them before this commit.
// A claim knows that, and so does the create of a task that is ready at once.
// They decide the throughput of a queue, and looking would cost each of them a
// read.
func (s *shardCount) begin(b *pebbledb.Batch, known bool, places []*place) (*countedCommit, error) {
	changes, err := s.db.waitingEntries(b)
	if err != nil || len(changes) == 0 {
		return nil, err
	}
	s.commits.RLock()
	if !s.counted {
		// There are no numbers to change yet. The scan that makes them can begin
		// before this commit is done, and has to wait for it all the same.
		return &countedCommit{shard: s}, nil
	}
	c := &countedCommit{shard: s, changes: changes, places: places}
	if known {
		return c, nil
	}
	c.held = lastOfEach(changes)
	s.hold(c.held)
	c.changes = make([]entryChange, 0, len(c.held))
	for _, change := range c.held {
		there, err := s.db.Has(change.key)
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
		c.follow()
	}
	c.shard.release(c.held)
	c.shard.commits.RUnlock()
}

func (c *countedCommit) follow() {
	w := c.shard.tasks
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, change := range c.changes {
		// Written like this, the lookup does not allocate.
		q := w.queues[queueRef{cmd: domain.Command(change.cmd), tenant: string(change.tenant)}]
		if q == nil {
			q = w.queueLocked(queueRef{cmd: domain.Command(change.cmd), tenant: string(change.tenant)})
		}
		n := int64(1)
		if !change.added {
			n = -1
		}
		q.all.add(change.state, n)
		q.byShard[c.shard.index].add(change.state, n)
		w.tidyLocked(q)
	}
	for _, p := range c.places {
		p.leaveLocked()
	}
}

// hold waits until no other commit on its way changes one of the entries, and
// makes the next one that does wait for release. It takes all of them at once
// and never waits with some in hand.
func (s *shardCount) hold(changes []entryChange) {
	s.heldMu.Lock()
	defer s.heldMu.Unlock()
	for s.anyHeldLocked(changes) {
		s.db.stripes.noteWait()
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
