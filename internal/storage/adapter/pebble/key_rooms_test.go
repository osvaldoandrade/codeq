package pebble

import (
	"slices"
	"sync/atomic"
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// roomFixture is a lease table with the lines of one priority, whose claims are
// calls of enterKey.
type roomFixture struct {
	*leaseTable
	lines *lineQueue
	wakes int
}

func newRoomFixture(t *testing.T) *roomFixture {
	t.Helper()
	f := &roomFixture{leaseTable: newLeaseTable()}
	f.lines = newLineQueue(bucketRef{cmd: waitCmd, tenantID: waitTenant}, 100, new(atomic.Int64))
	f.inFlight.wake = func(queue queueRef) {
		if queue != f.lines.ref {
			t.Errorf("a claim of %v was woken", queue)
		}
		f.wakes++
	}
	return f
}

func (f *roomFixture) leased(id, key string) *domain.Task {
	return &domain.Task{ID: id, Command: waitCmd, TenantID: waitTenant, WorkerID: waitWorker, ConcurrencyKey: key}
}

func (f *roomFixture) line(name string) *keyLine { return f.lines.line(name) }

// expect checks how many tasks run in a key and hold it, which lines were given
// their turn back and how many claims were woken since the last call.
func (f *roomFixture) expect(t *testing.T, key string, running, held, wakes int, posted ...string) {
	t.Helper()
	load := f.keys.loads[f.line(key).ref]
	if load == nil {
		load = &keyLoad{}
	}
	if load.running != running || load.held != held {
		t.Fatalf("%d tasks run in %s and %d hold it, want %d and %d", load.running, key, load.held, running, held)
	}
	var names []string
	for _, line := range f.takePosted() {
		if line.atKey {
			t.Fatalf("the line of %s has its turn and is registered", line.ref.name)
		}
		names = append(names, line.ref.name)
	}
	if !slices.Equal(names, posted) || f.wakes != wakes {
		t.Fatalf("the lines %v got their turn and %d claims were woken, want %v and %d", names, f.wakes, posted, wakes)
	}
	f.wakes = 0
}

// The end of a lease makes room in its key, for the lines that were turned away
// there and for no other.
func TestLeaseTakesRoomInItsKey(t *testing.T) {
	t.Parallel()
	f := newRoomFixture(t)
	first, second := f.enterKey(f.line("a"), 2, false), f.enterKey(f.line("a"), 2, false)
	if first == nil || second != first || f.enterKey(f.line("a"), 2, false) != nil || f.enterKey(f.line("a"), 2, false) != nil {
		t.Fatal("a key with the limit 2 has room for two tasks")
	}
	if f.enterKey(f.line("b"), 1, false) == nil {
		t.Fatal("another key has room of its own")
	}
	f.grant("t1", leaseEntry{cmd: waitCmd, tenantID: waitTenant, place: f.inFlight.add(waitCmd, f.lines.ref)}, first)
	f.expect(t, "a", 2, 0, 0)
	f.leaveKey(second)
	f.expect(t, "a", 1, 0, 1, "a")
	f.leaveKey(nil)
	f.Delete("t1")
	f.Delete("t1")
	f.expect(t, "a", 0, 0, 0)
	f.expect(t, "b", 1, 0, 0)

	// A claim that leaves the task where it is does not wake itself.
	load := f.enterKey(f.line("a"), 1, false)
	f.cancelEntry(load)
	f.expect(t, "a", 0, 0, 0)
	if len(f.keys.loads) != 1 || len(f.keys.tasks) != 0 {
		t.Fatalf("%d keys and %d tasks are left, want only the key somebody is in", len(f.keys.loads), len(f.keys.tasks))
	}
}

// A task of an ordered queue that is delayed keeps its key. It passes from its
// lease to the hold without a moment in which the key is free.
func TestDelayedTaskHoldsItsKey(t *testing.T) {
	t.Parallel()
	f := newRoomFixture(t)
	task := f.leased("t1", "a")
	f.restore(task, 1)
	if f.enterKey(f.line("a"), 1, true) != nil {
		t.Fatal("the task runs and its key has room")
	}
	f.hold(task.ID, keyOf(task))
	f.expect(t, "a", 0, 1, 1, "a") // the queue may be ordered no more
	if f.Len() != 0 || f.inFlight.usage(f.lines.ref).places != 0 || f.heldIn(f.lines.ref) != 1 {
		t.Fatalf("%d leases, %d places and %d holds, want one hold", f.Len(), f.inFlight.usage(f.lines.ref).places, f.heldIn(f.lines.ref))
	}
	f.hold(task.ID, keyOf(task))
	f.drop(task.ID) // the reaper listed its lease before
	f.expect(t, "a", 0, 1, 0)
	if f.enterKey(f.line("a"), 1, true) != nil {
		t.Fatal("the task holds its key and there is room")
	}
	if load := f.enterKey(f.line("a"), 1, false); load == nil {
		t.Fatal("a hold is an obstacle in a queue that is not ordered")
	} else {
		f.cancelEntry(load)
	}
	f.endHold(task.ID)
	f.expect(t, "a", 0, 0, 1, "a")

	// It was claimed again before its hold was ended.
	f.restore(task, 1)
	f.endHold(task.ID)
	f.expect(t, "a", 1, 0, 0)
	f.drop(task.ID)
	f.expect(t, "a", 0, 0, 0)

	f.hold(task.ID, keyOf(task))
	f.Delete(task.ID)
	f.expect(t, "a", 0, 0, 0)
	if f.heldIn(f.lines.ref) != 0 || len(f.keys.loads) != 0 || len(f.keys.tasks) != 0 || len(f.keys.held) != 0 {
		t.Fatalf("something is left of a key nobody is in: %+v", f.keys.loads)
	}
}

// The node that does not lead keeps no rooms, and the one that leads finds them
// in the store.
func TestRoomsFollowTheLeadership(t *testing.T) {
	t.Parallel()
	f := newRoomFixture(t)
	f.restore(f.leased("t1", "a"), 1)
	f.hold("t2", f.line("a").ref)
	taken := f.enterKey(f.line("b"), 1, false)
	if f.enterKey(f.line("a"), 1, true) != nil {
		t.Fatal("there is room in a key that is taken")
	}
	f.setCounting(false)
	f.expect(t, "a", 0, 0, 1, "a")
	f.grant("t3", leaseEntry{cmd: waitCmd, tenantID: waitTenant}, taken) // a claim under way
	f.expect(t, "b", 0, 0, 0)
	f.restore(f.leased("t1", "a"), 1)
	f.hold("t2", f.line("a").ref)
	f.expect(t, "a", 0, 0, 0)

	f.Clear()
	f.setCounting(true)
	over := f.recovering()
	f.endHold("t4") // it was moved after the scan had read it
	for _, id := range []string{"t2", "t4", "t2"} {
		f.recoverHold(id, f.line("a").ref)
	}
	f.recover(f.leased("t1", "a"), 1)
	over()
	f.expect(t, "a", 1, 1, 0)
	f.recoverHold("t1", f.line("a").ref)
	f.expect(t, "a", 1, 1, 0) // it runs, whatever an old entry says
}
