package metric

import (
	"reflect"
	"slices"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

func TestParseExpression(t *testing.T) {
	t.Parallel()
	for expr, want := range map[string]Expression{
		`up == 0`: {Reads: []Selector{{Metric: "up"}}},
		`sum by (job, shard) (is_leader{job="$job", shard=~"0|1"}) == 0`: {
			Reads: []Selector{{"is_leader", []string{"job", "shard"}}}, Groups: []string{"job", "shard"},
		},
		`histogram_quantile(0.95, sum(rate(wait_seconds_bucket{}[$__rate_interval])) by (le)) > 3e2`: {
			Reads: []Selector{{Metric: "wait_seconds_bucket"}}, Groups: []string{"le"},
		},
		`a - on (x) group_right () b offset 5m unless on (y) c{z='d{e="f"}'} or vector(0)`: {
			Reads: []Selector{{Metric: "a"}, {Metric: "b"}, {"c", []string{"z"}}}, Groups: []string{"x", "y"},
		},
		`delta((a:b - c)[10m:1m]) > bool 0 and d >= Inf`:        {Reads: []Selector{{Metric: "a:b"}, {Metric: "c"}, {Metric: "d"}}},
		`label_replace(a, "host", "$1", "instance", "(.*):.*")`: {Reads: []Selector{{Metric: "a"}}},
	} {
		if got := ParseExpression(expr); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, want %+v", expr, got, want)
		}
	}
}

func TestDescribedKnowsMetricsWithoutAValue(t *testing.T) {
	t.Parallel()
	first, second := prometheus.NewRegistry(), prometheus.NewRegistry()
	first.MustRegister(prometheus.NewCounterVec(prometheus.CounterOpts{Name: "tasks_total", Help: `Says "variableLabels: {no}}".`}, []string{"queue", "state"}))
	second.MustRegister(prometheus.NewGauge(prometheus.GaugeOpts{Name: "nodes", ConstLabels: prometheus.Labels{"zone": "a"}}))
	got := Described(first, second)
	if len(got) != 2 || !slices.Equal(got["tasks_total"], []string{"queue", "state"}) || len(got["nodes"]) != 0 {
		t.Errorf("the metrics are %v", got)
	}
}
