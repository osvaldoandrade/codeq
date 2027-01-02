package ops

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

// TestARealServerHasTheseMetrics: every metric of codeQ that a server shows is among those of
// metric.list, with the same text and the same type.
func TestARealServerHasTheseMetrics(t *testing.T) {
	n := realServer(t)
	n.fillTasks("")
	scrape := n.serve(httptest.NewRequest(http.MethodGet, "/metrics", nil), validators{})
	if scrape.Code != http.StatusOK {
		t.Fatalf("GET /metrics: %d %s", scrape.Code, scrape.Body)
	}
	known := map[string]metric{}
	for _, m := range describeAll(false) {
		known[m.Name] = m
	}
	shown := regexp.MustCompile(`(?m)^# HELP (codeq_\S+) (.*)\n# TYPE \S+ (\S+)$`).FindAllStringSubmatch(scrape.Body.String(), -1)
	if len(shown) < len(known)/2 {
		t.Errorf("the server shows %d metrics of %d", len(shown), len(known))
	}
	for _, seen := range shown {
		m := known[seen[1]]
		if help := strings.ReplaceAll(m.Help, `\`, `\\`); help != seen[2] || m.Type != seen[3] {
			t.Errorf("%s is a %s %q, and metric.list has a %s %q", seen[1], seen[3], seen[2], m.Type, help)
		}
	}
	t.Logf("%d of %d metrics have a series", len(shown), len(known))
}
