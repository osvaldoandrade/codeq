package pebble

import (
	"bytes"
	"context"
	"time"

	pebbledb "github.com/cockroachdb/pebble"
)

const (
	// auditSweepChunk bounds the keys one step of the audit sweep looks at, and
	// so the records one commit removes.
	auditSweepChunk = 512
	// auditSweepSteps bounds the steps of one tick.
	auditSweepSteps = 16
)

// auditWalk ends the retention of the audit records of one shard. The records
// of a tenant are in the order of their time, so the ones to remove come first,
// and at the first one that stays the walk goes on with the next tenant. Only
// the goroutine of its loop uses it.
type auditWalk struct {
	db *DB
	// keep is how long a record stays.
	keep time.Duration
	// next is where the walk goes on, and nil the start of the trail. A tick
	// that has done all its steps leaves the rest of the tenants to the next.
	next []byte
}

// run removes the records that are older than they are kept, seen from now,
// until it has passed the last tenant or done its steps.
func (w *auditWalk) run(ctx context.Context, now time.Time) (sweepResult, error) {
	keepFrom := auditTime(now.Add(-w.keep))
	var res sweepResult
	for range auditSweepSteps {
		removed, err := w.step(keepFrom)
		if err != nil {
			return res, err
		}
		res.due += removed
		res.done += removed
		if w.next == nil {
			break
		}
		if err := ctx.Err(); err != nil {
			return res, err
		}
	}
	return res, nil
}

// step looks at the next keys, removes the records among them that are from
// before keepFrom in one commit and returns how many those were. When it fails
// the walk stays where it was.
func (w *auditWalk) step(keepFrom []byte) (int, error) {
	start := w.next
	if start == nil {
		start = []byte(auditKeyPrefix)
	}
	it, err := w.db.Iter(start, prefixEnd([]byte(auditKeyPrefix)))
	if err != nil {
		return 0, err
	}
	defer it.Close()
	b := w.db.Batch()
	defer b.Close()
	more, err := stageAuditRemoval(b, it, keepFrom)
	if err != nil {
		return 0, err
	}
	removed := int(b.Count())
	if removed > 0 {
		if err := w.db.CommitBatch(b); err != nil {
			return 0, err
		}
	}
	w.next = nil
	if more {
		w.next = bytes.Clone(it.Key())
	}
	return removed, nil
}

// stageAuditRemoval adds to b the removal of the records from before keepFrom
// among the next auditSweepChunk keys of it. It reports whether there are more
// keys, the first of which is then the one that it stands on.
func stageAuditRemoval(b *pebbledb.Batch, it *pebbledb.Iterator, keepFrom []byte) (bool, error) {
	more := it.First()
	for looked := 0; more && looked < auditSweepChunk; looked++ {
		tenant := auditPrefixOf(it.Key())
		if bytes.Compare(it.Key()[len(tenant):], keepFrom) >= 0 {
			more = it.SeekGE(prefixEnd(tenant))
			continue
		}
		if err := b.Delete(it.Key(), nil); err != nil {
			return false, err
		}
		more = it.Next()
	}
	return more, it.Error()
}
