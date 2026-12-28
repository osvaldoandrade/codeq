//go:build bench

package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// TestRaftBench_AnswersWithoutACommit measures what a leader pays for an
// answer that needs no commit (#884, ADR 0028): a create that joins a waiting
// task and the replay of an idempotency key, one at a time and 64 at once,
// beside a create that commits. Three nodes on the loopback interface.
//
//	go test -tags=bench -v -run TestRaftBench_AnswersWithoutACommit -count=1 ./internal/bootstrap/server
//
// It prints figures and fails only when an answer is wrong. On a build
// without the confirmation the rounds are zero, which is the figure before.
func TestRaftBench_AnswersWithoutACommit(t *testing.T) {
	if testing.Short() {
		t.Skip("bench is long; run without -short")
	}
	const (
		one   = 300 // requests, one after the other
		many  = 64  // clients at once
		each  = 100 // requests of each of them
		dedup = "bench-the-same-order"
		key   = "bench-the-same-request"
	)
	c := startForwardCluster(t, fwdOptions{shards: 1, httpPeers: true, base: staticForwardConfig})
	leader := c.waitLeaderOfAll(20 * time.Second)
	// The server alone: without the check of every answer against the OpenAPI
	// document that the other tests put in front of it, and over connections
	// that are kept, one for each client.
	server := httptest.NewServer(c.nodes[leader].app.Engine)
	t.Cleanup(server.Close)
	client := &http.Client{Timeout: time.Minute, Transport: &http.Transport{MaxIdleConnsPerHost: many, MaxConnsPerHost: many}}
	t.Cleanup(client.CloseIdleConnections)
	create := func(more map[string]any) (id string, err error) {
		body := map[string]any{keyCommand: "BENCH_ANSWERS", keyPayload: map[string]any{"k": "v"}}
		maps.Copy(body, more)
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPost, server.URL+pathTasks, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+fwdToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		var task struct {
			ID string `json:"id"`
		}
		if answer, _ := io.ReadAll(resp.Body); resp.StatusCode != http.StatusAccepted || json.Unmarshal(answer, &task) != nil {
			return "", fmt.Errorf("%d %s", resp.StatusCode, answer)
		}
		return task.ID, nil
	}
	first := func(more map[string]any) string {
		t.Helper()
		id, err := create(more)
		if err != nil {
			t.Fatalf("create %v: %v", more, err)
		}
		return id
	}
	joined := first(map[string]any{"deduplicationKey": dedup})
	replayed := first(map[string]any{"idempotencyKey": key})

	// timed sends n requests from each of clients and returns how long each
	// took, sorted, and how long all of them took together.
	timed := func(clients, n int, more map[string]any, want string) ([]time.Duration, time.Duration) {
		took := make([]time.Duration, clients*n)
		var wg sync.WaitGroup
		started := time.Now()
		for client := range clients {
			wg.Go(func() {
				for i := range n {
					begin := time.Now()
					id, err := create(more)
					took[client*n+i] = time.Since(begin)
					if err != nil || want != "" && id != want {
						t.Errorf("answered with task %q and %v, want 202 with task %q", id, err, want)
						return
					}
				}
			})
		}
		wg.Wait()
		all := time.Since(started)
		slices.Sort(took)
		return took, all
	}
	report := func(what string, clients, n int, more map[string]any, want string) {
		rounds, waits := leadershipRounds(), leadershipWaits()
		took, all := timed(clients, n, more, want)
		rounds, waits = leadershipRounds()-rounds, leadershipWaits()-waits
		requests := clients * n
		shared := "none waited for a round"
		if rounds > 0 {
			shared = fmt.Sprintf("%.1f answers a round", float64(waits)/float64(rounds))
		}
		t.Logf("%-46s %5d requests, %2d at once: p50 %8s  p99 %8s  %7.0f/s  rounds %5.0f (%s)",
			what, requests, clients, took[len(took)/2].Round(10*time.Microsecond), took[len(took)*99/100].Round(10*time.Microsecond),
			float64(requests)/all.Seconds(), rounds, shared)
	}

	timed(many, 5, nil, "") // open the connections and warm the caches
	report("a create that commits", 1, one, nil, "")
	report("a create that joins a waiting task", 1, one, map[string]any{"deduplicationKey": dedup}, joined)
	report("the replay of an idempotency key", 1, one, map[string]any{"idempotencyKey": key}, replayed)
	report("a create that commits", many, each, nil, "")
	report("a create that joins a waiting task", many, each, map[string]any{"deduplicationKey": dedup}, joined)
	report("the replay of an idempotency key", many, each, map[string]any{"idempotencyKey": key}, replayed)
}

// leadershipRounds returns how often the nodes of this process have asked a
// majority, and leadershipWaits how many answers waited for it. Both are 0 on
// a build that has no such counters.
func leadershipRounds() float64 { return counterSum("codeq_leadership_rounds_total") }
func leadershipWaits() float64  { return counterSum("codeq_leadership_waits_total") }

func counterSum(name string) float64 {
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		return 0
	}
	sum := 0.0
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			// A metric that is no counter has none, and its value is 0.
			sum += metric.GetCounter().GetValue()
		}
	}
	return sum
}
