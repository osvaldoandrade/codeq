package tasks

import (
	"fmt"
	"testing"

	"github.com/osvaldoandrade/codeq/conformance/suite"
	"github.com/osvaldoandrade/codeq/internal/testutil/metric"
)

const retentionGauge = "codeq_retention_behind_seconds"

// Every node has the gauge for each shard from its first scrape on. An alert about a
// series that comes only with the trouble does not tell that it works.
func TestTheRetentionGaugeIsThereFromTheStart(t *testing.T) {
	t.Parallel()
	const shards = 3
	server := suite.StartAt(t, t.TempDir(), shards)
	samples := metric.Scrape(t, server.URL)
	for shard := range shards {
		series := fmt.Sprintf(`%s{shard="%d"}`, retentionGauge, shard)
		if behind, there := samples[series]; !there || behind != 0 {
			t.Errorf("%s is there: %v, and says %v; want 0", series, there, behind)
		}
	}
}
