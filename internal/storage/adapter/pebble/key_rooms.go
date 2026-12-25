package pebble

import (
	"strings"
	"sync/atomic"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// keyRef names a concurrency key within its queue.
type keyRef struct {
	queue queueRef
	name  string
}

// keyOf returns the concurrency key of t, and the zero keyRef for a task without
// one.
func keyOf(t *domain.Task) keyRef {
	if t.ConcurrencyKey == "" {
		return keyRef{}
	}
	return keyRef{queue: refOf(t.Command, t.TenantID), name: t.ConcurrencyKey}
}

// keyRooms counts what takes room in the concurrency keys of a shard, as
// key_lines.go describes it. It is a part of the lease table and guarded by its
// mu, because the room of a task ends with its lease. Like the places of
// InFlight it is not stored: a restart and a new leader count it again.
//
// The zero value is ready to use, and stays empty while no task has a key.
type keyRooms struct {
	loads map[keyRef]*keyLoad
	// tasks holds the room of every task with a key that is in progress, or
	// delayed and holding its key.
	tasks map[string]keyRoom
	// held counts the holds per queue, for the statistics.
	held map[queueRef]int
	// posted are the lines that may go on, because room was given up in their
	// key, until a claim collects them. news says that there are some, for a look
	// without the lock.
	posted []*keyLine
	news   atomic.Bool
}

// keyLoad is what takes room in one key.
type keyLoad struct {
	ref keyRef
	// running counts the tasks in progress and those a claim has in hand.
	running int
	// held counts the delayed tasks that hold the key. They take room only while
	// the queue is ordered.
	held int
	// waiting are the lines whose first task found no room.
	waiting []*keyLine
}

// keyRoom is the room one task takes in its key.
type keyRoom struct {
	load *keyLoad
	held bool // the task is delayed and holds its key
}

// full reports whether a task with this limit has to wait.
func (l *keyLoad) full(limit int, ordered bool) bool {
	used := l.running
	if ordered {
		used += l.held
	}
	return used >= limit
}

// loadLocked returns the load of a key.
func (k *keyRooms) loadLocked(ref keyRef) *keyLoad {
	if load := k.loads[ref]; load != nil {
		return load
	}
	if k.loads == nil {
		k.loads = make(map[keyRef]*keyLoad)
		k.tasks = make(map[string]keyRoom)
		k.held = make(map[queueRef]int)
	}
	// The names can be pieces of a decoded task, as in InFlight.loadLocked.
	ref = keyRef{
		queue: queueRef{cmd: domain.Command(strings.Clone(string(ref.queue.cmd))), tenant: strings.Clone(ref.queue.tenant)},
		name:  strings.Clone(ref.name),
	}
	load := &keyLoad{ref: ref}
	k.loads[ref] = load
	return load
}

// ---------- claims ----------

// enterKey takes room in the key of line for its first task, which has the given
// limit. When there is none it returns nil, and the line is registered at the
// key. The caller holds dispatchMu, under which alone claims enter a key and
// lines are registered.
func (t *leaseTable) enterKey(line *keyLine, limit int, ordered bool) *keyLoad {
	t.mu.Lock()
	defer t.mu.Unlock()
	load := t.keys.loadLocked(line.ref)
	if load.full(limit, ordered) {
		if !line.atKey {
			line.atKey = true
			load.waiting = append(load.waiting, line)
		}
		return nil
	}
	load.running++
	return load
}

// cancelEntry undoes enterKey for a claim that leaves the task where it is. The
// caller has held dispatchMu since then, so the entry has turned no line away.
func (t *leaseTable) cancelEntry(load *keyLoad) {
	t.mu.Lock()
	defer t.mu.Unlock()
	load.running--
	t.keys.dropIdleLocked(load)
}

// leaveKey gives up the room of a claim that got no lease for its task. It does
// nothing without a room.
func (t *leaseTable) leaveKey(load *keyLoad) {
	if load == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.leaveRoomLocked(keyRoom{load: load})
}

// takePosted returns the lines that may go on since the last call.
func (t *leaseTable) takePosted() []*keyLine {
	if !t.keys.news.Load() {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	posted := t.keys.posted
	for _, line := range posted {
		line.atKey = false
	}
	t.keys.posted = nil
	t.keys.news.Store(false)
	return posted
}

// ---------- tasks ----------

// occupyLocked records the room of a task that is in progress now. load is the
// room a claim has entered, or enterAnywayLocked, and nil for a task without a
// key.
func (t *leaseTable) occupyLocked(taskID string, load *keyLoad) {
	before, had := t.keys.tasks[taskID]
	delete(t.keys.tasks, taskID)
	switch {
	case load == nil:
	case t.counts:
		t.keys.tasks[taskID] = keyRoom{load: load}
	default:
		// The shard went to another leader while the claim committed.
		t.leaveRoomLocked(keyRoom{load: load})
	}
	if had {
		t.leaveRoomLocked(before)
	}
}

// enterAnywayLocked takes room for a task that the store says is in progress.
// The limits have no say in it. It returns nil for a task without a key.
func (t *leaseTable) enterAnywayLocked(ref keyRef) *keyLoad {
	if ref.name == "" {
		return nil
	}
	load := t.keys.loadLocked(ref)
	load.running++
	return load
}

// hold ends the lease of a task that waits for a later delivery, like Delete,
// but the task keeps its key until endHold or Delete.
func (t *leaseTable) hold(taskID string, ref keyRef) {
	t.mu.Lock()
	place := t.dropLocked(taskID)
	if t.counts {
		t.holdLocked(taskID, ref)
	}
	t.mu.Unlock()
	t.inFlight.giveUp(place)
}

// holdLocked passes the room of a task from its lease to a hold, in one step, so
// that nobody of its key comes in between.
//
// The lines at the key get a turn although the room is still taken: if the queue
// has stopped being ordered meanwhile, a hold is no obstacle for them any more.
func (t *leaseTable) holdLocked(taskID string, ref keyRef) {
	room, known := t.keys.tasks[taskID]
	if room.held {
		return
	}
	load := t.keys.loadLocked(ref)
	load.held++
	t.keys.held[load.ref.queue]++
	if known {
		load.running--
	} else {
		taskID = strings.Clone(taskID)
	}
	t.keys.tasks[taskID] = keyRoom{load: load, held: true}
	t.postLocked(load)
}

// recoverHold installs the hold of a delayed task that a scan found, as recover
// installs a lease.
func (t *leaseTable) recoverHold(taskID string, ref keyRef) {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, over := t.ended[taskID]
	_, known := t.keys.tasks[taskID]
	if t.counts && !over && !known {
		t.holdLocked(taskID, ref)
	}
}

// endHold gives up the key of a task that is not delayed any more. A lease that
// the task has got meanwhile stays.
func (t *leaseTable) endHold(taskID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ended != nil {
		t.ended[taskID] = struct{}{}
	}
	if t.keys.tasks[taskID].held {
		t.endRoomLocked(taskID)
	}
}

// heldIn returns how many delayed tasks of a queue hold their key.
func (t *leaseTable) heldIn(queue queueRef) int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.keys.held[queue]
}

// ---------- giving up ----------

// endRoomLocked gives up the room of a task, if it has any.
func (t *leaseTable) endRoomLocked(taskID string) {
	if room, ok := t.keys.tasks[taskID]; ok {
		delete(t.keys.tasks, taskID)
		t.leaveRoomLocked(room)
	}
}

// forgetRoomsLocked gives up the room of every task. What claims have in hand
// stays counted: they give it up themselves.
func (t *leaseTable) forgetRoomsLocked() {
	for _, room := range t.keys.tasks {
		t.leaveRoomLocked(room)
	}
	clear(t.keys.tasks)
}

func (t *leaseTable) leaveRoomLocked(room keyRoom) {
	load := room.load
	if room.held {
		load.held--
		if t.keys.held[load.ref.queue]--; t.keys.held[load.ref.queue] == 0 {
			delete(t.keys.held, load.ref.queue)
		}
	} else {
		load.running--
	}
	t.postLocked(load)
}

// postLocked gives the lines that were turned away at a key their turn back and
// wakes a claim for them.
func (t *leaseTable) postLocked(load *keyLoad) {
	t.keys.dropIdleLocked(load)
	if len(load.waiting) == 0 {
		return
	}
	t.keys.posted = append(t.keys.posted, load.waiting...)
	load.waiting = nil
	t.keys.news.Store(true)
	t.inFlight.wake(load.ref.queue)
}

// dropIdleLocked forgets a key nobody takes room in.
func (k *keyRooms) dropIdleLocked(load *keyLoad) {
	if load.running == 0 && load.held == 0 {
		delete(k.loads, load.ref)
	}
}
