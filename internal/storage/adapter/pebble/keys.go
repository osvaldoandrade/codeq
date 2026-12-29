// Package pebble implements the codeq repository contracts on top of an
// embedded Pebble (CockroachDB's RocksDB-derived LSM KV) database. The data
// lives in a single namespace prefixed keyspace; queues and indexes are
// realized via range scans over ordered keys.
//
// What shapes the code:
//   - Pebble holds an exclusive file lock, so a directory belongs to one
//     process. With Raft, every change also reaches the directories of the
//     other nodes (internal/raft).
//   - Pebble expires nothing: the Reaper ends leases and removes what is past
//     its time.
//   - What has to change together is one pebble.Batch, which is atomic.
package pebble

import (
	"bytes"
	"encoding/binary"
	"strings"

	"github.com/osvaldoandrade/codeq/internal/storage/queuekey"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Key layout — all keys live under the "codeq/" namespace so the DB can be
// shared with unrelated state without prefix collisions. Numeric components
// that need to sort lexicographically are big-endian fixed-width bytes (8
// bytes for unix-nano / score, 1 byte for priority).
//
//	codeq/tasks/<id>                            → JSON task
//	codeq/results/<id>                          → JSON result record
//	codeq/idempo/<stored key>                   → task id (forms: internal/core/task)
//	codeq/dedupe/<tenant,cmd,key length-prefixed> → task id while it waits
//	codeq/lease/<id>                            → worker id | until-unix
//	codeq/ttl/<expire_unix_be8>/<id>            → "" (range-scan reaper)
//
//	codeq/q/<cmd>/<tenant>/pending/<prio_be1>/<seq_be8>/<id> → ""
//	codeq/q/<cmd>/<tenant>/inprog/<id>                       → ""
//	codeq/q/<cmd>/<tenant>/delayed/<score_be8>/<id>          → ""
//	codeq/q/<cmd>/<tenant>/dlq/<id>                          → ""
//	codeq/q/<cmd>/<tenant>/done/<finished_unix_be8>/<id>     → status (task_finish.go)
//
//	codeq/outbox/body/<event>                   → what a callback sends (outbox.go)
//	codeq/outbox/failed/<tenant>/<id>/<event>   → JSON callback that was given up
//	codeq/outbox/due/<tenant>/<destination>/<due_ms_be8>/<occurred_ms_be8>/<event>
//	                                            → JSON callback that is pending
//
//	codeq/admin/audit/<tenant>/<at_be8>/<id>    → JSON audit record (audit_store.go)
//	codeq/_cluster                            → the cluster record, first shard only (cluster_store.go)
//
// tenant=="" is encoded as the literal "_" so that no part of a queue key is
// empty. Commands are lowercased. Package queuekey reads the queue keys back.

const (
	namespace = "codeq/"
	pTasks    = namespace + "tasks/"
	pResults  = namespace + "results/"
	pIdempo   = namespace + "idempo/"
	pDedupe   = namespace + "dedupe/"
	pLease    = namespace + "lease/"
	pTTL      = namespace + "ttl/"
	pQueue    = queuekey.Prefix

	segPending = queuekey.Pending
	segInprog  = queuekey.Inprog
	segDelayed = queuekey.Delayed
	segDLQ     = queuekey.DLQ
	segDone    = queuekey.Done

	emptyTenant = queuekey.NoTenant
)

func tenantSeg(tenantID string) string {
	if tenantID == "" {
		return emptyTenant
	}
	return tenantID
}

func cmdSeg(cmd domain.Command) string {
	return strings.ToLower(string(cmd))
}

func be8(n uint64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], n)
	return b[:]
}

// ---------- single-key helpers ----------

func KeyTask(id string) []byte    { return []byte(pTasks + id) }
func KeyResult(id string) []byte  { return []byte(pResults + id) }
func KeyIdempo(key string) []byte { return []byte(pIdempo + key) }
func KeyLease(id string) []byte   { return []byte(pLease + id) }

// KeyDedupe maps a deduplication key to the task that holds it while that
// task waits (pending or delayed). The scope is (tenant, command, key); the
// command is lowercased like every queue key, so it names the same queue.
// Each component is length-prefixed because commands and keys are free-form
// strings: no tuple can encode to the key of another tuple, so one tenant can
// never address a mapping of another.
func KeyDedupe(cmd domain.Command, tenantID, key string) []byte {
	c := cmdSeg(cmd)
	k := make([]byte, 0, len(pDedupe)+3*binary.MaxVarintLen64+len(tenantID)+len(c)+len(key))
	k = append(k, pDedupe...)
	k = appendLengthPrefixed(k, tenantID)
	k = appendLengthPrefixed(k, c)
	return appendLengthPrefixed(k, key)
}

// KeyDedupeWithin is KeyDedupe for a task that may have a concurrency key. Within
// one, a deduplication key counts among the tasks of that key only, because they
// are all on one shard and it decides the create. The key is a fourth component,
// so the mapping of a task that has one is never that of a task without.
func KeyDedupeWithin(cmd domain.Command, tenantID, concurrencyKey, key string) []byte {
	k := KeyDedupe(cmd, tenantID, key)
	if concurrencyKey == "" {
		return k
	}
	return appendLengthPrefixed(k, concurrencyKey)
}

func appendLengthPrefixed(dst []byte, s string) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(s)))
	return append(dst, s...)
}

// KeyTTLIndex encodes (expire_unix, id). Range-scanning over pTTL yields
// entries ordered by expiry — a reaper pops the lowest score first.
func KeyTTLIndex(expireUnix uint64, id string) []byte {
	k := make([]byte, 0, len(pTTL)+8+1+len(id))
	k = append(k, pTTL...)
	k = append(k, be8(expireUnix)...)
	k = append(k, '/')
	k = append(k, id...)
	return k
}

// ---------- queue helpers ----------

func queueBase(cmd domain.Command, tenantID string) string {
	return pQueue + cmdSeg(cmd) + "/" + tenantSeg(tenantID)
}

// KeyPending encodes (cmd, tenant, prio, seq, id). seq is a monotonic counter
// assigned at Enqueue time so a higher-prio scan returns FIFO order within a
// priority bucket. Higher seq = inserted later.
func KeyPending(cmd domain.Command, tenantID string, prio int, seq uint64, id string) []byte {
	base := queueBase(cmd, tenantID) + segPending
	k := make([]byte, 0, len(base)+1+1+8+1+len(id))
	k = append(k, base...)
	k = append(k, byte(prio)) // #nosec G115 -- callers validate the priority domain [0, 9].
	k = append(k, '/')
	k = append(k, be8(seq)...)
	k = append(k, '/')
	k = append(k, id...)
	return k
}

// PrefixPendingPrio yields the [lower, upper) bound for scanning every key
// at a single (cmd, tenant, prio). Caller uses NewIter with the bounds.
func PrefixPendingPrio(cmd domain.Command, tenantID string, prio int) (lower, upper []byte) {
	base := queueBase(cmd, tenantID) + segPending
	p := make([]byte, 0, len(base)+1+1)
	p = append(p, base...)
	p = append(p, byte(prio)) // #nosec G115 -- callers validate the priority domain [0, 9].
	p = append(p, '/')
	return p, prefixUpper(p)
}

// PrefixPendingAllPrios is the bound that walks every priority for a
// (cmd, tenant) in one scan.
func PrefixPendingAllPrios(cmd domain.Command, tenantID string) (lower, upper []byte) {
	base := queueBase(cmd, tenantID) + segPending
	return []byte(base), prefixUpper([]byte(base))
}

func KeyInprog(cmd domain.Command, tenantID, id string) []byte {
	return []byte(queueBase(cmd, tenantID) + segInprog + id)
}

func PrefixInprog(cmd domain.Command, tenantID string) (lower, upper []byte) {
	p := []byte(queueBase(cmd, tenantID) + segInprog)
	return p, prefixUpper(p)
}

func KeyDelayed(cmd domain.Command, tenantID string, scoreUnix uint64, id string) []byte {
	base := queueBase(cmd, tenantID) + segDelayed
	k := make([]byte, 0, len(base)+8+1+len(id))
	k = append(k, base...)
	k = append(k, be8(scoreUnix)...)
	k = append(k, '/')
	k = append(k, id...)
	return k
}

// PrefixDelayedUpTo returns the [lower, upper) bound covering every delayed
// entry with score <= maxScoreUnix (inclusive). Used by MoveDueDelayed.
func PrefixDelayedUpTo(cmd domain.Command, tenantID string, maxScoreUnix uint64) (lower, upper []byte) {
	base := queueBase(cmd, tenantID) + segDelayed
	lower = []byte(base)
	upperPrefix := make([]byte, 0, len(base)+8+1)
	upperPrefix = append(upperPrefix, base...)
	upperPrefix = append(upperPrefix, be8(maxScoreUnix+1)...) // exclusive of next-score bucket
	return lower, upperPrefix
}

func PrefixDelayed(cmd domain.Command, tenantID string) (lower, upper []byte) {
	p := []byte(queueBase(cmd, tenantID) + segDelayed)
	return p, prefixUpper(p)
}

func KeyDLQ(cmd domain.Command, tenantID, id string) []byte {
	return []byte(queueBase(cmd, tenantID) + segDLQ + id)
}

func PrefixDLQ(cmd domain.Command, tenantID string) (lower, upper []byte) {
	p := []byte(queueBase(cmd, tenantID) + segDLQ)
	return p, prefixUpper(p)
}

// KeyDone orders the finished tasks of a queue by the second in which they
// finished.
func KeyDone(cmd domain.Command, tenantID string, finishedUnix uint64, id string) []byte {
	base := queueBase(cmd, tenantID) + segDone
	k := make([]byte, 0, len(base)+8+1+len(id))
	k = append(k, base...)
	k = append(k, be8(finishedUnix)...)
	k = append(k, '/')
	k = append(k, id...)
	return k
}

// PrefixDone covers the finished tasks of a queue. The names of old commands
// that lie below the same prefix ("a/b/done/c") come behind it.
func PrefixDone(cmd domain.Command, tenantID string) (lower, upper []byte) {
	p := []byte(queueBase(cmd, tenantID) + segDone)
	return p, append(bytes.Clone(p), be8(queuekey.TimeEnd)...)
}

// PrefixTTL covers the entire ttl_index for the reaper.
func PrefixTTL() (lower, upper []byte) {
	p := []byte(pTTL)
	return p, prefixUpper(p)
}

// PrefixLease covers every lease key for the expiry sweep.
func PrefixLease() (lower, upper []byte) {
	p := []byte(pLease)
	return p, prefixUpper(p)
}

// prefixUpper returns the smallest key strictly greater than every key
// starting with p. We rely on the fact that namespaces here always end in
// '/' so incrementing the last byte gives a clean upper bound.
func prefixUpper(p []byte) []byte {
	u := make([]byte, len(p))
	copy(u, p)
	for i := len(u) - 1; i >= 0; i-- {
		if u[i] < 0xff {
			u[i]++
			return u[:i+1]
		}
	}
	// All 0xff — no upper bound possible. Caller is expected to never hit
	// this since our prefixes are ASCII.
	return nil
}
