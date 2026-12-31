package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/services"
	"github.com/osvaldoandrade/codeq/internal/testutil/openapi"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	_ "github.com/osvaldoandrade/codeq/pkg/auth/static"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// longestWait is the most that ?waitSeconds gives a request, in seconds.
const longestWait = 60

// lookedResults counts how often the server reads the result of each task: once for a
// request that it answers at once, and again and again for one that it holds.
type lookedResults struct {
	services.ResultsService
	mu    sync.Mutex
	looks map[string]int
}

func (r *lookedResults) Get(ctx context.Context, id string) (*domain.ResultRecord, *domain.Task, error) {
	rec, task, err := r.ResultsService.Get(ctx, id)
	r.mu.Lock()
	r.looks[id]++
	r.mu.Unlock()
	return rec, task, err
}

// of returns how often the server has read the result of a task.
func (r *lookedResults) of(id string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.looks[id]
}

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
// No case measures an answer against a bound of the clock of the machine. A result arrives
// after the server has looked for it in vain, which is an order of events. A request that
// is not held is read once by the server, which is a count. How long exactly a request is
// held is in TestGetResultLongPollVisibility of the controller, by a clock of its own.
func TestLongPollGetResult_E2E(t *testing.T) {
	server, looks := startLongPollServer(t)

	t.Run("waiter receives result mid-flight", func(t *testing.T) {
		id := createTaskNoHook(t, server.URL)
		claimTaskByID(t, server.URL, id)

		answered := make(chan resultAnswer, 1)
		go func() { answered <- askForResult(server.URL, id, longestWait) }()
		// The request waits now: the server has looked for the result and found none.
		wait.Until(t, wait.DefaultTimeout, "the server to look for the result", func() bool { return looks.of(id) > 0 })
		done := map[string]any{"status": "COMPLETED", "result": map[string]any{"ok": true}}
		if status, raw := doJSON(t, context.Background(), http.MethodPost, server.URL+"/v1/codeq/tasks/"+id+"/result", "dev-token", done, nil); status != http.StatusOK {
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
		id := createTaskNoHook(t, server.URL)
		claimTaskByID(t, server.URL, id) // task is IN_PROGRESS, no result.

		start := time.Now()
		got := askForResult(server.URL, id, 1)
		elapsed := time.Since(start)
		if got.err != nil || got.status != http.StatusNotFound || !strings.Contains(got.body, `"error":"not_found"`) {
			t.Fatalf("long-poll: %d %s, %v; want 404 not_found when the time is up", got.status, got.body, got.err)
		}
		// The request began before the server counted its second, so no machine is too
		// slow for this bound.
		if elapsed < time.Second {
			t.Errorf("answered after %v, before the second that the request gave was over", elapsed)
		}
		// It looked once more when the time was up.
		if n := looks.of(id); n < 2 {
			t.Errorf("the server looked for the result %d times, want once at the beginning and once at the end", n)
		}
	})

	t.Run("missing task short-circuits long-poll", func(t *testing.T) {
		const missing = "does-not-exist"
		got := askForResult(server.URL, missing, longestWait)
		if got.err != nil || got.status != http.StatusNotFound || !strings.Contains(got.body, `"error":"task_not_found"`) {
			t.Fatalf("long-poll: %d %s, %v; want 404 task_not_found", got.status, got.body, got.err)
		}
		// The answer is that of the first look. A server that held the request would have
		// looked again, ten times a second and when the time was up.
		if n := looks.of(missing); n > 1 {
			t.Errorf("the server looked for the task %d times: it held a request about a task that is not there", n)
		}
	})
}

// startLongPollServer starts a server, and returns it with the count of how often it
// reads the result of each task.
func startLongPollServer(t *testing.T) (*httptest.Server, *lookedResults) {
	t.Helper()
	dir := t.TempDir()
	pcfg, _ := json.Marshal(map[string]any{"path": dir})

	cfg := &config.Config{
		Port:                            0,
		Timezone:                        "UTC",
		LogLevel:                        "error",
		LogFormat:                       "json",
		Env:                             "dev",
		DefaultLeaseSeconds:             60,
		RequeueInspectLimit:             50,
		MaxAttemptsDefault:              5,
		BackoffPolicy:                   "fixed",
		BackoffBaseSeconds:              1,
		BackoffMaxSeconds:               3,
		WebhookHmacSecret:               "secret",
		WorkerAudience:                  "codeq-worker",
		ResultWebhookMaxAttempts:        1,
		ResultWebhookBaseBackoffSeconds: 1,
		ResultWebhookMaxBackoffSeconds:  2,
		ProducerAuthProvider:            "static",
		ProducerAuthConfig:              json.RawMessage(`{"token":"dev-token","subject":"producer-dev","email":"dev@codeq.local","raw":{"role":"ADMIN","tenantId":"dev-tenant"}}`),
		WorkerAuthProvider:              "static",
		WorkerAuthConfig:                json.RawMessage(`{"token":"dev-token","subject":"worker-dev","scopes":["codeq:claim","codeq:heartbeat","codeq:abandon","codeq:nack","codeq:result"],"eventTypes":["*"],"raw":{"tenantId":"dev-tenant"}}`),
		PersistenceProvider:             "pebble",
		PersistenceConfig:               pcfg,
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}

	app, err := NewApplication(cfg)
	if err != nil {
		t.Fatalf("NewApplication: %v", err)
	}
	t.Cleanup(func() {
		if app.TracingShutdown != nil {
			_ = app.TracingShutdown(context.Background())
		}
	})
	looks := &lookedResults{ResultsService: app.Results, looks: map[string]int{}}
	app.Results = looks
	SetupMappings(app)
	srv := httptest.NewServer(openapi.Check(t, app.Engine))
	t.Cleanup(srv.Close)
	return srv, looks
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
