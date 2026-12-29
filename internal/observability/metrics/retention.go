package metrics

import (
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

var retentionBehind = prometheus.NewDesc(prometheus.BuildFQName(namespace, "", "retention_behind_seconds"),
	"How long ago the oldest finished task of a shard should have been removed. 0 while the server removes them in time, and on every node that does not lead the shard.",
	[]string{shardLabel}, nil)

// retentionCollector asks on every scrape, so the value goes up while nothing is removed.
type retentionCollector struct {
	behind func() []time.Duration
}

// NewRetentionCollector returns the collector for the removal of finished tasks on one
// node. behind lists by shard how long ago the oldest task that is left should have been
// gone. It is called on every scrape, so it must not read the store.
func NewRetentionCollector(behind func() []time.Duration) prometheus.Collector {
	return retentionCollector{behind: behind}
}

// Describe sends the descriptor of the gauge.
func (c retentionCollector) Describe(ch chan<- *prometheus.Desc) { ch <- retentionBehind }

// Collect sends the gauge of every shard as it is now.
func (c retentionCollector) Collect(ch chan<- prometheus.Metric) {
	for shard, behind := range c.behind() {
		ch <- prometheus.MustNewConstMetric(retentionBehind, prometheus.GaugeValue, behind.Seconds(), strconv.Itoa(shard))
	}
}
