// Package metric lets a test read metrics as Prometheus does: those of a server,
// or the global ones of the test process. Everything in the process counts in the
// global ones, so a test looks at the series of a command of its own, or at the
// difference that it makes.
package metric

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// commandLabel is the label whose value matches in every spelling, see Total.
const commandLabel = "command"

// Samples is one scrape: the value of every series under its name and labels, as
// the text format writes them.
type Samples map[string]float64

// Scrape reads the metrics of the server at baseURL, or only those with the names, see
// Process.
func Scrape(tb testing.TB, baseURL string, names ...string) Samples {
	tb.Helper()
	resp, err := http.Get(baseURL + "/metrics?" + url.Values{"name[]": names}.Encode())
	if err != nil {
		tb.Fatalf("scrape: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	return parse(tb, resp)
}

// Process reads the global metrics of this process, or only those with the names. A
// histogram has one name here, x_seconds.
//
// A test process has the series of every command that one of its tests used. When
// these are thousands, it takes a second under the race detector to write all
// metrics, and a few milliseconds to write one.
func Process(tb testing.TB, names ...string) Samples {
	tb.Helper()
	handler := promhttp.Handler()
	if len(names) > 0 {
		some := prometheus.NewRegistry()
		some.MustRegister(selection(names))
		handler = promhttp.HandlerFor(some, promhttp.HandlerOpts{})
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return parse(tb, rec.Result())
}

// selection collects the global metrics with these names.
type selection []string

// Describe tells nothing, so a registry takes what Collect returns.
func (selection) Describe(chan<- *prometheus.Desc) {}

// Collect passes on the metrics that were asked for.
func (s selection) Collect(ch chan<- prometheus.Metric) {
	all := make(chan prometheus.Metric, 1024)
	go func() { prometheus.DefaultRegisterer.(*prometheus.Registry).Collect(all); close(all) }()
	selected := map[*prometheus.Desc]bool{} // the series of a metric share one
	for m := range all {
		desc := m.Desc()
		is, known := selected[desc]
		if !known {
			found := describedAs.FindStringSubmatch(desc.String())
			is = found != nil && slices.Contains(s, found[1])
			selected[desc] = is
		}
		if is {
			ch <- m
		}
	}
}

func parse(tb testing.TB, resp *http.Response) Samples {
	tb.Helper()
	text, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		tb.Fatalf("scrape: status %d, %v: %s", resp.StatusCode, err, text)
	}
	s := Samples{}
	for line := range strings.Lines(string(text)) {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' {
			continue
		}
		end := strings.LastIndexByte(line, ' ')
		value, err := strconv.ParseFloat(line[end+1:], 64)
		if err != nil {
			tb.Fatalf("scrape: %q: %v", line, err)
		}
		s[line[:end]] = value
	}
	return s
}

// Total adds up the series called name whose labels include want. A histogram has
// the names of the text format, such as x_seconds_count.
//
// A command matches however it is written. All spellings have one series, under the
// one that the process met first, and in a test process that depends on the tests
// that ran before. Values tells the spelling.
func (s Samples) Total(name string, want map[string]string) float64 {
	total := 0.0
	for series, value := range s {
		if labels, ok := labelsOf(series, name); ok && includes(labels, want) {
			total += value
		}
	}
	return total
}

// Values lists what the label is in the series called name, sorted.
func (s Samples) Values(name, label string) []string {
	var values []string
	for series := range s {
		if labels, ok := labelsOf(series, name); ok {
			values = append(values, labels[label])
		}
	}
	slices.Sort(values)
	return slices.Compact(values)
}

// labelsOf returns the labels of a series if it is called name. The text format
// escapes a value as Go does.
func labelsOf(series, name string) (map[string]string, bool) {
	called, list, _ := strings.Cut(series, "{")
	if called != name {
		return nil, false
	}
	labels := map[string]string{}
	for {
		label, rest, more := strings.Cut(list, "=")
		if !more {
			return labels, true
		}
		quoted, err := strconv.QuotedPrefix(rest)
		if err != nil {
			return nil, false
		}
		labels[label], _ = strconv.Unquote(quoted)
		list = strings.TrimPrefix(rest[len(quoted):], ",")
	}
}

func includes(labels, want map[string]string) bool {
	for name, value := range want {
		got, ok := labels[name]
		if !ok || got != value && (name != commandLabel || !strings.EqualFold(got, value)) {
			return false
		}
	}
	return true
}
