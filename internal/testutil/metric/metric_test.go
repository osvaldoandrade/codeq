package metric

import (
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

func TestSeriesAreFoundByTheirLabels(t *testing.T) {
	t.Parallel()
	labels := []string{"queue", "state"}
	gauge := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "metric_test_tasks"}, labels)
	histogram := prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "metric_test_seconds"}, labels)
	runs := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "metric_test_runs"}, []string{commandLabel})
	for _, c := range []prometheus.Collector{gauge, histogram, runs} {
		if err := prometheus.Register(c); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { prometheus.Unregister(c) })
	}
	const odd = "a \"b\\n\n{c}"
	gauge.WithLabelValues("a", "ready").Set(3)
	gauge.WithLabelValues("a", "delayed").Set(4.5)
	gauge.WithLabelValues(odd, "ready").Set(50)
	runs.WithLabelValues("Render").Set(6)
	histogram.WithLabelValues("a", "ready").Observe(1.5)
	histogram.WithLabelValues("a", "delayed").Observe(2)
	histogram.WithLabelValues(odd, "ready").Observe(100)
	server := httptest.NewServer(promhttp.Handler())
	defer server.Close()

	for from, one := range map[string]Samples{"process": Process(t, "metric_test_runs"), "server": Scrape(t, server.URL, "metric_test_runs")} {
		if len(one) != 1 {
			t.Errorf("%s: one metric with one series reads as %v", from, one)
		}
	}
	some := []string{"metric_test_tasks", "metric_test_seconds", "metric_test_runs"}
	for from, s := range map[string]Samples{
		"process": Process(t), "some of the process": Process(t, some...),
		"server": Scrape(t, server.URL), "some of the server": Scrape(t, server.URL, some...),
	} {
		for _, tc := range []struct {
			want              map[string]string
			total, count, sum float64
		}{
			{map[string]string{"queue": "a"}, 7.5, 2, 3.5},
			{map[string]string{"queue": "a", "state": "ready"}, 3, 1, 1.5},
			{map[string]string{"queue": odd}, 50, 1, 100},
			{map[string]string{"queue": "none"}, 0, 0, 0},
			{map[string]string{"tenant": ""}, 0, 0, 0},
			{nil, 57.5, 3, 103.5},
		} {
			total, count, sum := s.Total("metric_test_tasks", tc.want), s.Total("metric_test_seconds_count", tc.want), s.Total("metric_test_seconds_sum", tc.want)
			if total != tc.total || count != tc.count || sum != tc.sum {
				t.Errorf("%s, %v: total %v, count %v, sum %v, want %v, %v, %v", from, tc.want, total, count, sum, tc.total, tc.count, tc.sum)
			}
		}
		if n := s.Total("metric_test_runs", map[string]string{commandLabel: "render"}); n != 6 {
			t.Errorf("%s: %v runs of a command that is written in another way, want 6", from, n)
		}
		if queues := s.Values("metric_test_tasks", "queue"); !slices.Equal(queues, []string{"a", odd}) {
			t.Errorf("%s: the queues are %q", from, queues)
		}
	}
}
