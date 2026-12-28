// Package metric lets a test read metrics as Prometheus does: those of a server,
// or the global ones of the test process. Everything in the process counts in the
// global ones, so a test looks at the series of a command of its own, or at the
// difference that it makes.
package metric

import (
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// commandLabel is the label whose value matches in every spelling, see Total.
const commandLabel = "command"

// Samples is one scrape: the value of every series under its name and labels, as
// the text format writes them.
type Samples map[string]float64

// Scrape reads the metrics of the server at baseURL.
func Scrape(tb testing.TB, baseURL string) Samples {
	tb.Helper()
	resp, err := http.Get(baseURL + "/metrics")
	if err != nil {
		tb.Fatalf("scrape: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	return parse(tb, resp)
}

// Process reads the global metrics of this process.
func Process(tb testing.TB) Samples {
	tb.Helper()
	rec := httptest.NewRecorder()
	promhttp.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return parse(tb, rec.Result())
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

var pair = regexp.MustCompile(`(\w+)="((?:[^"\\]|\\.)*)"`)

// labelsOf returns the labels of a series if it is called name.
func labelsOf(series, name string) (map[string]string, bool) {
	called, list, _ := strings.Cut(series, "{")
	if called != name {
		return nil, false
	}
	labels := map[string]string{}
	for _, match := range pair.FindAllStringSubmatch(list, -1) {
		labels[match[1]] = strings.NewReplacer(`\\`, `\`, `\"`, `"`, `\n`, "\n").Replace(match[2])
	}
	return labels, true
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
