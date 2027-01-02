package suite

import (
	"net/http"
	"strconv"
	"strings"
)

// Metric returns the value of one series of GET /metrics, or 0 when it is not
// there yet.
func (s *Suite) Metric(series string) float64 {
	s.T.Helper()
	r := s.Call(http.MethodGet, "/metrics", "", nil)
	s.Expect(r, http.StatusOK, "", "metrics")
	for line := range strings.Lines(r.Raw) {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), series+" "); ok {
			n, err := strconv.ParseFloat(value, 64)
			if err != nil {
				s.T.Fatalf("metric %s: %v", line, err)
			}
			return n
		}
	}
	return 0
}
