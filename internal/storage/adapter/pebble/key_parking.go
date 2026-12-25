package pebble

import (
	"slices"
	"strings"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/storage/queuekey"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// This file is how the dispatch index of a shard uses the lines of its
// concurrency keys. key_lines.go says what they are for. Every function whose
// name ends in Locked is called with dispatchMu.

const (
	// entriesPerRead bounds the index entries that one read goes through while it
	// has the dispatch lock.
	entriesPerRead = 1024
	// readsPerLook is how many of these reads a claim does before it leaves the
	// rest to the next one.
	readsPerLook = 64
)

// hintKey is what a hint queue knows about the concurrency key of a task.
type hintKey struct {
	name  string // empty for a task without one
	limit int    // the limit the task was created with
}

// keyedHint is the concurrency key of the hint of a task that has the sequence
// seq.
type keyedHint struct {
	hintKey
	seq uint64
}

// keyOfHintLocked returns the concurrency key of a hint in a hint queue. It
// returns false for the hint of a task without one, and of a task that is gone.
func (r *TaskRepository) keyOfHintLocked(h pendingHint) (hintKey, bool) {
	k, keyed := r.hintKeys[h.id]
	return k.hintKey, keyed && k.seq == h.seq
}

// claimedLocked reports whether a claim has just this hint in hand. If the claim
// does not take the task it sends the hint back itself.
func (r *TaskRepository) claimedLocked(h pendingHint) bool {
	f, busy := r.inflight[h.id]
	return busy && f.own == h.seq
}

// linesLocked returns the lines of a bucket whose queueKey is key.
func (r *TaskRepository) linesLocked(b bucketRef, key string) *lineQueue {
	q := r.lines[key]
	if q == nil {
		q = newLineQueue(b, r.hintCap, &r.footprint.parked)
		r.lines[key] = q
	}
	return q
}

// joinLocked puts the hint of a ready task in the line of its key. On a node that
// does not lead there are no lines, and a rebuild finds the entry of the task.
func (r *TaskRepository) joinLocked(b bucketRef, h pendingHint, k hintKey) {
	if !r.indexesLocked() {
		return
	}
	key := b.key()
	q := r.linesLocked(b, key)
	q.join(q.line(k.name), lineHint{pendingHint: h, limit: k.limit}, r.queues[key].len())
}

// sendKeyedLocked is sendHintLocked for a task with a concurrency key. The hint
// goes to the line of its key if there is one: a claim would only put it there.
func (r *TaskRepository) sendKeyedLocked(b bucketRef, h pendingHint, k hintKey) {
	if r.claimedLocked(h) {
		return
	}
	key := b.key()
	if q := r.lines[key]; q != nil && q.lines[k.name] != nil {
		q.join(q.lines[k.name], lineHint{pendingHint: h, limit: k.limit}, r.queues[key].len())
		return
	}
	r.queueHintLocked(b, h, k)
}

// ---------- publish ----------

// publish makes the ready task t claimable, which has the entry with the
// sequence seq at the end of its queue.
func (r *TaskRepository) publish(t *domain.Task, seq uint64) {
	if t.ConcurrencyKey == "" {
		r.publishPending(t.Command, t.TenantID, coretask.NormalizePriority(t.Priority), seq, t.ID)
		return
	}
	defer r.db.NoteQueueActivity(t.Command, t.TenantID) // after the unlock
	r.publishKeyed(t, seq, r.sendKeyedLocked)
}

// rejoin is publish for a task with a concurrency key that takes the place in its
// line that its sequence says. It wakes nobody: the caller does, once it has given
// up the room of the task.
func (r *TaskRepository) rejoin(t *domain.Task, seq uint64) { r.publishKeyed(t, seq, r.joinLocked) }

// republish is publish for a ready task that may have a hint already.
func (r *TaskRepository) republish(t *domain.Task, seq uint64) {
	if t.ConcurrencyKey == "" {
		r.publish(t, seq)
		return
	}
	// At the end of the hint queue it would come behind later tasks of its key.
	r.rejoin(t, seq)
	r.db.NoteQueueActivity(t.Command, t.TenantID)
}

func (r *TaskRepository) publishKeyed(t *domain.Task, seq uint64, send func(bucketRef, pendingHint, hintKey)) {
	b := bucketRef{cmd: t.Command, tenantID: t.TenantID, prio: coretask.NormalizePriority(t.Priority)}
	// The names can be pieces of a decoded task, which the hint would hold in
	// memory with its payload.
	h := pendingHint{seq: seq, id: strings.Clone(t.ID)}
	k := hintKey{name: strings.Clone(t.ConcurrencyKey), limit: t.ConcurrencyLimit}
	r.dispatchMu.Lock()
	defer r.dispatchMu.Unlock()
	defer r.noteFootprintLocked()
	if r.indexesLocked() {
		send(b, h, k)
	}
}

// forgetParked removes the hints of ready tasks that are gone from the lines of
// their keys. A claim would drop such a hint when it meets it, but that can take
// as long as the tasks of the key that are in progress, and the statistics would
// count the task until then.
//
// A hint that is still in its hint queue stays there, as that of any task that is
// gone, but nothing leads from it to the line any more.
func (r *TaskRepository) forgetParked(gone ...*domain.Task) {
	r.dispatchMu.Lock()
	defer r.dispatchMu.Unlock()
	defer r.noteFootprintLocked()
	for _, t := range gone {
		delete(r.hintKeys, t.ID)
		q := r.lines[queueKey(t.Command, t.TenantID, coretask.NormalizePriority(t.Priority))]
		if q == nil || q.lines[t.ConcurrencyKey] == nil {
			continue
		}
		q.forget(q.lines[t.ConcurrencyKey], t.ID)
		r.tidyLocked(q)
	}
}

// parkedIn returns how many tasks of a queue wait in lines.
func (r *TaskRepository) parkedIn(queue queueRef) int {
	r.dispatchMu.Lock()
	defer r.dispatchMu.Unlock()
	return r.sumLinesLocked(queue, func(q *lineQueue) int { return q.parked })
}

// crowded reports whether so many lines of a queue have a turn that its delayed
// tasks stay where they are. On an ordered queue each of them can open a line,
// and a line holds a hint whatever the bound of ADR 0015 says. The claims make
// room: a line loses its turn when they take its task or find its key full.
func (r *TaskRepository) crowded(queue queueRef) bool {
	r.dispatchMu.Lock()
	defer r.dispatchMu.Unlock()
	return r.sumLinesLocked(queue, func(q *lineQueue) int { return len(q.turns) }) >= max(1, r.hintCap/2)
}

func (r *TaskRepository) sumLinesLocked(queue queueRef, count func(*lineQueue) int) int {
	if len(r.lines) == 0 {
		return 0
	}
	sum := 0
	for prio := coretask.MinPriority; prio <= coretask.MaxPriority; prio++ {
		if q := r.lines[queueKey(queue.cmd, queue.tenant, prio)]; q != nil {
			sum += count(q)
		}
	}
	return sum
}

// tidyLocked forgets a lineQueue without lines.
func (r *TaskRepository) tidyLocked(q *lineQueue) {
	if len(q.lines) == 0 {
		delete(r.lines, q.bucket.key())
	}
}

// dropLinesLocked forgets all lines.
func (r *TaskRepository) dropLinesLocked() {
	for _, q := range r.lines {
		q.close()
	}
	clear(r.lines)
}

// ---------- claims ----------

// look is a claim at one priority of a queue.
type look struct {
	bucketRef
	key  string // the queueKey of the bucket
	view *queueView
	// remaining is how many more hints the claim may inspect, and nil without a
	// bound.
	remaining *int
}

// lookStep says how a look goes on after one step.
type lookStep int

const (
	lookOn    lookStep = iota // there is more to look at
	lookPause                 // the same, and others get the dispatch lock first
	lookTook                  // the claim has a task
	lookOver                  // there is nothing for the claim
)

// spend counts a hint that the claim inspects.
func (l *look) spend() lookStep {
	if l.remaining == nil {
		return lookOn
	}
	if *l.remaining--; *l.remaining == 0 {
		return lookPause
	}
	return lookOn
}

// lookOnce takes a task, or gets as far as one hold of the dispatch lock allows.
func (r *TaskRepository) lookOnce(l *look) (takenHint, lookStep) {
	r.dispatchMu.Lock()
	defer r.dispatchMu.Unlock()
	if r.db.queuePause(l.cmd, l.tenantID).Paused {
		// Paused since the claim asked readyPriorities. Under this lock
		// AwaitClaims either sees the task a claim takes, or the claim sees
		// the pause.
		return takenHint{}, lookOver
	}
	defer r.noteFootprintLocked()
	r.offerPostedLocked()
	for range entriesPerRead {
		if h, step := r.stepLocked(l); step != lookOn {
			return h, step
		}
	}
	return takenHint{}, lookPause
}

// stepLocked looks at the task that goes next: the first of the line whose turn
// it is or the first of the hint queue, whichever is older.
func (r *TaskRepository) stepLocked(l *look) (takenHint, lookStep) {
	head, stored, waits := r.firstLocked(l.key)
	if q := r.lines[l.key]; q != nil {
		q.follow(l.view.lim.keys)
		if line := q.next(); line != nil && (!waits || line.at() < head) {
			return r.lineStepLocked(l, q, line)
		}
	}
	switch {
	case !waits:
		return takenHint{}, lookOver
	case stored:
		return takenHint{}, r.afterRead(l, r.refillLocked(l.key))
	default:
		return r.headStepLocked(l)
	}
}

// firstLocked returns the sequence of the first hint of a hint queue. For an
// empty one that overflowed it is the lowest one that can come from storage.
func (r *TaskRepository) firstLocked(key string) (seq uint64, stored, waits bool) {
	if q := r.queues[key]; q != nil {
		return q.items[q.head].seq, false, true
	}
	o, over := r.overflow[key]
	return o.from, true, over
}

// lineStepLocked handles the line whose turn it is.
func (r *TaskRepository) lineStepLocked(l *look, q *lineQueue, line *keyLine) (takenHint, lookStep) {
	if line.hints.len() == 0 {
		return takenHint{}, r.afterRead(l, r.readLinesLocked(q, line.left))
	}
	h := line.hints.all()[0]
	if f, busy := r.inflight[h.id]; busy {
		if !slices.Contains(f.waits, line) {
			f.waits = append(f.waits, line)
			r.inflight[h.id] = f
		}
		q.withdraw(line)
		return takenHint{}, lookOn
	}
	room := r.leases.enterKey(line, q.policy.limitOf(h.limit), q.policy.ordered)
	if room == nil {
		q.withdraw(line)
		return takenHint{}, lookOn
	}
	place, refused := r.leases.inFlight.take(l.cmd, l.view.lim)
	if refused != notRefused {
		r.leases.cancelEntry(room)
		l.view.turnAway(l.cmd, refused)
		return takenHint{}, lookOver
	}
	q.takeFirst(line)
	r.tidyLocked(q)
	r.inflight[h.id] = flight{own: h.seq, key: hintKey{name: line.ref.name, limit: h.limit}}
	l.spend()
	return takenHint{pendingHint: h.pendingHint, place: place, room: room}, lookTook
}

// headStepLocked handles the first hint of a hint queue. One of a task with a
// concurrency key goes to its line, which costs the claim no inspection.
func (r *TaskRepository) headStepLocked(l *look) (takenHint, lookStep) {
	hints := r.queues[l.key]
	h := hints.items[hints.head]
	if k, keyed := r.keyOfHintLocked(h); keyed {
		r.dropNextHintLocked(l.key)
		r.joinLocked(l.bucketRef, h, k)
		return takenHint{}, lookOn
	}
	if _, busy := r.inflight[h.id]; busy {
		r.dropNextHintLocked(l.key)
		r.keepHintLocked(l.cmd, l.tenantID, l.prio, h.seq, h.id)
		return takenHint{}, l.spend()
	}
	place, refused := r.leases.inFlight.take(l.cmd, l.view.lim)
	if refused != notRefused {
		l.view.turnAway(l.cmd, refused)
		return takenHint{}, lookOver
	}
	r.dropNextHintLocked(l.key)
	r.inflight[h.id] = flight{own: h.seq}
	l.spend()
	return takenHint{pendingHint: h, place: place}, lookTook
}

// afterRead lets others have the dispatch lock after a read from storage, and
// ends the look after readsPerLook of them. The marks have moved, so a claim that
// is woken goes on from there. A read that failed is tried again by the next
// claim.
func (r *TaskRepository) afterRead(l *look, err error) lookStep {
	if err != nil {
		return lookOver
	}
	if l.view.reads++; l.view.reads < readsPerLook {
		return lookPause
	}
	l.view.ready = 0
	r.db.NoteQueueActivity(l.cmd, l.tenantID)
	return lookOver
}

// offerPostedLocked gives a turn to the lines in whose keys room was given up.
func (r *TaskRepository) offerPostedLocked() {
	for _, line := range r.leases.takePosted() {
		line.queue.offer(line)
	}
}

// ---------- reads ----------

// refillLocked queues the oldest ready tasks of an overflowed hint queue that is
// empty. The queue leaves the overflow set when the read reaches the end of its
// entries.
func (r *TaskRepository) refillLocked(key string) error {
	o := r.overflow[key]
	next, err := r.db.readReady(o.bucketRef, o.from, 0, func(entry queuekey.Entry, value []byte) bool {
		h := pendingHint{seq: entry.Order, id: string(entry.ID)}
		return r.claimedLocked(h) || r.refillWithLocked(key, o.bucketRef, h, readNote(value))
	})
	switch {
	case err != nil:
		return err
	case next == 0:
		delete(r.overflow, key)
	default:
		o.from = next
		r.overflow[key] = o
	}
	return nil
}

// refillWithLocked takes the hint of a ready task that a refill has read, and
// reports whether there is room for more.
//
// A task without a concurrency key that somebody has in hand gets its hint when
// it is free again, because no later read comes by here.
func (r *TaskRepository) refillWithLocked(key string, b bucketRef, h pendingHint, note entryNote) bool {
	if q := r.lines[key]; note.key != "" && q != nil && q.lines[note.key] != nil {
		q.join(q.lines[note.key], lineHint{pendingHint: h, limit: note.limit}, r.queues[key].len())
		return true
	}
	if _, busy := r.inflight[h.id]; busy && note.key == "" {
		r.keepHintLocked(b.cmd, b.tenantID, b.prio, h.seq, h.id)
		return true
	}
	_, queued := r.queued[h]
	return queued || r.pushHintLocked(key, h, hintKey{name: note.key, limit: note.limit})
}

// readLinesLocked reads the entries from the sequence from on, which is the mark
// of a line without hints, and gives the lines what they lack. What has a hint in
// the hint queue gets into its line from there.
//
// The read stops before the entries that the hint queue has yet to read, and
// leaves them to it. It must not do that while the queue has a hint that comes
// after them: a claim that takes that hint would think that all before it have
// had their turn. This happens when a claim cannot commit and its hint does not
// fit any more, so that the queue goes back to it.
func (r *TaskRepository) readLinesLocked(q *lineQueue, from uint64) error {
	key := q.bucket.key()
	hints, end := r.queues[key], r.overflow[key].from
	if hints != nil && hints.latest >= end {
		end = 0
	}
	q.beginRead(from)
	next, err := r.db.readReady(q.bucket, from, end, func(entry queuekey.Entry, value []byte) bool {
		h, note := pendingHint{seq: entry.Order, id: string(entry.ID)}, readNote(value)
		if _, waits := r.queued[h]; waits || r.claimedLocked(h) {
			return true
		}
		return q.feed(note.key, lineHint{pendingHint: h, limit: note.limit}, hints.len())
	})
	if err != nil {
		next = from // the marks stay where they are
	}
	q.endRead(next)
	r.tidyLocked(q)
	return err
}
