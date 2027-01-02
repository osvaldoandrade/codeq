package ops

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	dto "github.com/prometheus/client_model/go"

	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
)

var metricOps = []Op{
	{
		Name: "metric.list", In: "per_tenant", Out: "metrics",
		From: "the metrics of codeQ in the registry of the process and in that of a node, in the order of their names and with their labels in order; per_tenant is the setting metrics.perTenant. GET /metrics also has those of the Go runtime, of the process and of itself. A test compares each one with what real servers show, but for these. " + notCompared(),
		Do:   func(in Args) Answer { return ok(encoded(describeAll(in.Bool(0)))) },
	},
	{
		Name: "metric.text", In: "help label value", Out: "type text",
		From: "github.com/prometheus/client_golang/prometheus/promhttp, which answers GET /metrics, for a gauge and for a histogram that has seen the value",
		Do:   metricText,
	},
	{
		Name: "metric.labels", In: "max values...", Out: "labels...",
		From: "internal/observability/metrics.bound, which keeps the labels command and topic below metrics.maxSeries; the values come one after the other",
		Do: func(in Args) Answer {
			known := newBound("port")
			known.max.Store(in.Int64(0))
			labels := make([]any, len(in)-1)
			for i := range labels {
				labels[i] = labelIn(known, in.Text(i+1))
			}
			return ok(labels...)
		},
	},
}

// MetricsNotCompared are the metrics that TestRealServersHaveTheseMetrics sees on no server, and
// what would make one show them. Only metric.list vouches for their labels.
var MetricsNotCompared = map[string]string{
	"codeq_idempotency_conflict_total": "a create whose idempotency key leads to a task of another tenant. The store keeps the keys of each tenant apart, so no request can bring that about: only a store in which something else has written such a key",
}

// notCompared is the list as a text for whoever ports the metrics.
func notCompared() string {
	var all strings.Builder
	for _, name := range sortedKeys(MetricsNotCompared) {
		fmt.Fprintf(&all, "%s: %s", name, MetricsNotCompared[name])
	}
	return all.String()
}

// metric is what a dashboard and an alert know of one.
type metric struct {
	Name    string    `json:"name"`
	Help    string    `json:"help"`
	Type    string    `json:"type"`
	Labels  []string  `json:"labels"`
	Buckets []float64 `json:"buckets,omitempty"`

	// declared are the labels in the order in which they get their values.
	declared []string
}

// describeAll has every metric that the server registers.
func describeAll(perTenant bool) []metric {
	ofNode := []prometheus.Collector{
		metrics.NewQueueCollector(func() ([]metrics.Queue, bool) { return []metrics.Queue{{Command: theQueue, Paused: true}}, true }, perTenant, 1),
		metrics.NewRetentionCollector(func() []time.Duration { return []time.Duration{0} }),
		metrics.NewRaftCollector(func() []metrics.RaftGroup { return []metrics.RaftGroup{{SnapshotAt: theTime}} }),
	}
	var all []metric
	for _, collector := range ofNode {
		for _, m := range described(collector) {
			all = append(all, m.seenIn(collector))
		}
	}
	registry, _ := prometheus.DefaultRegisterer.(*prometheus.Registry)
	for _, m := range described(registry) {
		if strings.HasPrefix(m.Name, "codeq_") {
			all = append(all, m.seenIn(m.registered()))
		}
	}
	slices.SortFunc(all, func(a, b metric) int { return cmp.Compare(a.Name, b.Name) })
	return all
}

// descriptor is the text of a prometheus.Desc, which shows nothing of itself in another way.
var descriptor = regexp.MustCompile(`^Desc\{fqName: ("(?:[^"\\]|\\.)*"), help: ("(?:[^"\\]|\\.)*"), unit: "", constLabels: \{\}, variableLabels: \{(.*)\}\}$`)

func described(collector prometheus.Collector) []metric {
	descriptors := make(chan *prometheus.Desc)
	go func() { collector.Describe(descriptors); close(descriptors) }()
	var all []metric
	for desc := range descriptors {
		part := descriptor.FindStringSubmatch(desc.String())
		if part == nil {
			if strings.Contains(desc.String(), `"codeq_`) {
				panic("the text of a descriptor has another form: " + desc.String())
			}
			continue // one of the Go runtime
		}
		m := metric{Labels: []string{}}
		m.Name, _ = strconv.Unquote(part[1])
		m.Help, _ = strconv.Unquote(part[2])
		if part[3] != "" {
			m.declared = strings.Split(part[3], ",")
			m.Labels = slices.Sorted(slices.Values(m.declared))
		}
		all = append(all, m)
	}
	return all
}

// registered finds the collector of a metric: the registry names it when another one with the
// same name is to be registered.
func (m metric) registered() prometheus.Collector {
	var known prometheus.AlreadyRegisteredError
	again := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: m.Name, Help: m.Help}, m.declared)
	if !errors.As(prometheus.Register(again), &known) {
		panic(badQuestion(m.Name + " has a collector of several metrics"))
	}
	return known.ExistingCollector
}

// seenIn adds what only a series shows: the type and the buckets.
func (m metric) seenIn(collector prometheus.Collector) metric {
	values := slices.Repeat([]string{"port"}, len(m.declared))
	series, remove := newSeries(collector, values)
	defer remove()
	if series == nil {
		collected := make(chan prometheus.Metric)
		go func() { collector.Collect(collected); close(collected) }()
		for each := range collected {
			if strings.Contains(each.Desc().String(), strconv.Quote(m.Name)) {
				series = each
			}
		}
	}
	var seen dto.Metric
	if err := series.Write(&seen); err != nil {
		panic(err)
	}
	switch {
	case seen.Counter != nil:
		m.Type = "counter"
	case seen.Gauge != nil:
		m.Type = "gauge"
	case seen.Histogram != nil:
		m.Type = "histogram"
		for _, bucket := range seen.Histogram.GetBucket() {
			m.Buckets = append(m.Buckets, bucket.GetUpperBound())
		}
	}
	return m
}

// newSeries gives a metric with labels a series with these values. Nothing else does before
// something happens to the server.
func newSeries(collector prometheus.Collector, values []string) (series prometheus.Metric, remove func()) {
	switch all := collector.(type) {
	case *prometheus.CounterVec:
		return all.WithLabelValues(values...), func() { all.DeleteLabelValues(values...) }
	case *prometheus.GaugeVec:
		return all.WithLabelValues(values...), func() { all.DeleteLabelValues(values...) }
	case *prometheus.HistogramVec:
		series, _ = all.WithLabelValues(values...).(prometheus.Metric)
		return series, func() { all.DeleteLabelValues(values...) }
	default:
		return nil, func() {}
	}
}

func metricText(in Args) Answer {
	registry := prometheus.NewRegistry()
	gauge := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "codeq_a", Help: in.Text(0)}, []string{"label"})
	histogram := prometheus.NewHistogram(prometheus.HistogramOpts{Name: "codeq_b_seconds", Help: in.Text(0), Buckets: []float64{0.001, 0.25, 1, 1e6}})
	registry.MustRegister(gauge, histogram)
	gauge.WithLabelValues(in.Text(1)).Set(in.Float(2))
	histogram.Observe(in.Float(2))
	scrape := httptest.NewRecorder()
	promhttp.HandlerFor(registry, promhttp.HandlerOpts{}).ServeHTTP(scrape, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return ok(scrape.Header().Get("Content-Type"), scrape.Body.Bytes())
}
