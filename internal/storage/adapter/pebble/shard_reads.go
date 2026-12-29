package pebble

import (
	"context"

	"github.com/osvaldoandrade/codeq/internal/core/leadership"
)

// shardReads are the shards that an operation reads to decide what it writes to
// another one (ADR 0028). Every shard has a leader of its own. The commit of a write
// proves that this node leads the shard it goes to, and nothing about the others: a
// node that stood still can have lost one of them, and then it holds an old store of
// that one. So it confirms them before it writes.
type shardReads []shardRead

// shardRead is a shard and the moment from which on it was read.
type shardRead struct {
	db    *DB
	since leadership.Mark
}

// begin passes the leader gate of a shard that is read from now on.
func (r *shardReads) begin(ctx context.Context, db *DB) error {
	epoch, err := db.currentLeadership(ctx)
	if err != nil {
		return err
	}
	*r = append(*r, shardRead{db: db, since: db.markIn(epoch)})
	return nil
}

// confirm fails when this node no longer led one of the shards after it began to
// read it. It runs before the first write, which goes to the shard next: that one
// needs no confirmation, because the write itself fails when the shard is lost.
func (r shardReads) confirm(ctx context.Context, next database) error {
	for _, read := range r {
		if next == database(read.db) {
			continue
		}
		if err := read.db.ConfirmLeadership(ctx, read.since); err != nil {
			return err
		}
	}
	return nil
}
