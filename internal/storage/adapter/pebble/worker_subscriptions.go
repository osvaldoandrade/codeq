package pebble

import (
	"context"
	"log/slog"
	"sync"
	"time"

	pebbledb "github.com/cockroachdb/pebble"
)

// Until v0.8.0 a worker could ask the server to call it when a queue has a task.
// v0.9.0 has removed these subscriptions (ADR 0025), and a store still holds
// their records when an older release wrote it: that of an upgraded cluster, and
// that of a cluster which starts from an older backup. Nothing reads them, and
// WorkerSubscriptionSweep removes them.
//
// The subscriptions of a topic are something else and have keys of their own.

// workerSubscriptionPrefixes begin the keys of these records.
var workerSubscriptionPrefixes = []string{
	"codeq/sub/",          // a subscription
	"codeq/sub_event/",    // the subscriptions of a command, by the time they end
	"codeq/sub_throttle/", // when a subscription was called last
	"codeq/sub_rr/",       // whose turn it is in a group of subscriptions
}

// WorkerSubscriptionSweep removes the records of worker subscriptions once.
type WorkerSubscriptionSweep struct {
	db      *DB
	logger  *slog.Logger
	enabled func() bool
	// again is how long the sweep waits when it could not finish.
	again time.Duration
}

// NewWorkerSubscriptionSweep returns the sweep of db, which has to be the first
// shard: the records are there. enabled says whether every node of the cluster can
// do without them. It is asked on every run, because the answer changes while a
// cluster is upgraded.
func NewWorkerSubscriptionSweep(db *DB, logger *slog.Logger, enabled func() bool) *WorkerSubscriptionSweep {
	return &WorkerSubscriptionSweep{db: db, logger: logger, enabled: enabled, again: time.Minute}
}

// Start runs the sweep in the background until the store has no such record, or
// until ctx is done. In a Raft group the leader removes the records, and every
// other node waits until it has applied that: it can become the leader before.
//
// wait returns when the sweep has ended. Until then the store must stay open.
func (s *WorkerSubscriptionSweep) Start(ctx context.Context) (wait func()) {
	var loop sync.WaitGroup
	loop.Go(func() { s.run(ctx) })
	return loop.Wait
}

func (s *WorkerSubscriptionSweep) run(ctx context.Context) {
	ticker := time.NewTicker(s.again)
	defer ticker.Stop()
	for {
		done, err := s.sweep()
		if done {
			return
		}
		if err != nil {
			s.logger.Warn("the records of worker subscriptions could not be removed and will be tried again", "retryAfter", s.again, "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// sweep removes the records in one small write, however many there are, and
// reports whether the store is without them for good.
//
// It is, once enabled has said yes and there are none: the write that raises the
// cluster version comes after the last one of a node that knew subscriptions, and
// this store has applied it.
func (s *WorkerSubscriptionSweep) sweep() (done bool, err error) {
	if !s.enabled() {
		return false, nil
	}
	b := s.db.Batch()
	defer b.Close()
	for _, prefix := range workerSubscriptionPrefixes {
		if err := s.db.stagePrefixRemoval(b, []byte(prefix)); err != nil {
			return false, err
		}
	}
	if b.Empty() {
		return true, nil
	}
	if err := s.db.CommitBatch(b); err != nil {
		if isNotLeader(err) {
			return false, nil
		}
		return false, err
	}
	s.logger.Info("removed the records of worker subscriptions, which this release does not have any more; "+
		"see docs/worker-subscriptions.md (https://github.com/osvaldoandrade/codeq/blob/main/docs/worker-subscriptions.md)",
		"event", "codeq_worker_subscriptions_removed")
	return true, nil
}

// stagePrefixRemoval adds to b the removal of every key that begins with prefix,
// if the store has one.
func (d *DB) stagePrefixRemoval(b *pebbledb.Batch, prefix []byte) error {
	end := prefixUpper(prefix)
	it, err := d.Iter(prefix, end)
	if err != nil {
		return err
	}
	held := it.First()
	if err := it.Close(); err != nil || !held {
		return err
	}
	return b.DeleteRange(prefix, end, nil)
}
