package pebble

import (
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
		idx := indexOf(k, pendingMarker)
		if idx < 0 {
			continue
		}
		// key = .../pending/<prio_be1>/<seq_be8>/<id>
		// Extract cmd + tenant from the segment between pQueue and segPending.
		prefix := k[len(pQueue):idx]
		parts := splitN(prefix, '/', 2)
		if len(parts) != 2 {
			continue
		}
		cmd := domain.Command(string(parts[0]))
		tenantID := string(parts[1])
		if tenantID == emptyTenant {
			tenantID = ""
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
		idx := indexOf(k, delayedMarker)
		if idx < 0 {
			continue
		}
		prefix := k[len(pQueue):idx]
		parts := splitN(prefix, '/', 2)
		if len(parts) != 2 {
			continue
		}
		cmd := domain.Command(string(parts[0]))
		tenantID := string(parts[1])
		if tenantID == emptyTenant {
			tenantID = ""
		}
		r.delayedCounter(cmd, tenantID).Add(1)
	}
	return it.Error()
}

// indexOf is a small helper that returns the first index of sub within s,
// or -1. We have bytes.Index in the std library but inlining keeps this
// hot path free of import drift.
func indexOf(s, sub []byte) int {
	if len(sub) == 0 {
		return 0
	}
	for i := 0; i+len(sub) <= len(s); i++ {
		match := true
		for j := range sub {
			if s[i+j] != sub[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

// splitN splits s on sep returning at most n parts (the rest joined). Used
// at startup to parse "cmd/tenant" out of a queue key prefix.
func splitN(s []byte, sep byte, n int) [][]byte {
	out := make([][]byte, 0, n)
	start := 0
	for i := 0; i < len(s) && len(out) < n-1; i++ {
		if s[i] == sep {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	out = append(out, s[start:])
	return out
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
