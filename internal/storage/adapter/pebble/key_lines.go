package pebble

import (
	"cmp"
	"container/heap"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Concurrency keys (ADR 0021).
//
// Tasks of one queue that carry the same concurrencyKey share a limit: at most
// that many of them are in progress. On a queue whose policy says ordered they
// also run one at a time, in the order of their creation. A sharded store keeps
// all tasks of a key in one shard, so everything here belongs to one shard.
//
// # Room
//
// A task takes room in its key from the moment a claim takes its hint until its
// lease ends (key_rooms.go). A task is measured by its own limit: it may start
// when fewer tasks than that take room. Its limit is 1 on an ordered queue, else
// the one it was created with, else the maxInFlightPerKey of the policy, else 1.
// The policy counts as it is when a claim looks, never as it was at the create.
//
// # Lines
//
// Claims take the hints of a priority in order. The hint of a task with a key
// does not go to a worker from there: the claim that meets it puts it in the line
// of its key. There is a line per key and priority, sorted by sequence, and a
// task never passes another one of its line, whatever its own limit is. A key
// without room therefore costs a claim nothing, however many tasks wait for it,
// and the claims find the tasks of other keys behind them.
//
// A line has a turn while its first task may be able to start. Of all lines with
// a turn and the first hint of the queue, a claim takes the one with the lowest
// sequence. When that is a line whose key has no room, the line loses its turn
// and is registered at the key. Whoever gives up room there gives it back and
// wakes a claim. Claims walk from the highest priority down, so when a key waits
// in several priorities its room goes to the highest one, and there to the
// lowest sequence.
//
// # Order
//
// On an ordered queue a task that comes back (nack, defer, abandon, lost lease)
// keeps its sequence, which its entry in progress remembers. It joins its line
// before the room it had is given up, so nobody of its key comes in between.
// While it is delayed it holds its key: it takes room as if it were running,
// although it counts toward no cap. A task that was created with a delay holds
// nothing. It joins once it is due, with the sequence of its creation.
//
// The order is that of the creates a producer waited for. Two creates that are
// under way at the same time have no order. A batch is stored in its order.
//
// # What is stored
//
// The truth is the queue index, and lines are not stored. The value of an entry
// names the key, and a ready one also the limit of the task (entry_note.go), so
// that a restart and a new leader find all of this again without reading the
// ready tasks. They put every one in its hint queue, and claims park again what
// has to wait. They look for the leases first and for the waiting tasks after
// that, so that a task which is given back meanwhile is not missed
// (rebuildLocked).
//
// # Memory
//
// Parked hints count toward the bound of ADR 0015: a hint queue and the lines
// next to it hold hintCap hints together. The lines may hold half of hintCap, in
// equal shares: when they hold it all and one with less than its share needs
// room, the others give up their newest hints. So a key with a huge backlog does
// not leave the others without memory. A line always has room for one hint.
//
// A line that lacks hints remembers the first sequence it lacks them from
// (keyLine.left), and reads on from there when it has run out of hints. A hint
// queue does the same (overflowQueue.from). Neither reads again what lies before
// its mark, and both marks take part when a claim looks for the lowest sequence:
// a task that is only in storage must not be passed by a later one of its key. A
// line that has read up to the mark of the hint queue gives up its own mark and
// leaves the entries behind it to the queue, but only while every hint in the
// queue lies before the mark of the queue, since a claim takes those hints first.
//
// A read meets the entries of other keys too, and there may be a million of them
// between two tasks of a line. So it is cut in slices of entriesPerRead, and the
// dispatch lock is free in between. A claim reads readsPerLook of them and leaves
// the rest to the next one. A slice that one line reads feeds all lines that lack
// entries in it and moves their marks on, so that ten thousand keys do not read
// the same entries ten thousand times.
//
// # What always holds
//
// While dispatchMu is free:
//
//	I1  Every ready entry has a hint in its queue, in its line or in the hands of
//	    whoever has the task, or it lies behind the mark from which its queue or
//	    its line is read.
//	I2  Every line has a turn, or it is registered where it gets one back: at its
//	    key, which has no room for its first task, or at the flight of its first
//	    task, which somebody has in hand.
//	I3  No claim starts a task whose limit is used up.
//	I4  On an ordered queue no task starts while an earlier one of its key is
//	    ready, in progress or holds the key.
//	I5  The hints of a priority stay within hintCap, plus one for each line.
//	I6  A key is known only while a task takes room in it, and a line only while
//	    it has hints or lacks some.
//
// Lock order: TaskRepository.dispatchMu guards the lines, leaseTable.mu the room
// of the keys, and they are taken in this order. Room is given up under
// leaseTable.mu alone, often by code that knows no repository. It leaves the
// lines it affects in keyRooms.posted, and the next look of a claim collects
// them.

// keyPolicy is what the policy of a queue says about its concurrency keys.
type keyPolicy struct {
	known   bool // not the zero value, which stands for a policy nobody has read
	perKey  int
	ordered bool
}

// limitOf returns how many tasks of its key may be in progress, a task that was
// created with the limit own among them.
func (p keyPolicy) limitOf(own int) int {
	switch {
	case p.ordered:
		return 1
	case own > 0:
		return own
	default:
		return max(1, p.perKey)
	}
}

// bucketRef names the ready tasks of a queue that have one priority.
type bucketRef struct {
	cmd      domain.Command
	tenantID string
	prio     int
}

func (b bucketRef) key() string { return queueKey(b.cmd, b.tenantID, b.prio) }

// ---------- one line ----------

// lineHint is a hint in a line, with the limit its task was created with.
type lineHint struct {
	pendingHint
	limit int
}

func (h lineHint) compare(other lineHint) int {
	return cmp.Or(cmp.Compare(h.seq, other.seq), strings.Compare(h.id, other.id))
}

// lineHints are the hints of a line, sorted by sequence. The slots before head
// are used up.
type lineHints struct {
	items []lineHint
	head  int
}

func (l *lineHints) all() []lineHint { return l.items[l.head:] }
func (l *lineHints) len() int        { return len(l.items) - l.head }

// find returns where h is, or where it would have to go.
func (l *lineHints) find(h lineHint) (int, bool) {
	return slices.BinarySearchFunc(l.all(), h, lineHint.compare)
}

func (l *lineHints) insert(at int, h lineHint) {
	if at == 0 && l.head > 0 {
		// A task that comes back takes a slot that a claim has used up.
		l.head--
		l.items[l.head] = h
		return
	}
	l.items = slices.Insert(l.items, l.head+at, h)
}

func (l *lineHints) remove(at int) lineHint {
	h := l.all()[at]
	if at > 0 {
		l.items = slices.Delete(l.items, l.head+at, l.head+at+1)
		return h
	}
	l.items[l.head] = lineHint{} // the array must not keep the ID in memory
	l.head++
	if 2*l.head >= len(l.items) {
		l.keep(l.len())
	}
	return h
}

// keep drops all hints but the first n, and the memory the others took.
func (l *lineHints) keep(n int) { *l = lineHints{items: slices.Clone(l.all()[:n])} }

// keyLine is the line of one key at one priority. TaskRepository.dispatchMu
// guards it, except for atKey.
type keyLine struct {
	ref   keyRef
	queue *lineQueue
	hints lineHints // all of them have a sequence below left, unless that is 0
	// left is the first sequence of which the line may lack a hint, and 0 while
	// it lacks none.
	left uint64
	// stopped is the last read (lineQueue.reads) from which the line gets nothing
	// more, because it lacks an entry that the read did not bring: a line has no
	// gap.
	stopped uint64
	turn    int // the place of the line in lineQueue.turns, or noTurn
	// atKey says that the line is registered at its key. leaseTable.mu guards it.
	atKey bool
}

const noTurn = -1

// at returns the lowest sequence that the next task of the line can have.
func (l *keyLine) at() uint64 {
	if l.hints.len() > 0 {
		return l.hints.all()[0].seq
	}
	return l.left
}

// ---------- the lines of a priority ----------

// lineTurns is a heap of the lines that have a turn, with the lowest sequence on
// top. It implements heap.Interface for lineQueue.
type lineTurns []*keyLine

func (t lineTurns) Len() int           { return len(t) }
func (t lineTurns) Less(i, j int) bool { return t[i].at() < t[j].at() }

func (t lineTurns) Swap(i, j int) {
	t[i], t[j] = t[j], t[i]
	t[i].turn, t[j].turn = i, j
}

// Push is for container/heap: offer uses it.
func (t *lineTurns) Push(x any) {
	line, _ := x.(*keyLine)
	line.turn = len(*t)
	*t = append(*t, line)
}

// Pop is for container/heap: withdraw uses it.
func (t *lineTurns) Pop() any {
	last := len(*t) - 1
	line := (*t)[last]
	line.turn = noTurn
	(*t)[last] = nil
	*t = (*t)[:last]
	return line
}

// lineQueue holds the lines of one priority of a queue. It stands next to the
// hint queue of that priority and shares its bound. TaskRepository.dispatchMu
// guards it.
type lineQueue struct {
	bucket bucketRef
	ref    queueRef
	// hintCap bounds the hints of the hint queue and of the lines together.
	hintCap int
	policy  keyPolicy // as the last look of a claim found it
	lines   map[string]*keyLine
	turns   lineTurns
	lacking map[*keyLine]struct{} // the lines with a mark
	parked  int                   // the hints in all lines
	all     *atomic.Int64         // the same for every queue of the shard
	gauge   prometheus.Gauge
	// reads counts the reads of the lines from storage, and halted the lines that
	// were stopped in the last one.
	reads  uint64
	halted int
}

// newLineQueue returns the lines of a bucket. all counts the hints in the lines
// of every bucket.
func newLineQueue(bucket bucketRef, hintCap int, all *atomic.Int64) *lineQueue {
	// The names can be pieces of a decoded task, as in InFlight.loadLocked.
	bucket.cmd, bucket.tenantID = domain.Command(strings.Clone(string(bucket.cmd))), strings.Clone(bucket.tenantID)
	return &lineQueue{
		bucket:  bucket,
		ref:     refOf(bucket.cmd, bucket.tenantID),
		hintCap: hintCap,
		lines:   make(map[string]*keyLine),
		lacking: make(map[*keyLine]struct{}),
		all:     all,
		gauge:   metrics.DispatchParked.WithLabelValues(metrics.Command(bucket.cmd)),
	}
}

// line returns the line of a key, a new one if it has none. A new line is empty
// and has no turn, so join has to follow.
func (q *lineQueue) line(name string) *keyLine {
	line := q.lines[name]
	if line == nil {
		line = &keyLine{ref: keyRef{queue: q.ref, name: strings.Clone(name)}, queue: q, turn: noTurn}
		q.lines[line.ref.name] = line
	}
	return line
}

// follow takes over the policy a claim has read. When it is a new one, every
// line has to find out whether its key has room now.
func (q *lineQueue) follow(policy keyPolicy) {
	if !policy.known || q.policy == policy {
		return
	}
	q.policy = policy
	for _, line := range q.lines {
		q.offer(line)
	}
}

// hasTurn reports whether a claim that goes by policy has a line to look at. No
// lineQueue has none.
func (q *lineQueue) hasTurn(policy keyPolicy) bool {
	if q == nil {
		return false
	}
	q.follow(policy)
	return len(q.turns) > 0
}

// next returns the line whose turn it is, or nil.
func (q *lineQueue) next() *keyLine {
	if len(q.turns) == 0 {
		return nil
	}
	return q.turns[0]
}

// offer gives a line a turn, or its new place among the turns after its first
// task has changed. It ignores a line that is not in use any more.
func (q *lineQueue) offer(line *keyLine) {
	switch {
	case q.lines[line.ref.name] != line:
	case line.turn == noTurn:
		heap.Push(&q.turns, line)
	default:
		heap.Fix(&q.turns, line.turn)
	}
}

func (q *lineQueue) withdraw(line *keyLine) {
	if line.turn != noTurn {
		heap.Remove(&q.turns, line.turn)
	}
}

func (q *lineQueue) drop(line *keyLine) {
	q.withdraw(line)
	delete(q.lacking, line)
	delete(q.lines, line.ref.name)
}

// close forgets all lines.
func (q *lineQueue) close() {
	q.count(-q.parked)
	clear(q.lines)
	clear(q.lacking)
	q.turns = nil
}

func (q *lineQueue) count(hints int) {
	q.parked += hints
	q.all.Add(int64(hints))
	q.gauge.Add(float64(hints))
}

// ---------- hints ----------

// join adds a hint to a line, unless the line has it or will read it from
// storage. queued is the number of hints in the hint queue. When the line has no
// room for one more it leaves out its newest.
func (q *lineQueue) join(line *keyLine, h lineHint, queued int) {
	if line.left != 0 && h.seq >= line.left {
		return
	}
	at, has := line.hints.find(h)
	if has {
		return
	}
	if !q.fits(line, queued) {
		newest := line.hints.len() - 1
		if at > newest {
			q.leaveOut(line, at, h.seq)
			return
		}
		q.leaveOut(line, newest, line.hints.all()[newest].seq)
	}
	line.hints.insert(at, h)
	q.count(1)
	if at == 0 {
		q.offer(line)
	}
}

// takeFirst removes the first hint of a line, which has one.
func (q *lineQueue) takeFirst(line *keyLine) lineHint { return q.takeOut(line, 0) }

// forget removes the hint of a task that is gone, if the line has it. A purge goes
// from the first task to the last, so the search ends soon for it.
func (q *lineQueue) forget(line *keyLine, taskID string) {
	if at := slices.IndexFunc(line.hints.all(), func(h lineHint) bool { return h.id == taskID }); at >= 0 {
		q.takeOut(line, at)
	}
}

func (q *lineQueue) takeOut(line *keyLine, at int) lineHint {
	h := line.hints.remove(at)
	q.count(-1)
	switch {
	case at > 0:
	case line.hints.len() == 0 && line.left == 0:
		q.drop(line)
	default:
		q.offer(line) // another task is the first now, and has another limit
	}
	return h
}

// fits reports whether a line may take one more hint. When all lines together
// hold too many it takes some from those with more than their share.
func (q *lineQueue) fits(line *keyLine, queued int) bool {
	room := q.hintCap / 2
	share := max(1, room/len(q.lines))
	switch has := line.hints.len(); {
	case has == 0:
		return true
	case has >= share || q.parked+queued >= q.hintCap:
		return false
	case q.parked >= room:
		// They keep half a share, so that it takes a while to come back here.
		for _, other := range q.lines {
			if keep := max(1, share/2); other != line && other.hints.len() > keep {
				q.leaveOut(other, keep, other.hints.all()[keep].seq)
			}
		}
	}
	return true
}

// leaveOut has a line keep only its first hints. The entries from the sequence
// left on are only in storage then.
func (q *lineQueue) leaveOut(line *keyLine, keep int, left uint64) {
	if out := line.hints.len() - keep; out > 0 {
		line.hints.keep(keep)
		q.count(-out)
	}
	line.left = left
	q.lacking[line] = struct{}{}
	q.stop(line)
}

// ---------- reads ----------

// beginRead starts a read of the entries in storage from the sequence from on. A
// call of feed follows for each of them, by sequence, and then one of endRead.
func (q *lineQueue) beginRead(from uint64) {
	q.reads++
	q.halted = 0
	for line := range q.lacking {
		if line.left < from {
			q.stop(line) // it lacks an entry that comes before
		}
	}
}

// stop ends the part of a line in the present read.
func (q *lineQueue) stop(line *keyLine) {
	if line.stopped != q.reads {
		line.stopped = q.reads
		q.halted++
	}
}

// feed gives an entry to its line if the line lacks it. It returns false when no
// line can take anything more from this read.
func (q *lineQueue) feed(name string, h lineHint, queued int) bool {
	line := q.lines[name]
	if line == nil || line.left == 0 || h.seq < line.left || line.stopped == q.reads {
		return true
	}
	if q.fits(line, queued) {
		line.hints.insert(line.hints.len(), h)
		line.left = h.seq + 1
		q.count(1)
	} else {
		q.leaveOut(line, line.hints.len(), h.seq)
	}
	return q.halted < len(q.lacking)
}

// endRead moves the marks of the lines over what the read went through, up to the
// sequence to: no line lacks an entry there, except for the ones that were
// stopped. With a to of 0 no entry is behind it.
func (q *lineQueue) endRead(to uint64) {
	for line := range q.lacking {
		if line.stopped == q.reads || (to != 0 && line.left >= to) {
			continue
		}
		if line.left = to; to != 0 {
			continue
		}
		if delete(q.lacking, line); line.hints.len() == 0 {
			q.drop(line)
		}
	}
	// A line without hints stands at its mark, and that has moved.
	heap.Init(&q.turns)
}
