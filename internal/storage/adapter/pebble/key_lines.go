package pebble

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
// Claims take the hints of a priority in order. A claim that meets a hint whose
// key has no room parks it: the hint leaves its queue and waits in the line of
// its key. There is a line per key and priority, sorted by sequence, and a task
// behind others of its line never passes them, whatever its own limit is. A key
// without room therefore costs each claim nothing, however many tasks wait for
// it, and the claims find the tasks of other keys behind them.
//
// A line whose key may have room gets a turn. A claim takes the older of two
// tasks: the first of the line whose turn it is, or the first of the hint queue.
// Whoever gives up room in a key has the lines that were turned away there get a
// turn, and wakes a claim. Claims walk from the highest priority down, so when a
// key waits in several priorities its room goes to the highest one, and there to
// the lowest sequence.
//
// # Order
//
// On an ordered queue a task that comes back (nack, defer, abandon, lost lease)
// keeps its sequence, which its entry in progress remembers. It joins its line
// before the room it had is given up, so nobody of its key comes in between.
// While it is delayed it holds its key: it takes room as if it were running,
// although it counts toward no cap. A task that was created with a delay holds
// nothing and joins when it is due, with the sequence of its creation.
//
// The order is that of the creates a producer waited for. Two creates that are
// under way at the same time have no order. A batch is stored in its order.
//
// # What is stored
//
// The truth is the queue index, and lines are not stored. The value of an entry
// names the key, and a ready one also the limit of the task (entry_note.go), so
// that a restart and a new leader find all of this again without reading the
// tasks. They put every ready task in its hint queue, and claims park again what
// has to wait.
//
// # Memory
//
// Parked hints count toward the bound of ADR 0015: a hint queue and the lines
// next to it hold hintCap hints together, the lines at most half of them. The
// newest hints of a line that has no room for them are left out. The line then
// remembers the first sequence that it may lack (keyLine.left) and reads on from
// there when it has run out of hints. A line always keeps one hint.
//
// A read from storage passes the entries of other keys too, and there may be a
// million of them between two tasks of a line. So it is cut in slices of
// entriesPerRead, and the dispatch lock is free in between. A claim reads
// readsPerLook of them at most and leaves the rest to the next one. A slice that
// a line reads also feeds the other lines that wait for entries it passes.
// Without that, a thousand keys with a thousand tasks each would read the same
// entries a thousand times.
//
// # What always holds
//
// While dispatchMu is free:
//
//	I1  Every ready entry has a hint in its queue, in its line or in the hands
//	    of whoever has the task, or it lies behind the mark from which its queue
//	    (overflowQueue.from) or its line (keyLine.left) is read.
//	I2  Every line has a turn, or it is registered where its turn comes from: at
//	    its key, which has no room, or at the flight of its first task, which
//	    somebody has in hand.
//	I3  No claim starts a task whose limit is used up.
//	I4  On an ordered queue no task starts while one of its key is unfinished
//	    that is due and was created before it.
//	I5  The hints of a priority stay within hintCap, plus one for each line that
//	    came when there was no room.
//	I6  A key is known here only while a task takes room in it, and a line only
//	    while tasks wait in it.
//
// Lock order: TaskRepository.dispatchMu guards the lines, leaseTable.mu the room
// of the keys, and they are taken in this order. Room is given up under
// leaseTable.mu alone, often by code that knows no repository. It leaves the
// lines it affects in keyRooms.posted, and the next look of a claim collects
// them.
