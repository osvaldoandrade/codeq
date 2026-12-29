package metrics

import (
	"maps"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

func TestRetentionCollectorHasEveryShard(t *testing.T) {
	behind := []time.Duration{0, 90 * time.Minute}
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(NewRetentionCollector(func() []time.Duration { return behind }))
	if got, want := gauges(t, registry), map[string]float64{"codeq_retention_behind_seconds 0": 0, "codeq_retention_behind_seconds 1": 5400}; !maps.Equal(got, want) {
		t.Errorf("gathered %v, want %v", got, want)
	}
	behind[1] = 0 // the next scrape shows what is true then
	if got := gauges(t, registry); got["codeq_retention_behind_seconds 1"] != 0 {
		t.Errorf("after the shard has caught up: %v", got)
	}
}
