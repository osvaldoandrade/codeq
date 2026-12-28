package server

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
)

// queueGauges has what the metrics say about the queues of this node.
//
// A loop looks at the queues, and a scrape reads what the loop found last: how long
// tasks wait is in the store, and GET /metrics has to answer while the disk is slow.
// Which shards the node leads is known at every moment, so a scrape leaves out what
// was true in an earlier leadership. Otherwise the tasks of a shard would count on
// its old leader and on the new one.
type queueGauges struct {
	shards   []*pebblestore.TaskRepository
	interval time.Duration
	logger   *slog.Logger
	// samples has the last sample of each shard.
	samples []atomic.Pointer[queueSample]
}

type queueSample struct {
	pebblestore.QueueSample
	at time.Time
	// failed says that the store could not be read.
	failed bool
}

func newQueueGauges(shards []*pebblestore.TaskRepository, interval time.Duration, logger *slog.Logger) *queueGauges {
	return &queueGauges{shards: shards, interval: interval, logger: logger, samples: make([]atomic.Pointer[queueSample], len(shards))}
}

// startQueueGauges starts to look at the queues and returns the collector of their
// metrics.
func (rt *pebbleRuntime) startQueueGauges() prometheus.Collector {
	settings := rt.cfg.Metrics.OrDefaults()
	gauges := newQueueGauges(rt.taskShards, time.Duration(settings.SampleIntervalSeconds)*time.Second, rt.logger)
	rt.background(gauges.run)
	return metrics.NewQueueCollector(gauges.queues, settings.TenantLabel, settings.MaxSeries)
}

// samplingTick is how often the loop finds out whether a shard needs a new sample. A
// shard that this node has just begun to lead does not wait for the interval.
const samplingTick = time.Second

func (g *queueGauges) run(ctx context.Context) (wait func()) {
	var loop sync.WaitGroup
	loop.Go(func() { runEvery(ctx, samplingTick, g.sampleDue) })
	return loop.Wait
}

// sampleDue takes a new sample of every shard whose last one is too old, or from an
// earlier leadership.
func (g *queueGauges) sampleDue() {
	for i, shard := range g.shards {
		now := time.Now()
		last := g.samples[i].Load()
		if last != nil && shard.Describes(last.QueueSample) && now.Sub(last.at) < g.interval-samplingTick/2 {
			continue
		}
		sample, err := shard.SampleQueues()
		if err != nil {
			g.logger.Warn("the metrics of the queues are missing", "event", "codeq_queue_sample_failed", "shard", i, "err", err)
		}
		g.samples[i].Store(&queueSample{QueueSample: sample, at: now, failed: err != nil})
	}
}

// queues returns the queues in the shards that this node leads now. It returns false
// when it leads none, or has not looked at them yet.
func (g *queueGauges) queues() (queues []metrics.Queue, leads bool) {
	for i, shard := range g.shards {
		last := g.samples[i].Load()
		if last == nil || last.failed || !shard.Describes(last.QueueSample) {
			continue
		}
		queues, leads = append(queues, last.Queues...), true
	}
	return queues, leads
}
