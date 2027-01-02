package tasks

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/conformance/node"
	"github.com/osvaldoandrade/codeq/conformance/suite"
)

// longestWait is the most that ?waitSeconds gives a request, in seconds.
const longestWait = 60

// resultAnswer is what came back for a request that waits for a result.
type resultAnswer struct {
	status int
	body   string
	err    error
}

// askForResult asks for the result of a task and gives the server waitSeconds to have one.
// The client itself gives up when half of the longest wait is over. That is far more than
// an answer takes on any machine, and less than a server takes that holds a request with
// the longest wait to its end.
func askForResult(base, id string, waitSeconds int) resultAnswer {
	ctx, cancel := context.WithTimeout(context.Background(), longestWait*time.Second/2)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v1/codeq/tasks/"+id+"/result?waitSeconds="+strconv.Itoa(waitSeconds), nil)
	if err != nil {
		return resultAnswer{err: err}
	}
	req.Header.Set("Authorization", "Bearer dev-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return resultAnswer{err: err}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return resultAnswer{status: resp.StatusCode, body: string(body), err: err}
}

// TestLongPollGetResult_E2E: GET /v1/codeq/tasks/:id/result?waitSeconds=N holds a request
// until the task has its result or the time is up, and holds none for a task that is not
// there.
//
// No case measures an answer against a bound of the clock of the machine: one that came too
// late would find that the client has given up. How often the server looks for the result
// meanwhile is not to be seen from here.
func TestLongPollGetResult_E2E(t *testing.T) {
	t.Parallel()
	server := startLongPollServer(t)

	t.Run("waiter receives result mid-flight", func(t *testing.T) {
		id := createTaskNoHook(t, server.URL())
		suite.ClaimTaskByID(t, server.URL(), id)

		answered := make(chan resultAnswer, 1)
		go func() { answered <- askForResult(server.URL(), id, longestWait) }()
		done := map[string]any{"status": "COMPLETED", "result": map[string]any{"ok": true}}
		if status, raw := suite.DoJSON(t, context.Background(), http.MethodPost, server.URL()+"/v1/codeq/tasks/"+id+"/result", "dev-token", done, nil); status != http.StatusOK {
			t.Fatalf("submit: %d %s", status, raw)
		}

		// The server has a minute for this request. An answer that came only then would
		// find that the client has given up.
		got := <-answered
		if got.err != nil || got.status != http.StatusOK {
			t.Fatalf("long-poll: %d %s, %v; want 200 as soon as the result is there", got.status, got.body, got.err)
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(got.body), &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		rec, _ := out["result"].(map[string]any)
		if rec == nil || rec["status"] != "COMPLETED" {
			t.Errorf("unexpected result payload: %+v", out)
		}
	})

	t.Run("waiter times out when result never arrives", func(t *testing.T) {
		id := createTaskNoHook(t, server.URL())
		suite.ClaimTaskByID(t, server.URL(), id) // task is IN_PROGRESS, no result.

		start := time.Now()
		got := askForResult(server.URL(), id, 1)
		elapsed := time.Since(start)
		if got.err != nil || got.status != http.StatusNotFound || !strings.Contains(got.body, `"error":"not_found"`) {
			t.Fatalf("long-poll: %d %s, %v; want 404 not_found when the time is up", got.status, got.body, got.err)
		}
		// The request began before the server counted its second, so no machine is too
		// slow for this bound.
		if elapsed < time.Second {
			t.Errorf("answered after %v, before the second that the request gave was over", elapsed)
		}
	})

	t.Run("missing task short-circuits long-poll", func(t *testing.T) {
		const missing = "does-not-exist"
		got := askForResult(server.URL(), missing, longestWait)
		if got.err != nil || got.status != http.StatusNotFound || !strings.Contains(got.body, `"error":"task_not_found"`) {
			t.Fatalf("long-poll: %d %s, %v; want 404 task_not_found", got.status, got.body, got.err)
		}
	})
}

func startLongPollServer(t *testing.T) *node.Node {
	t.Helper()
	dir := t.TempDir()
	pcfg, _ := json.Marshal(map[string]any{"path": dir})

	cfg := node.Basic(t.TempDir() + "/pebble")
	cfg.PersistenceConfig = pcfg
	srv := suite.StartWith(t, cfg)
	return srv
}

func createTaskNoHook(t *testing.T, base string) string {
	t.Helper()
	body := `{"command":"GENERATE_MASTER","payload":{"k":"v"},"priority":5}`
	req, _ := http.NewRequest(http.MethodPost, base+"/v1/codeq/tasks", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer dev-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("create task: expected 202, got %d", resp.StatusCode)
	}
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	id, _ := out["id"].(string)
	if id == "" {
		t.Fatalf("create task: no id in response: %+v", out)
	}
	return id
}
