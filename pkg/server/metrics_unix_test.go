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
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// post sends one request about tasks and returns the answer.
func post(t *testing.T, b *startedBinary, path, token, body string, want int) string {
	t.Helper()
	status, answer, err := tryCall(http.MethodPost, b.url+"/v1/codeq/tasks"+path, token, body)
	if err != nil || status != want {
		t.Fatalf("POST %s: status %d, %v: %s", path, status, err, answer)
	}
	return answer
}

// work claims a task of a command and completes it.
func work(t *testing.T, b *startedBinary, command string) {
	t.Helper()
	var task struct {
		ID string `json:"id"`
	}
	claimed := post(t, b, "/claim", workerToken, fmt.Sprintf(`{"commands":[%q]}`, command), http.StatusOK)
	if err := json.Unmarshal([]byte(claimed), &task); err != nil {
		t.Fatal(err)
	}
	post(t, b, "/"+task.ID+"/result", workerToken, `{"status":"COMPLETED"}`, http.StatusOK)
}

// Clients make up commands. A server gives series of their own to some of them
// and counts all others together, so nobody can fill its memory with them.
func TestTheCommandsInTheMetricsAreBounded(t *testing.T) {
	b := startBinary(t, logFile(t, "info", "json"), map[string]string{"METRICS_MAX_SERIES": "2"})
	for i := range 5 {
		command := fmt.Sprintf("REPORT_%d", i)
		post(t, b, "", producerToken, fmt.Sprintf(`{"command":%q,"payload":{}}`, command), http.StatusAccepted)
		work(t, b, command)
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
		if strings.Contains(series, `command="REPORT_4"`) {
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

// The gauges of the queues tell the tenants apart when the operator wants that, and
// no more of them than the bound allows. The others count together, until there is
// room for them.
func TestTheGaugesOfTheQueuesCanTellTenantsApart(t *testing.T) {
	const command, gauge = "REPORT", "codeq_queue_tasks"
	producer := func(tenant, token string) string {
		return fmt.Sprintf(`{"type":"static","config":{"token":%q,"subject":"producer","raw":{"tenantId":%q}}}`, token, tenant)
	}
	b := startBinary(t, logFile(t, "info", "json"), map[string]string{
		"METRICS_TENANT_LABEL": "true", "METRICS_MAX_SERIES": "2", "METRICS_SAMPLE_INTERVAL_SECONDS": "1",
		"PRODUCER_AUTH_PROVIDER": "multi",
		"PRODUCER_AUTH_CONFIG":   `{"providers":[` + producer("acme", "a") + `,` + producer("globex", "g") + `,` + producer("initech", "i") + `]}`,
	})
	var got metric.Samples
	expectTenants := func(when string, want ...string) {
		t.Helper()
		wait.Until(t, runTimeout, fmt.Sprintf("the tenants %q %s", want, when), func() bool {
			got = metric.Scrape(t, b.url)
			return slices.Equal(got.Values(gauge, "tenant"), want) && got.Total(gauge, map[string]string{"command": command, "state": "ready"}) == float64(len(want))
		})
	}
	for i, token := range []string{"a", "g", "i"} {
		post(t, b, "", token, fmt.Sprintf(`{"command":%q,"payload":{}}`, command), http.StatusAccepted)
		if i < 2 {
			expectTenants("in the order in which they came", []string{"acme", "globex"}[:i+1]...)
		}
	}
	expectTenants("with one too many", "_other", "acme", "globex")
	wait.Until(t, runTimeout, "the counter to say that a tenant is missing", func() bool {
		return metric.Scrape(t, b.url).Total("codeq_metrics_folded_total", map[string]string{"label": "tenant"}) > 0
	})
	work(t, b, command) // the worker is one of acme
	expectTenants("after one has gone", "globex", "initech")
}

// The keys of the store have the commands in lower case. A server that starts takes
// their names from the tasks, so that the graph of a queue goes on under its name.
func TestAQueueKeepsItsNameInTheMetricsAfterARestart(t *testing.T) {
	const command = "Render_Report"
	servers := newKillable(t, 1, "")
	servers[0].env = map[string]string{"METRICS_SAMPLE_INTERVAL_SECONDS": "1"}
	startAll(t, servers...)
	claim := fmt.Sprintf(`{"commands":[%q],"leaseSeconds":600}`, command)
	for range 2 {
		post(t, servers[0].startedBinary, "", producerToken, fmt.Sprintf(`{"command":%q,"payload":{},"concurrencyKey":"one","concurrencyLimit":1}`, command), http.StatusAccepted)
	}
	post(t, servers[0].startedBinary, "/claim", workerToken, claim, http.StatusOK)
	stopAll(t, servers...)

	startAll(t, servers...)
	b := servers[0].startedBinary
	post(t, b, "/claim", workerToken, strings.Replace(claim, command, strings.ToLower(command), 1), http.StatusNoContent)
	var got metric.Samples
	wait.Until(t, runTimeout, "the server to look at its queues", func() bool {
		got = metric.Scrape(t, b.url)
		return len(got.Values("codeq_queue_tasks", "command")) > 0
	})
	for series, want := range map[string]float64{
		`codeq_queue_tasks{command="Render_Report",state="ready"}`:       1,
		`codeq_queue_tasks{command="Render_Report",state="in_progress"}`: 1,
		`codeq_queue_inflight{command="Render_Report"}`:                  1,
		`codeq_dispatch_parked{command="Render_Report"}`:                 1,
	} {
		if got[series] != want {
			t.Errorf("%s is %v, want %v", series, got[series], want)
		}
	}
	for series := range got {
		if strings.Contains(series, strings.ToLower(command)) {
			t.Errorf("the queue has a second name in %s", series)
		}
	}
	stopAll(t, servers...)
}
