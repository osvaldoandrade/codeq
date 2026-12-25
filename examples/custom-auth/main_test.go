package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/server"
)

const (
	producerKey = "producer-key"
	workerKey   = "worker-key"

	producerKeys = `{"keys":{"producer-key":{"subject":"billing","tenant":"acme","scopes":["codeq:admin"]}}}`
	workerKeys   = `{"keys":{"worker-key":{"subject":"renderer","tenant":"acme","scopes":["codeq:claim","codeq:result"],"eventTypes":["RENDER"]}}}`

	startTimeout = 30 * time.Second
)

// client keeps its connections open between requests, so the test uses a
// few local ports however often it polls.
var client = &http.Client{
	Timeout:   10 * time.Second,
	Transport: &http.Transport{MaxIdleConnsPerHost: 4, IdleConnTimeout: 30 * time.Second},
}

// exampleConfig is a single node on a temporary data directory that
// authenticates producers and workers with the example's provider.
func exampleConfig(t *testing.T, port int) *config.Config {
	t.Helper()
	persistence, err := json.Marshal(map[string]string{"path": filepath.Join(t.TempDir(), "pebble")})
	if err != nil {
		t.Fatalf("persistence config: %v", err)
	}
	return &config.Config{
		Port:                               port,
		Timezone:                           "UTC",
		LogLevel:                           "error",
		LogFormat:                          "json",
		Env:                                "prod",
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
		ProducerAuthProvider:               providerName,
		ProducerAuthConfig:                 json.RawMessage(producerKeys),
		WorkerAuthProvider:                 providerName,
		WorkerAuthConfig:                   json.RawMessage(workerKeys),
		PersistenceProvider:                "pebble",
		PersistenceConfig:                  persistence,
	}
}

// freePort returns a port nothing listens on. Another process can take it
// before the server binds it; startExample tries again when that happens.
func freePort(t *testing.T) int {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer lis.Close()
	return lis.Addr().(*net.TCPAddr).Port
}

// startExample runs the example on a free port and returns its base URL
// once /metrics answers, with the function that stops it.
func startExample(t *testing.T) (baseURL string, stop func() error) {
	t.Helper()
	register()
	for attempt := 1; ; attempt++ {
		port := freePort(t)
		cfg := exampleConfig(t, port)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- server.Run(ctx, server.WithConfig(cfg)) }()

		baseURL = fmt.Sprintf("http://127.0.0.1:%d", port)
		err := waitForMetrics(baseURL, done)
		if err == nil {
			// stop is called by the test and again by the cleanup, which
			// covers a test that fails before it gets there.
			stop = sync.OnceValue(func() error {
				cancel()
				select {
				case err := <-done:
					return err
				case <-time.After(startTimeout):
					return errors.New("the example did not stop")
				}
			})
			t.Cleanup(func() { _ = stop() })
			return baseURL, stop
		}
		cancel()
		if !errors.Is(err, syscall.EADDRINUSE) || attempt == 5 {
			t.Fatalf("start the example (attempt %d): %v", attempt, err)
		}
	}
}

// waitForMetrics polls /metrics until it answers 200. It returns the error
// of the example if the example returns first.
func waitForMetrics(baseURL string, done <-chan error) error {
	deadline := time.Now().Add(startTimeout)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			if err == nil {
				err = errors.New("the example returned before it was stopped")
			}
			return err
		default:
		}
		if status, _, err := request(http.MethodGet, baseURL+"/metrics", "", ""); err == nil && status == http.StatusOK {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return fmt.Errorf("/metrics did not answer 200 within %s", startTimeout)
}

func request(method, url, key, body string) (int, string, error) {
	req, err := http.NewRequestWithContext(context.Background(), method, url, strings.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw), err
}

// mustRequest is request for a call that must reach the server.
func mustRequest(t *testing.T, method, url, key, body string) (int, string) {
	t.Helper()
	status, answer, err := request(method, url, key, body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	return status, answer
}

func TestTheExampleServesAndAuthenticatesWithItsProvider(t *testing.T) {
	baseURL, stop := startExample(t)

	if status, _ := mustRequest(t, http.MethodGet, baseURL+"/metrics", "", ""); status != http.StatusOK {
		t.Fatalf("GET /metrics: status %d, want 200", status)
	}

	// A producer key creates a task in its tenant; an unknown key and a
	// missing one are refused.
	create := `{"command":"RENDER","payload":{"frame":1}}`
	status, answer := mustRequest(t, http.MethodPost, baseURL+"/v1/codeq/tasks", producerKey, create)
	if status != http.StatusAccepted {
		t.Fatalf("create with the producer key: status %d, body %s; want 202", status, answer)
	}
	var task struct {
		ID       string `json:"id"`
		TenantID string `json:"tenantId"`
	}
	if err := json.Unmarshal([]byte(answer), &task); err != nil || task.ID == "" {
		t.Fatalf("create: no task id in %s (%v)", answer, err)
	}
	if task.TenantID != "acme" {
		t.Errorf("the task is in tenant %q, want the tenant of the key, acme", task.TenantID)
	}
	for name, key := range map[string]string{"an unknown key": "not-a-key", "no key": "", "a worker key": workerKey} {
		if status, answer := mustRequest(t, http.MethodPost, baseURL+"/v1/codeq/tasks", key, create); status != http.StatusUnauthorized {
			t.Errorf("create with %s: status %d, body %s; want 401", name, status, answer)
		}
	}

	// The producer key carries codeq:admin, so the admin routes accept it.
	if status, answer := mustRequest(t, http.MethodGet, baseURL+"/v1/codeq/admin/queues/RENDER", producerKey, ""); status != http.StatusOK {
		t.Errorf("queue stats with the admin scope: status %d, body %s; want 200", status, answer)
	}

	// The worker key claims the task: same tenant, a command it is allowed.
	claim := `{"commands":["RENDER"],"leaseSeconds":30,"waitSeconds":0}`
	status, answer = mustRequest(t, http.MethodPost, baseURL+"/v1/codeq/tasks/claim", workerKey, claim)
	if status != http.StatusOK || !strings.Contains(answer, task.ID) {
		t.Fatalf("claim with the worker key: status %d, body %s; want 200 with task %s", status, answer, task.ID)
	}
	if status, answer := mustRequest(t, http.MethodPost, baseURL+"/v1/codeq/tasks/claim", producerKey, claim); status != http.StatusUnauthorized {
		t.Errorf("claim with a producer key: status %d, body %s; want 401", status, answer)
	}

	if err := stop(); err != nil {
		t.Fatalf("the example returned %v when stopped, want nil", err)
	}
}

// The provider is compiled into the program, so the program can check a
// configuration that selects it. The keys are secrets, although this provider
// has them in the place of a name.
func TestTheExampleChecksItsConfiguration(t *testing.T) {
	register()
	cfg := exampleConfig(t, 0)
	var out strings.Builder
	if err := server.Validate(&out, server.WithConfig(cfg)); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if !strings.Contains(out.String(), "producerAuthProvider: "+providerName) || strings.Contains(out.String(), producerKey) {
		t.Errorf("want the provider and none of its keys:\n%s", out.String())
	}
	cfg.WorkerAuthConfig = json.RawMessage(`{"keys":{}}`)
	if err := server.Validate(io.Discard, server.WithConfig(cfg)); err == nil || !strings.Contains(err.Error(), "no keys configured") {
		t.Errorf("Validate = %v, want the error of the provider", err)
	}
}

func TestTheProviderRefusesAConfigurationItCannotServe(t *testing.T) {
	for name, raw := range map[string]string{
		"not JSON":   `{"keys":`,
		"no keys":    `{"keys":{}}`,
		"empty key":  `{"keys":{"":{"subject":"billing","tenant":"acme"}}}`,
		"no subject": `{"keys":{"k":{"tenant":"acme"}}}`,
		"no tenant":  `{"keys":{"k":{"subject":"billing"}}}`,
	} {
		if v, err := newAPIKeyValidator(json.RawMessage(raw)); err == nil {
			t.Errorf("%s: got a validator %+v, want an error", name, v)
		}
	}
}
