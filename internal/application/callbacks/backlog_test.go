package callbacks

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
)

// countedOutbox is an outbox that says what it holds.
type countedOutbox struct {
	mu      sync.Mutex
	backlog callback.Backlog
	follows bool
	broken  error
	took    time.Duration
	counts  int
}

func (o *countedOutbox) Leadership(context.Context) (uint64, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.follows {
		return 0, errOutboxFollows
	}
	return 0, nil
}

func (o *countedOutbox) Backlog(context.Context) (callback.Backlog, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.counts++
	time.Sleep(o.took)
	return o.backlog, o.broken
}

// now applies change, which may be nil, and returns the number of counts so far.
func (o *countedOutbox) now(change func()) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	if change != nil {
		change()
	}
	return o.counts
}

// gauges returns the series of a gauge by its labels.
func gauges(t *testing.T, vec *prometheus.GaugeVec) map[string]float64 {
	t.Helper()
	collected := make(chan prometheus.Metric, 100)
	vec.Collect(collected)
	close(collected)
	series := map[string]float64{}
	for m := range collected {
		var written dto.Metric
		if err := m.Write(&written); err != nil {
			t.Fatal(err)
		}
		var labels []string
		for _, label := range written.GetLabel() {
			labels = append(labels, label.GetValue())
		}
		series[strings.Join(labels, " ")] = written.GetGauge().GetValue()
	}
	return series
}

// TestTheLeaderReportsTheBacklog of the shards it leads, and of no other.
func TestTheLeaderReportsTheBacklog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log strings.Builder
		busy := &countedOutbox{backlog: callback.Backlog{Pending: 7, Failed: 2, Oldest: time.Now().Add(-time.Minute)}}
		empty, other := &countedOutbox{}, &countedOutbox{follows: true}
		ctx, stop := context.WithCancel(context.Background())
		wait := ReportBacklog(ctx, []Counted{busy, empty, other}, slog.New(slog.NewTextHandler(&log, nil)))
		defer func() { stop(); wait() }()
		synctest.Wait()

		expect := func(vec *prometheus.GaugeVec, want map[string]float64) {
			t.Helper()
			got := gauges(t, vec)
			if len(got) != len(want) {
				t.Errorf("the series are %v, want %v", got, want)
			}
			for labels, value := range want {
				if got[labels] != value {
					t.Errorf("%s is %v, want %v", labels, got[labels], value)
				}
			}
		}
		expect(metrics.Callbacks, map[string]float64{"0 pending": 7, "0 failed": 2, "1 pending": 0, "1 failed": 0})
		expect(metrics.CallbackOldestPendingAgeSeconds, map[string]float64{"0": 60, "1": 0})

		// A count that fails leaves the last one, and the end of a leadership none.
		busy.now(func() { busy.broken = errors.New("disk full") })
		empty.now(func() { empty.follows = true })
		time.Sleep(countEvery)
		synctest.Wait()
		expect(metrics.Callbacks, map[string]float64{"0 pending": 7, "0 failed": 2})
		expect(metrics.CallbackOldestPendingAgeSeconds, map[string]float64{"0": 60})
		if !strings.Contains(log.String(), "codeq_callback_count_failed") {
			t.Errorf("the log says %q", log.String())
		}

		// A count that takes long is followed by a longer pause.
		const took = 10 * time.Second
		busy.now(func() { busy.took = took })
		time.Sleep(countEvery + took)
		synctest.Wait()
		counts := busy.now(nil)
		time.Sleep(countShare*took - time.Second)
		synctest.Wait()
		if more := busy.now(nil) - counts; more != 0 {
			t.Errorf("%d counts in a pause", more)
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		// The count is under way and holds the lock until it ends.
		time.Sleep(took)
		synctest.Wait()
		if more := busy.now(nil) - counts; more != 1 {
			t.Errorf("%d counts after the pause, want 1", more)
		}
	})
}
