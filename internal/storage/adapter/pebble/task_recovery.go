package pebble

import (
	"bytes"
	"log/slog"
	"strings"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// recoverQueues scans every pending key under codeq/q/.../pending/* at
// startup (and on each leadership rebuild) and re-seeds the matching hint
// queue. Without this, IDs that were durably enqueued before a restart would
// never be claimed (the queue would stay empty until new producers pushed).
//
// A queue reaching hintCap is seeded with its oldest hintCap keys and marked
// overflowed, as a publish refused at the cap marks it; claims refill it in
// key order as it drains. Linear in the number of pending keys.
func (r *TaskRepository) recoverQueues() error {
	lower := []byte(pQueue)
	upper := prefixUpper(lower)
	it, err := r.db.Iter(lower, upper)
	if err != nil {
		return err
	}
	defer it.Close()

	pendingMarker := []byte(segPending)
	for valid := it.First(); valid; valid = it.Next() {
		k := it.Key()
		idx := stateIndex(k, pendingMarker, pendingFixed)
		if idx < 0 {
			continue
		}
		// key = .../pending/<prio_be1>/<seq_be8>/<id>
		cmd, tenantID, ok := queueOf(k[len(pQueue):idx])
		if !ok {
			continue
		}
		// Priority is the single byte right after segPending; seq is the
		// next 8 bytes (big-endian).
		pStart := idx + len(pendingMarker)
		if pStart+1+8 > len(k) {
			continue
		}
		prio := int(k[pStart])
		seq := beUint64(k[pStart+1+1 : pStart+1+1+8])
		id, ok := ParsePendingKey(k)
		if !ok {
			continue
		}
		// Every committed seq raises the counter, the keys the cap refuses
		// included: a new leader that enqueued nothing yet must number its
		// next task after the whole backlog, or FIFO inverts after failover.
		r.db.RaiseSeq(seq)
		// A refused hint keeps its pending key in Pebble and leaves the
		// queue overflowed; a claim refills it once the queue drains.
		r.sendHintLocked(cmd, tenantID, prio, seq, id)
	}
	if n := len(r.overflow); n > 0 {
		slog.Warn("codeq: pending tasks exceed the hint queue cap; claims refill the queues from storage in order",
			"event", "codeq_hint_queue_overflow", "queues", n, "cap", r.hintCap)
	}
	return it.Error()
}

// recoverDelayedCounts seeds the delayed-entry counter map by walking
// every delayed key once at startup. Parses the (cmd, tenant) tuple out
// of each key and bumps the matching counter. Without this, a restart
// would zero the counters and Claim's fast-path skip would let real
// delayed tasks sit indefinitely until a new Nack or Enqueue bumped
// the counter back above zero.
func (r *TaskRepository) recoverDelayedCounts() error {
	lower := []byte(pQueue)
	upper := prefixUpper(lower)
	it, err := r.db.Iter(lower, upper)
	if err != nil {
		return err
	}
	defer it.Close()

	delayedMarker := []byte(segDelayed)
	for valid := it.First(); valid; valid = it.Next() {
		k := it.Key()
		idx := stateIndex(k, delayedMarker, delayedFixed)
		if idx < 0 {
			continue
		}
		cmd, tenantID, ok := queueOf(k[len(pQueue):idx])
		if !ok {
			continue
		}
		r.delayedCounter(cmd, tenantID).Add(1)
	}
	return it.Error()
}

// The bytes of fixed width between the state segment of a queue key and the
// task ID.
const (
	pendingFixed = 1 + 1 + 8 + 1 // <prio_be1>/<seq_be8>/
	delayedFixed = 8 + 1         // <score_be8>/
	inprogFixed  = 0
)

// stateIndex returns where the state segment of a queue key starts, or -1 when
// the key is no entry of that state. The command and the tenant in front of
// the segment can be called like a state themselves, so the key is read from
// its end, where nothing is free-form: a task ID holds no slash, and between
// it and the segment lie fixed bytes. They start with a priority or with the
// high byte of a time in seconds, both below ten, and no name starts like
// that.
func stateIndex(key, segment []byte, fixed int) int {
	id := len(key)
	for id > 0 && key[id-1] != '/' {
		id--
	}
	idx := id - fixed - len(segment)
	if idx <= len(pQueue) || string(key[idx:idx+len(segment)]) != string(segment) {
		return -1
	}
	if fixed > 0 && key[id-fixed] > 9 {
		return -1
	}
	return idx
}

// queueOf splits the "<cmd>/<tenant>" part of a queue key. The tenant is what
// follows the last '/': a tenant ID never holds one, while a command stored
// before new commands had to pass domain.ValidCommand may. Its tasks have to
// stay claimable after a restart.
func queueOf(prefix []byte) (domain.Command, string, bool) {
	sep := bytes.LastIndexByte(prefix, '/')
	if sep < 0 {
		return "", "", false
	}
	tenantID := string(prefix[sep+1:])
	if tenantID == emptyTenant {
		tenantID = ""
	}
	return domain.Command(prefix[:sep]), tenantID, true
}

// encodeLease / parseLease / KeyLease retired in Phase 6 / M2 — lease
// state lives in db.Leases (in-memory). See lease_table.go.

// ParseDelayedKey extracts the id from a delayed key. Mirrors
// ParsePendingKey but documents the assumed layout.
func ParseDelayedKey(key []byte) (id string, ok bool) {
	idx := strings.LastIndexByte(string(key), '/')
	if idx < 0 || idx+1 >= len(key) {
		return "", false
	}
	return string(key[idx+1:]), true
}
