//go:build unix

package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/testutil/metric"
)

// Clients make up commands. A server gives series of their own to some of them
// and counts all others together, so nobody can fill its memory with them.
func TestTheCommandsInTheMetricsAreBounded(t *testing.T) {
	b := startBinary(t, logFile(t, "info", "json"), map[string]string{"METRICS_MAX_SERIES": "2"})
	post := func(path, token, body string, want int) string {
		t.Helper()
		status, answer, err := tryCall(http.MethodPost, b.url+"/v1/codeq/tasks"+path, token, body)
		if err != nil || status != want {
			t.Fatalf("POST %s: status %d, %v: %s", path, status, err, answer)
		}
		return answer
	}
	for i := range 5 {
		command := fmt.Sprintf("REPORT_%d", i)
		post("", producerToken, fmt.Sprintf(`{"command":%q,"payload":{}}`, command), http.StatusAccepted)
		var task struct {
			ID string `json:"id"`
		}
		claimed := post("/claim", workerToken, fmt.Sprintf(`{"commands":[%q]}`, command), http.StatusOK)
		if err := json.Unmarshal([]byte(claimed), &task); err != nil {
			t.Fatal(err)
		}
		post("/"+task.ID+"/result", workerToken, `{"status":"COMPLETED"}`, http.StatusOK)
	}

	got := metric.Scrape(t, b.url)
	want := []string{"REPORT_0", "REPORT_1", "_other"}
	for _, name := range []string{"codeq_task_created_total", "codeq_task_claimed_total", "codeq_task_completed_total", "codeq_task_processing_latency_seconds_count"} {
		if commands := got.Values(name, "command"); !slices.Equal(commands, want) {
			t.Errorf("%s has the commands %q, want %q", name, commands, want)
		}
		if all, other := got.Total(name, nil), got.Total(name, map[string]string{"command": "_other"}); all != 5 || other != 3 {
			t.Errorf("%s counts %v tasks, %v of them under _other; want 5 and 3", name, all, other)
		}
	}
	for series := range got {
		if strings.Contains(series, `command="REPORT_4"`) && !strings.HasPrefix(series, "codeq_queue_depth") {
			t.Errorf("a command beyond the bound has a series of its own: %s", series)
		}
	}
	if folded := got.Total("codeq_metrics_folded_total", map[string]string{"label": "command"}); folded < 3*3 {
		t.Errorf("codeq_metrics_folded_total is %v after three commands too many", folded)
	}
	if status := b.stop(); status != 0 {
		t.Errorf("exit status %d after SIGTERM", status)
	}
}
