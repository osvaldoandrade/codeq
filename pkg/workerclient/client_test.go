package workerclient_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/bootstrap/server"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	_ "github.com/osvaldoandrade/codeq/pkg/auth/static"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

// freePort returns an OS-assigned ephemeral port.
func freePort(t *testing.T) int {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := lis.Addr().(*net.TCPAddr).Port
	_ = lis.Close()
	return port
}

// fixture spins up a fresh codeq Application with Pebble + worker
// streaming enabled and returns the HTTP endpoint (for producing) and
// the gRPC stream endpoint (for the client under test).
type fixture struct {
	httpURL    string
	streamAddr string
	stop       func()
}

func newFixture(t *testing.T, change ...func(*config.Config)) *fixture {
	t.Helper()
	streamPort := freePort(t)
	streamAddr := fmt.Sprintf("127.0.0.1:%d", streamPort)

	cfg := &config.Config{
		Port:                               0,
		Timezone:                           "UTC",
		LogLevel:                           "error",
		LogFormat:                          "json",
		Env:                                "dev",
		DefaultLeaseSeconds:                60,
		RequeueInspectLimit:                50,
		LocalArtifactsDir:                  t.TempDir(),
		MaxAttemptsDefault:                 5,
		BackoffPolicy:                      "fixed",
		BackoffBaseSeconds:                 1,
		BackoffMaxSeconds:                  3,
		WebhookHmacSecret:                  "secret",
		WorkerAudience:                     "codeq-worker",
		SubscriptionMinIntervalSeconds:     5,
		SubscriptionCleanupIntervalSeconds: 60,
		ResultWebhookMaxAttempts:           3,
		ResultWebhookBaseBackoffSeconds:    1,
		ResultWebhookMaxBackoffSeconds:     2,
		ProducerAuthProvider:               "static",
		ProducerAuthConfig:                 json.RawMessage(`{"token":"dev-token","subject":"producer-dev","email":"dev@codeq.local","raw":{"role":"ADMIN","tenantId":"dev-tenant"}}`),
		WorkerAuthProvider:                 "static",
		WorkerAuthConfig:                   json.RawMessage(`{"token":"dev-token","subject":"worker-dev","scopes":["codeq:claim","codeq:heartbeat","codeq:abandon","codeq:nack","codeq:result","codeq:subscribe"],"eventTypes":["*"],"raw":{"tenantId":"dev-tenant"}}`),
		PersistenceProvider:                "pebble",
		PersistenceConfig:                  json.RawMessage(fmt.Sprintf(`{"path":"%s"}`, t.TempDir())),
		WorkerStreamAddr:                   streamAddr,
	}
	for _, apply := range change {
		apply(cfg)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("validate cfg: %v", err)
	}
	a, err := server.NewApplication(cfg)
	if err != nil {
		t.Fatalf("NewApplication: %v", err)
	}
	server.SetupMappings(a)

	httpSrv := httptest.NewServer(a.Engine)

	wait.Listening(t, streamAddr)

	return &fixture{
		httpURL:    httpSrv.URL,
		streamAddr: streamAddr,
		stop: func() {
			httpSrv.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = a.TracingShutdown(ctx)
		},
	}
}

func (f *fixture) enqueue(t *testing.T, body string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, f.httpURL+"/v1/codeq/tasks", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer dev-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /tasks: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST /tasks status=%d", resp.StatusCode)
	}
}

// call sends a request to the HTTP API and returns the status and the task in the
// answer.
func (f *fixture) call(t *testing.T, method, path, body string) (int, domain.Task) {
	t.Helper()
	req, err := http.NewRequest(method, f.httpURL+"/v1/codeq/tasks"+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer dev-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	var task domain.Task
	if err := json.NewDecoder(resp.Body).Decode(&task); err != nil {
		t.Fatalf("%s %s: %d: %v", method, path, resp.StatusCode, err)
	}
	return resp.StatusCode, task
}

func TestClient_RunCompletedHappyPath(t *testing.T) {
	f := newFixture(t)
	defer f.stop()

	f.enqueue(t, `{"command":"GENERATE_MASTER","payload":{"k":"v"},"priority":1}`)

	c, err := workerclient.New(workerclient.Config{
		Addr:         f.streamAddr,
		Token:        "dev-token",
		Commands:     []string{"GENERATE_MASTER"},
		Concurrency:  1,
		LeaseSeconds: 60,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Close()

	var got atomic.Pointer[workerclient.Task]
	done := make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	go func() {
		_ = c.Run(ctx, func(_ context.Context, task workerclient.Task) workerclient.Result {
			tCopy := task
			got.Store(&tCopy)
			close(done)
			return workerclient.Completed(map[string]any{"ok": true})
		})
	}()

	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("handler never invoked")
	}

	tk := got.Load()
	if tk == nil {
		t.Fatal("handler invoked with nil task")
	}
	if tk.Command != "GENERATE_MASTER" {
		t.Errorf("Command=%q, want GENERATE_MASTER", tk.Command)
	}
	if tk.TenantID != "dev-tenant" {
		t.Errorf("TenantID=%q, want dev-tenant", tk.TenantID)
	}
	if len(tk.Payload) == 0 || !strings.Contains(string(tk.Payload), `"k":"v"`) {
		t.Errorf("Payload=%q, want JSON with k:v", string(tk.Payload))
	}
	if tk.Priority != 1 {
		t.Errorf("Priority=%d, want 1", tk.Priority)
	}
}

func TestClient_RunFailedAndNackAndAbandon(t *testing.T) {
	f := newFixture(t)
	defer f.stop()

	// Three tasks, three different dispositions.
	for i := range 3 {
		f.enqueue(t, fmt.Sprintf(`{"command":"GENERATE_MASTER","payload":{"i":%d}}`, i))
	}

	c, err := workerclient.New(workerclient.Config{
		Addr:         f.streamAddr,
		Token:        "dev-token",
		Commands:     []string{"GENERATE_MASTER"},
		Concurrency:  3,
		LeaseSeconds: 60,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Close()

	var (
		mu       sync.Mutex
		seen     []int
		expected = 3
		doneCh   = make(chan struct{})
	)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()

	go func() {
		_ = c.Run(ctx, func(_ context.Context, task workerclient.Task) workerclient.Result {
			var raw map[string]any
			_ = json.Unmarshal(task.Payload, &raw)
			i, _ := raw["i"].(float64)
			mu.Lock()
			seen = append(seen, int(i))
			if len(seen) == expected {
				select {
				case <-doneCh:
				default:
					close(doneCh)
				}
			}
			mu.Unlock()
			switch int(i) {
			case 0:
				return workerclient.Completed(nil)
			case 1:
				return workerclient.Failed("intentional")
			case 2:
				return workerclient.Nack(1, "retry")
			}
			return workerclient.Abandon()
		})
	}()

	select {
	case <-doneCh:
	case <-ctx.Done():
		t.Fatalf("only %d/%d tasks processed before timeout", len(seen), expected)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seen) != expected {
		t.Fatalf("seen=%v, want %d entries", seen, expected)
	}
}

// TestClient_RunDefer: a deferred delivery does not count. The handler sees
// the task again with the same attempt and one more deferral, alone and in a
// batch.
func TestClient_RunDefer(t *testing.T) {
	for _, batchSize := range []int{1, 4} {
		t.Run(fmt.Sprintf("batch size %d", batchSize), func(t *testing.T) {
			f := newFixture(t)
			defer f.stop()
			// The second task makes the first one arrive in a batch.
			f.enqueue(t, `{"command":"GENERATE_MASTER","payload":"deferred","priority":5,"maxAttempts":1,"maxDeferrals":9}`)
			f.enqueue(t, `{"command":"GENERATE_MASTER","payload":"other"}`)

			c, err := workerclient.New(workerclient.Config{
				Addr: f.streamAddr, Token: "dev-token", Commands: []string{"GENERATE_MASTER"}, BatchSize: batchSize, LeaseSeconds: 60,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			defer c.Close()
			ctx, cancel := context.WithTimeout(context.Background(), wait.DefaultTimeout)
			defer cancel()

			const deferrals = 3
			deliveries := make(chan workerclient.Task, 16)
			go func() {
				_ = c.Run(ctx, func(_ context.Context, task workerclient.Task) workerclient.Result {
					if !strings.Contains(string(task.Payload), "deferred") {
						return workerclient.Completed(nil)
					}
					deliveries <- task
					if task.Deferrals < deferrals {
						return workerclient.Defer(-1, "no room yet")
					}
					return workerclient.Completed(nil)
				})
			}()
			for i := range deferrals + 1 {
				select {
				case task := <-deliveries:
					if task.Attempts != 1 || task.MaxAttempts != 1 || task.Deferrals != i || task.MaxDeferrals != 9 {
						t.Fatalf("delivery %d: %+v; want attempt 1 of 1 and %d deferrals of 9", i+1, task, i)
					}
				case <-ctx.Done():
					t.Fatalf("delivery %d never came", i+1)
				}
			}
		})
	}
}

// TestClient_RunStopsACancelledTask: the context of the handler ends as soon as
// somebody cancels its task, with the reason as its cause, and Cancelled ends the
// task. Another task of the same batch is not touched.
func TestClient_RunStopsACancelledTask(t *testing.T) {
	for _, batchSize := range []int{1, 4} {
		t.Run(fmt.Sprintf("batch size %d", batchSize), func(t *testing.T) {
			f := newFixture(t)
			defer f.stop()
			f.enqueue(t, `{"command":"GENERATE_MASTER","payload":"runs until it is stopped","taskId":"stopped","priority":5}`)
			f.enqueue(t, `{"command":"GENERATE_MASTER","payload":"other","taskId":"other"}`)

			c, err := workerclient.New(workerclient.Config{
				Addr: f.streamAddr, Token: "dev-token", Commands: []string{"GENERATE_MASTER"}, BatchSize: batchSize, LeaseSeconds: 60,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			defer c.Close()
			ctx, cancel := context.WithTimeout(context.Background(), wait.DefaultTimeout)
			defer cancel()

			started, cause := make(chan struct{}, 1), make(chan error, 1)
			go func() {
				_ = c.Run(ctx, func(ctx context.Context, task workerclient.Task) workerclient.Result {
					if task.ID != "stopped" {
						return workerclient.Completed(map[string]any{"ok": true})
					}
					started <- struct{}{}
					<-ctx.Done()
					cause <- context.Cause(ctx)
					if errors.Is(context.Cause(ctx), workerclient.ErrCancelRequested) {
						return workerclient.Cancelled()
					}
					return workerclient.Abandon()
				})
			}()
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("the task was not delivered")
			}
			if status, task := f.call(t, http.MethodPost, "/stopped/cancel", `{"reason":"the user closed the export"}`); status != http.StatusOK || task.Status != domain.StatusInProgress {
				t.Fatalf("cancel: %d %+v", status, task)
			}
			if err := <-cause; !errors.Is(err, workerclient.ErrCancelRequested) || !strings.Contains(err.Error(), "the user closed the export") {
				t.Fatalf("the context of the handler ended with %v", err)
			}
			for id, want := range map[string]domain.TaskStatus{"stopped": domain.StatusCancelled, "other": domain.StatusCompleted} {
				var task domain.Task
				wait.Until(t, wait.DefaultTimeout, "task "+id+" to end", func() bool {
					_, task = f.call(t, http.MethodGet, "/"+id, "")
					return task.Status.Finished()
				})
				if task.Status != want || (want == domain.StatusCancelled) != (task.Error == "the user closed the export") {
					t.Errorf("task %s: %s with the error %q, want %s", id, task.Status, task.Error, want)
				}
			}
		})
	}
}

func TestClient_HandshakeRejectsBadToken(t *testing.T) {
	f := newFixture(t)
	defer f.stop()

	c, err := workerclient.New(workerclient.Config{
		Addr:  f.streamAddr,
		Token: "definitely-not-the-token",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	err = c.Run(ctx, func(_ context.Context, _ workerclient.Task) workerclient.Result {
		t.Fatal("handler should not run on bad token")
		return workerclient.Completed(nil)
	})
	if err == nil {
		t.Fatal("expected handshake error, got nil")
	}
}

// TestClient_RunEndsWithTheCodeOfARefusedClaim: a worker that asks for a
// command its token does not cover would wait forever, so Run returns why.
func TestClient_RunEndsWithTheCodeOfARefusedClaim(t *testing.T) {
	f := newFixture(t)
	defer f.stop()
	c, err := workerclient.New(workerclient.Config{
		Addr:        f.streamAddr,
		Token:       "dev-token",
		Commands:    []string{"cf-reserved"}, // a wildcard grant never covers it
		Concurrency: 3,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = c.Run(ctx, func(context.Context, workerclient.Task) workerclient.Result {
		t.Error("the handler ran")
		return workerclient.Abandon()
	})
	if !errors.Is(err, domain.ErrEventTypeNotAllowed) || ctx.Err() != nil {
		t.Fatalf("Run = %v, want event_type_not_allowed before the deadline", err)
	}
}

// TestClient_RunEndsWhenNothingNamesACommand: a client without Commands works on
// the ones its token names. The wildcard names none, so Run returns why.
func TestClient_RunEndsWhenNothingNamesACommand(t *testing.T) {
	f := newFixture(t)
	defer f.stop()
	c, err := workerclient.New(workerclient.Config{Addr: f.streamAddr, Token: "dev-token"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = c.Run(ctx, func(context.Context, workerclient.Task) workerclient.Result {
		t.Error("the handler ran")
		return workerclient.Abandon()
	})
	if !errors.Is(err, domain.ErrInvalidRequest) || ctx.Err() != nil {
		t.Fatalf("Run = %v, want invalid_request before the deadline", err)
	}
}

// TestClient_RunEndsWithoutTheScopeToClaim: such a worker would never get a task.
func TestClient_RunEndsWithoutTheScopeToClaim(t *testing.T) {
	f := newFixture(t, func(cfg *config.Config) {
		cfg.WorkerAuthConfig = json.RawMessage(strings.Replace(string(cfg.WorkerAuthConfig), `"codeq:claim",`, "", 1))
	})
	defer f.stop()
	c, err := workerclient.New(workerclient.Config{Addr: f.streamAddr, Token: "dev-token", Commands: []string{"GENERATE_MASTER"}, Concurrency: 3})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = c.Run(ctx, func(context.Context, workerclient.Task) workerclient.Result {
		t.Error("the handler ran")
		return workerclient.Abandon()
	})
	if !errors.Is(err, domain.ErrForbidden) || !strings.Contains(err.Error(), "codeq:claim") || ctx.Err() != nil {
		t.Fatalf("Run = %v, want forbidden and the name of the scope before the deadline", err)
	}
}

func TestClient_NewValidatesRequiredFields(t *testing.T) {
	if _, err := workerclient.New(workerclient.Config{Token: "x"}); err == nil {
		t.Error("missing Addr should error")
	}
	if _, err := workerclient.New(workerclient.Config{Addr: "x"}); err == nil {
		t.Error("missing Token should error")
	}
}

func TestClient_RunRequiresHandler(t *testing.T) {
	f := newFixture(t)
	defer f.stop()

	c, err := workerclient.New(workerclient.Config{Addr: f.streamAddr, Token: "dev-token"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Close()

	if err := c.Run(context.Background(), nil); err == nil {
		t.Error("nil handler should error")
	}
}

// TestClient_RunBatchSize drives the Phase 6 / Q2 batch path end-to-end:
// 20 tasks enqueued, BatchSize=8, Concurrency=1. The single slot should
// pull tasks in batches and submit results as ResultBatches. Test
// passes if all 20 tasks are processed within the deadline.
func TestClient_RunBatchSize(t *testing.T) {
	f := newFixture(t)
	defer f.stop()

	const n = 20
	for i := range n {
		f.enqueue(t, fmt.Sprintf(`{"command":"GENERATE_MASTER","payload":{"i":%d}}`, i))
	}

	c, err := workerclient.New(workerclient.Config{
		Addr:         f.streamAddr,
		Token:        "dev-token",
		Commands:     []string{"GENERATE_MASTER"},
		Concurrency:  1,
		BatchSize:    8,
		LeaseSeconds: 60,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Close()

	var processed atomic.Int64
	done := make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	go func() {
		_ = c.Run(ctx, func(_ context.Context, _ workerclient.Task) workerclient.Result {
			if processed.Add(1) >= n {
				select {
				case <-done:
				default:
					close(done)
				}
			}
			return workerclient.Completed(map[string]any{"ok": true})
		})
	}()

	select {
	case <-done:
	case <-ctx.Done():
		t.Fatalf("processed only %d/%d before timeout", processed.Load(), n)
	}
}
