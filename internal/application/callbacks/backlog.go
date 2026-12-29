package callbacks

import (
	"context"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
)

const (
	// countEvery is how often the callbacks are counted, and countShare how much
	// longer than the count the pause after it is at least: a count reads the
	// whole outbox.
	countEvery = 15 * time.Second
	countShare = 20
)

// Counted is an outbox that knows how much it holds.
type Counted interface {
	// Leadership fails on a node that does not lead the shard.
	Leadership(ctx context.Context) (uint64, error)
	Backlog(ctx context.Context) (callback.Backlog, error)
}

// ReportBacklog keeps the gauges of the callbacks up to date until ctx is done.
// outboxes are those of the shards, in their order. wait returns when the last
// count has ended.
func ReportBacklog(ctx context.Context, outboxes []Counted, logger *slog.Logger) (wait func()) {
	var loop sync.WaitGroup
	loop.Go(func() {
		for {
			began := time.Now()
			for i, outbox := range outboxes {
				reportShard(ctx, strconv.Itoa(i), outbox, logger)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(max(countEvery, countShare*time.Since(began))):
			}
		}
	})
	return loop.Wait
}

func reportShard(ctx context.Context, shard string, outbox Counted, logger *slog.Logger) {
	leading, cancel := context.WithTimeout(ctx, leadTimeout)
	defer cancel()
	if _, err := outbox.Leadership(leading); err != nil {
		// The leader reports the shard. Two nodes that did would count twice.
		metrics.Callbacks.DeleteLabelValues(shard, metrics.CallbacksPending)
		metrics.Callbacks.DeleteLabelValues(shard, metrics.CallbacksFailed)
		metrics.CallbackOldestPendingAgeSeconds.DeleteLabelValues(shard)
		return
	}
	backlog, err := outbox.Backlog(ctx)
	if err != nil {
		if ctx.Err() == nil {
			logger.Warn("the callbacks could not be counted", "event", "codeq_callback_count_failed", "shard", shard, "err", err)
		}
		return
	}
	metrics.Callbacks.WithLabelValues(shard, metrics.CallbacksPending).Set(float64(backlog.Pending))
	metrics.Callbacks.WithLabelValues(shard, metrics.CallbacksFailed).Set(float64(backlog.Failed))
	age := 0.0
	if !backlog.Oldest.IsZero() {
		age = max(0, time.Since(backlog.Oldest).Seconds())
	}
	metrics.CallbackOldestPendingAgeSeconds.WithLabelValues(shard).Set(age)
}
