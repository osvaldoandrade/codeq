//go:build unix

package server

import (
	"encoding/json"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/testutil/metric"
)

// processorsLine is what a server logs about GOMAXPROCS.
type processorsLine struct {
	Why   string `json:"msg"`
	Event string `json:"event"`
	Value int    `json:"gomaxprocs"`
	CPUs  int    `json:"cpus"`
}

// A server with more shards than processors that syncs every commit has a
// thread more than shards. The operator can say otherwise.
func TestServerRaisesGOMAXPROCSForItsShards(t *testing.T) {
	shards := runtime.NumCPU() + 1
	config := strings.Replace(logFile(t, "info", "json"), "persistenceConfig:\n",
		fmt.Sprintf("persistenceConfig:\n  numShards: %d\n  fsyncOnCommit: true\n", shards), 1)
	for _, c := range []struct {
		environment string
		want        int
	}{{"", shards + 1}, {"3", 3}} {
		t.Run("GOMAXPROCS="+c.environment, func(t *testing.T) {
			b := startBinary(t, config, map[string]string{"GOMAXPROCS": c.environment})
			defer b.stop()
			var logged processorsLine
			for _, line := range b.lines(t) {
				if json.Unmarshal([]byte(line), &logged) == nil && logged.Event == "codeq_gomaxprocs" {
					break
				}
			}
			if c.environment == "" && logged.Value < logged.CPUs {
				t.Skipf("the tests have a CPU limit: %s", logged.Why)
			}
			if logged.Event != "codeq_gomaxprocs" || logged.Value != c.want {
				t.Errorf("the log says %+v, want a GOMAXPROCS of %d", logged, c.want)
			}
			if has := metric.Scrape(t, b.url).Total("go_sched_gomaxprocs_threads", nil); has != float64(c.want) {
				t.Errorf("the server runs with a GOMAXPROCS of %s, want %d", strconv.FormatFloat(has, 'f', -1, 64), c.want)
			}
		})
	}
}
