package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	bootstrap "github.com/osvaldoandrade/codeq/internal/bootstrap/server"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

const (
	// The tokens of the static providers that testConfig names.
	producerToken = "producer-token"
	workerToken   = "worker-token"

	producerAuthConfig = `{"token":"producer-token","subject":"producer","raw":{"tenantId":"acme"}}`
	workerAuthConfig   = `{"token":"worker-token","subject":"worker","scopes":["codeq:claim","codeq:heartbeat","codeq:abandon","codeq:nack","codeq:result"],"eventTypes":["*"],"raw":{"tenantId":"acme"}}`

	// runTimeout bounds every wait for Run to listen or to return.
	runTimeout = 30 * time.Second
)

// client keeps its connections open between requests: a test polls and
// calls many times, and one connection per request would use up local ports
// on a machine that runs many suites at once. Every server a test starts
// listens on its own port, so no request rides a connection to an earlier
// server.
var client = &http.Client{
	Timeout:   15 * time.Second,
	Transport: &http.Transport{MaxIdleConnsPerHost: 4, IdleConnTimeout: 30 * time.Second},
}

// withListening hands the HTTP listener to f before the server serves on it.
func withListening(f func(net.Listener)) Option {
	return func(o *options) { o.listening = f }
}

// dataDir returns the Pebble directory that cfg names.
func dataDir(t *testing.T, cfg *config.Config) string {
	t.Helper()
	var persistence struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(cfg.PersistenceConfig, &persistence); err != nil || persistence.Path == "" {
		t.Fatalf("no data directory in %s (%v)", cfg.PersistenceConfig, err)
	}
	return persistence.Path
}

// claimAnswer is how a claim sent in the background ended.
type claimAnswer struct {
	status int
	err    error
}

// claimInBackground sends a long-poll claim as the worker holding token and
// returns the channel that receives its outcome.
func (r *running) claimInBackground(token string, waitSeconds int) <-chan claimAnswer {
	answered := make(chan claimAnswer, 1)
	go func() {
		body := fmt.Sprintf(`{"commands":["RENDER"],"leaseSeconds":30,"waitSeconds":%d}`, waitSeconds)
		status, _, err := tryCall(http.MethodPost, r.url+"/v1/codeq/tasks/claim", token, body)
		answered <- claimAnswer{status: status, err: err}
	}()
	return answered
}

// stuckRequest sends a claim whose body never ends, and returns the channel that
// receives its outcome. The handler of such a request returns when its connection
// closes. An http.Client would not notice that: it waits for its own body first.
func (r *running) stuckRequest(t *testing.T, token string) <-chan claimAnswer {
	t.Helper()
	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", r.port))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_, err = fmt.Fprintf(conn, "POST /v1/codeq/tasks/claim HTTP/1.1\r\nHost: codeq\r\nAuthorization: Bearer %s\r\n"+
		"Content-Type: application/json\r\nContent-Length: 1000\r\n\r\n{", token)
	if err != nil {
		t.Fatal(err)
	}
	answered := make(chan claimAnswer, 1)
	go func() {
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			answered <- claimAnswer{err: err}
			return
		}
		_ = resp.Body.Close()
		answered <- claimAnswer{status: resp.StatusCode}
	}()
	return answered
}

// expectCut fails unless the server has closed the connection of a request without an
// answer.
func expectCut(t *testing.T, answered <-chan claimAnswer) {
	t.Helper()
	select {
	case got := <-answered:
		if got.err == nil {
			t.Fatalf("a request that does not end has the status %d, want a closed connection", got.status)
		}
	case <-time.After(runTimeout):
		t.Fatal("a request that does not end was never cut")
	}
}

// waitingWorker is a worker validator that tells the test, on called, when a
// request of that worker has reached the server.
func waitingWorker() *tokenValidator {
	return &tokenValidator{
		token:  "w",
		called: make(chan struct{}),
		claims: auth.Claims{Subject: "worker", Scopes: []string{"codeq:claim"}, EventTypes: []string{"*"}, Raw: map[string]any{"tenantId": "acme"}},
	}
}

// reached waits until a request of the worker has reached the server.
func (v *tokenValidator) reached(t *testing.T) {
	t.Helper()
	select {
	case <-v.called:
	case <-time.After(runTimeout):
		t.Fatal("the request never reached the server")
	}
}

// testConfig is a single-node configuration on a temporary data directory
// with the static provider for producers and workers. Port 0 lets the
// system choose the port.
func testConfig(t *testing.T) *config.Config {
	t.Helper()
	persistence, err := json.Marshal(map[string]string{"path": filepath.Join(t.TempDir(), "pebble")})
	if err != nil {
		t.Fatalf("persistence config: %v", err)
	}
	return &config.Config{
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
		ResultWebhookMaxAttempts:        3,
		ResultWebhookBaseBackoffSeconds: 1,
		ResultWebhookMaxBackoffSeconds:  2,
		ProducerAuthProvider:            "static",
		ProducerAuthConfig:              json.RawMessage(producerAuthConfig),
		WorkerAuthProvider:              "static",
		WorkerAuthConfig:                json.RawMessage(workerAuthConfig),
		PersistenceProvider:             "pebble",
		PersistenceConfig:               persistence,
	}
}

// running is a Run in progress.
type running struct {
	// url is the base URL of the HTTP API.
	url string
	// port is the port the HTTP API is bound to, and bound the address: the
	// unspecified one for a listener on every interface.
	port  int
	bound net.IP

	cancel context.CancelFunc
	done   chan error
	once   sync.Once
	result error
}

// tryStart calls Run in a goroutine and returns once the HTTP API is bound,
// or with the error Run returned instead of listening.
func tryStart(t *testing.T, opts ...Option) (*running, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	bound := make(chan net.Addr, 1)
	done := make(chan error, 1)
	opts = append(opts, withListening(func(l net.Listener) { bound <- l.Addr() }))
	go func() { done <- Run(ctx, opts...) }()
	select {
	case addr := <-bound:
		port := addr.(*net.TCPAddr).Port
		r := &running{url: fmt.Sprintf("http://127.0.0.1:%d", port), port: port, bound: addr.(*net.TCPAddr).IP, cancel: cancel, done: done}
		t.Cleanup(func() { _ = r.stop(t) })
		return r, nil
	case err := <-done:
		cancel()
		if err == nil {
			t.Fatal("Run returned nil without having listened")
		}
		return nil, err
	case <-time.After(runTimeout):
		cancel()
		t.Fatalf("Run neither listened nor returned within %s", runTimeout)
		return nil, nil
	}
}

// start is tryStart for a server that must come up.
func start(t *testing.T, opts ...Option) *running {
	t.Helper()
	r, err := tryStart(t, opts...)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return r
}

// wait returns what Run returned, failing the test if it does not return.
func (r *running) wait(t *testing.T) error {
	t.Helper()
	r.once.Do(func() {
		select {
		case r.result = <-r.done:
		case <-time.After(runTimeout):
			t.Errorf("Run did not return within %s", runTimeout)
			r.result = errors.New("run did not return")
		}
	})
	return r.result
}

// stop cancels the context given to Run and returns what Run returned.
func (r *running) stop(t *testing.T) error {
	t.Helper()
	r.cancel()
	return r.wait(t)
}

// call sends one request to the server and returns the status and the body.
func (r *running) call(t *testing.T, method, path, token, body string) (int, string) {
	t.Helper()
	return call(t, method, r.url+path, token, body)
}

// call is tryCall for a request that must reach the server.
func call(t *testing.T, method, url, token, body string) (int, string) {
	t.Helper()
	status, answer, err := tryCall(method, url, token, body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	return status, answer
}

// tryCall sends one request and returns the status and the body, or the
// error of a request that got no answer.
func tryCall(method, url, token, body string) (int, string, error) {
	req, err := http.NewRequestWithContext(context.Background(), method, url, strings.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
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

// createTask creates a task as the producer holding token and returns its ID.
func (r *running) createTask(t *testing.T, token string) string {
	t.Helper()
	status, body := r.call(t, http.MethodPost, "/v1/codeq/tasks", token, `{"command":"RENDER","payload":{"n":1},"priority":5}`)
	if status != http.StatusAccepted {
		t.Fatalf("create task: status %d, body %s", status, body)
	}
	var task struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(body), &task); err != nil || task.ID == "" {
		t.Fatalf("create task: no id in %s (%v)", body, err)
	}
	return task.ID
}

// refusesConnections reports whether nothing accepts on addr any more.
func refusesConnections(addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
	if err != nil {
		return true
	}
	_ = conn.Close()
	return false
}

// freePort returns a port nothing listens on. Another process can take it
// before the caller binds it; callers that cannot tolerate that retry.
func freePort(t *testing.T) int {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer lis.Close()
	return lis.Addr().(*net.TCPAddr).Port
}

// tokenValidator accepts one token and answers with fixed claims. called,
// when set, is closed the first time a token is presented.
type tokenValidator struct {
	token  string
	claims auth.Claims
	called chan struct{}
	once   sync.Once
}

func (v *tokenValidator) Validate(token string) (*auth.Claims, error) {
	if v.called != nil {
		v.once.Do(func() { close(v.called) })
	}
	if token != v.token {
		return nil, auth.ErrInvalidToken
	}
	claims := v.claims
	return &claims, nil
}

func TestRunServesUntilTheContextEndsAndClosesTheStores(t *testing.T) {
	cfg := testConfig(t)
	first := start(t, WithConfig(cfg))
	if status, _ := first.call(t, http.MethodGet, "/metrics", "", ""); status != http.StatusOK {
		t.Fatalf("GET /metrics: status %d, want 200", status)
	}
	id := first.createTask(t, producerToken)
	if err := first.stop(t); err != nil {
		t.Fatalf("Run returned %v after its context ended, want nil", err)
	}
	if !refusesConnections(fmt.Sprintf("127.0.0.1:%d", first.port)) {
		t.Errorf("port %d still accepts connections after Run returned", first.port)
	}

	// Pebble locks its directory, so a second server on the same data only
	// starts if the first one closed its stores before Run returned.
	second := start(t, WithConfig(cfg))
	status, body := second.call(t, http.MethodGet, "/v1/codeq/tasks/"+id, producerToken, "")
	if status != http.StatusOK || !strings.Contains(body, id) {
		t.Fatalf("task %s after a restart: status %d, body %s", id, status, body)
	}
	if err := second.stop(t); err != nil {
		t.Fatalf("second Run returned %v, want nil", err)
	}
}

// The entry point is exercised with Raft too: a voter serves, closes its log
// and its store in order when Run returns, and opens them again.
func TestRunServesARaftVoterAndClosesIt(t *testing.T) {
	cfg := testConfig(t)
	raftAddr := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	cfg.Raft = config.RaftConfig{
		Enabled:             true,
		SelfID:              "node-1",
		BindAddr:            raftAddr,
		Bootstrap:           true,
		Peers:               map[string]string{"node-1": raftAddr},
		HeartbeatMS:         50,
		ElectionMS:          50,
		LeaderLeaseMS:       50,
		CommitMS:            10,
		ApplyTimeoutSeconds: 3,
	}
	leads := func(r *running) func() bool {
		return func() bool {
			status, _, err := tryCall(http.MethodGet, r.url+"/readyz/raft", "", "")
			return err == nil && status == http.StatusOK
		}
	}

	first := start(t, WithConfig(cfg))
	wait.Until(t, wait.DefaultTimeout, "the voter to lead its group", leads(first))
	id := first.createTask(t, producerToken)
	if err := first.stop(t); err != nil {
		t.Fatalf("Run returned %v, want nil", err)
	}

	second := start(t, WithConfig(cfg))
	wait.Until(t, wait.DefaultTimeout, "the restarted voter to lead its group", leads(second))
	if status, body := second.call(t, http.MethodGet, "/v1/codeq/tasks/"+id, producerToken, ""); status != http.StatusOK {
		t.Fatalf("task %s after a restart: status %d, body %s", id, status, body)
	}
	second.createTask(t, producerToken)
	if err := second.stop(t); err != nil {
		t.Fatalf("second Run returned %v, want nil", err)
	}
}

func TestRunWaitsForTheRequestsInFlight(t *testing.T) {
	// The validator tells the test when the long poll below has reached the
	// server, so the shutdown starts while that request is in flight.
	worker := waitingWorker()
	r := start(t, WithConfig(testConfig(t)), WithWorkerValidator(worker))
	answered := r.claimInBackground("w", 1)
	worker.reached(t)
	select {
	case got := <-answered:
		// Only a machine stalled for the whole second of the long poll gets
		// here; the test would then show nothing.
		t.Skipf("the claim ended (%+v) before the shutdown could start", got)
	default:
	}

	if err := r.stop(t); err != nil {
		t.Fatalf("Run returned %v, want nil", err)
	}
	select {
	case got := <-answered:
		// The queue is empty, so the long poll ends with 204. A server that
		// closed under the request would have cut the connection instead.
		if got.err != nil || got.status != http.StatusNoContent {
			t.Fatalf("claim in flight during the shutdown: status %d, err %v; want 204", got.status, got.err)
		}
	case <-time.After(runTimeout):
		t.Fatal("the claim in flight was never answered")
	}
}

// A claim that waits for a task does not hold up a server that stops, however long it
// wants to wait.
func TestAWaitingClaimEndsWithTheServer(t *testing.T) {
	worker := waitingWorker()
	r := start(t, WithConfig(testConfig(t)), WithWorkerValidator(worker))
	answered := r.claimInBackground("w", 30)
	worker.reached(t)

	began := time.Now()
	if err := r.stop(t); err != nil {
		t.Fatalf("Run returned %v, want nil", err)
	}
	// The requests in flight have ten seconds, and this one is not to use them.
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("the server took %s to stop", took)
	}
	select {
	case got := <-answered:
		if got.err != nil || got.status != http.StatusNoContent {
			t.Fatalf("the claim that waited: status %d, err %v; want 204", got.status, got.err)
		}
	case <-time.After(runTimeout):
		t.Fatal("the claim that waited was never answered")
	}
}

// A request that does not end in time is not left running over stores that are about
// to close: its connection is closed, which cancels it.
func TestRunDropsTheRequestsThatOutlastTheGracePeriod(t *testing.T) {
	worker := waitingWorker()
	cfg := testConfig(t)
	// The stores get the last sixth of the grace period to close, after the requests
	// are cut off. Of one second that is too little on a machine that is busy.
	cfg.Shutdown.GracePeriodSeconds = 3
	r := start(t, WithConfig(cfg), WithWorkerValidator(worker))
	answered := r.stuckRequest(t, "w")
	worker.reached(t)

	if err := r.stop(t); err != nil {
		t.Fatalf("Run returned %v, want nil", err)
	}
	expectCut(t, answered)
}

func TestRunStartsNothingWhenTheContextIsAlreadyDone(t *testing.T) {
	cfg := testConfig(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	listened := false
	if err := Run(ctx, WithConfig(cfg), withListening(func(net.Listener) { listened = true })); err != nil {
		t.Fatalf("Run returned %v, want nil", err)
	}
	if listened {
		t.Error("Run opened the HTTP listener for a context that was already done")
	}
	if _, err := os.Stat(dataDir(t, cfg)); !os.IsNotExist(err) {
		t.Errorf("Run opened the data directory for a context that was already done (stat: %v)", err)
	}
}

func TestRunUsesTheGivenValidatorsInsteadOfTheConfiguredProviders(t *testing.T) {
	producer := &tokenValidator{
		token:  "custom-producer",
		claims: auth.Claims{Subject: "producer", Raw: map[string]any{"tenantId": "acme"}},
	}
	worker := &tokenValidator{
		token:  "custom-worker",
		claims: auth.Claims{Subject: "worker", Scopes: []string{"codeq:claim"}, EventTypes: []string{"*"}, Raw: map[string]any{"tenantId": "acme"}},
	}
	// The configuration still names the static providers; the options win.
	r := start(t, WithConfig(testConfig(t)), WithProducerValidator(producer), WithWorkerValidator(worker))

	id := r.createTask(t, "custom-producer")
	if status, body := r.call(t, http.MethodPost, "/v1/codeq/tasks", producerToken, `{"command":"RENDER","payload":{}}`); status != http.StatusUnauthorized {
		t.Errorf("create with the token of the configured provider: status %d, body %s; want 401", status, body)
	}

	claim := `{"commands":["RENDER"],"leaseSeconds":30,"waitSeconds":0}`
	if status, body := r.call(t, http.MethodPost, "/v1/codeq/tasks/claim", workerToken, claim); status != http.StatusUnauthorized {
		t.Errorf("claim with the token of the configured provider: status %d, body %s; want 401", status, body)
	}
	status, body := r.call(t, http.MethodPost, "/v1/codeq/tasks/claim", "custom-worker", claim)
	if status != http.StatusOK || !strings.Contains(body, id) {
		t.Fatalf("claim with the given validator: status %d, body %s; want 200 with task %s", status, body, id)
	}
	if err := r.stop(t); err != nil {
		t.Fatalf("Run returned %v, want nil", err)
	}
}

// A nil option changes nothing, wherever it comes: before the value that
// counts or after it.
func TestRunIgnoresNilOptions(t *testing.T) {
	producer := &tokenValidator{
		token:  "custom-producer",
		claims: auth.Claims{Subject: "producer", Raw: map[string]any{"tenantId": "acme"}},
	}
	r := start(t, nil,
		WithConfig(nil), WithConfig(testConfig(t)), WithConfig(nil),
		WithProducerValidator(nil), WithProducerValidator(producer), WithProducerValidator(nil),
		WithWorkerValidator(nil))
	// The configuration and the producer validator survived the nil that
	// followed them, and no nil validator replaced the configured worker
	// provider.
	r.createTask(t, "custom-producer")
	claim := `{"commands":["RENDER"],"leaseSeconds":30,"waitSeconds":0}`
	if status, body := r.call(t, http.MethodPost, "/v1/codeq/tasks/claim", workerToken, claim); status != http.StatusOK {
		t.Fatalf("claim: status %d, body %s; want 200", status, body)
	}
	if err := r.stop(t); err != nil {
		t.Fatalf("Run returned %v, want nil", err)
	}
}

// Pebble ends the process after it has written why to the log package. That
// must not depend on logLevel.
func TestTheLogPackageKeepsItsOutput(t *testing.T) {
	previous, out, flags := slog.Default(), log.Writer(), log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(previous)
		log.SetOutput(out)
		log.SetFlags(flags)
	})
	var lines, structured bytes.Buffer
	log.SetOutput(&lines)
	log.SetFlags(log.Lshortfile)

	setDefaultLogger((&config.Config{LogLevel: "error"}).Logger(&structured))
	log.Print("disk full")
	slog.Error("refused")
	if got := lines.String(); !strings.HasPrefix(got, "server_test.go:") || !strings.HasSuffix(got, "disk full\n") {
		t.Errorf("the log package wrote %q, want its own line to its own output", got)
	}
	if got := structured.String(); !strings.Contains(got, `"msg":"refused"`) || strings.Contains(got, "disk full") {
		t.Errorf("log/slog wrote %q, want only its line", got)
	}
}

// serverEnvironment sets the variables of a single node with static
// providers on dataDir and clears those of the developer's shell that would
// change what the test loads.
func serverEnvironment(t *testing.T, dataDir string) {
	t.Helper()
	persistence, err := json.Marshal(map[string]string{"path": dataDir})
	if err != nil {
		t.Fatalf("persistence config: %v", err)
	}
	for name, value := range map[string]string{
		"CODEQ_CONFIG_PATH":        "",
		"CODEQ_ENV":                "",
		"LOG_LEVEL":                "",
		"LOG_FORMAT":               "",
		"PORT":                     "",
		"BIND_ADDR":                "",
		"PERSISTENCE_PROVIDER":     "",
		"PERSISTENCE_CONFIG":       string(persistence),
		"PRODUCER_AUTH_PROVIDER":   "static",
		"PRODUCER_AUTH_CONFIG":     producerAuthConfig,
		"WORKER_AUTH_PROVIDER":     "static",
		"WORKER_AUTH_CONFIG":       workerAuthConfig,
		"WORKER_STREAM_ADDR":       "",
		"PRODUCER_STREAM_ADDR":     "",
		"RAFT_ENABLED":             "",
		"TRACING_ENABLED":          "",
		"STORAGE_RESERVE_BYTES":    "0",
		"CODEQ_PPROF":              "",
		"CLUSTER_ENABLED":          "",
		"CLUSTER_SELF_ID":          "",
		"CLUSTER_GRPC_ADDR":        "",
		"CLUSTER_NODES":            "",
		"MEMORY_LIMIT_BYTES":       "",
		"GO_MEMORY_LIMIT_FRACTION": "",
	} {
		t.Setenv(name, value)
	}
}

// Without WithConfig, Run loads what cmd/server loads: the file named by
// CODEQ_CONFIG_PATH, overlaid by the environment and the defaults.
func TestRunLoadsTheConfigurationFromTheFileAndTheEnvironment(t *testing.T) {
	serverEnvironment(t, filepath.Join(t.TempDir(), "pebble"))
	file := filepath.Join(t.TempDir(), "codeq.yaml")
	t.Setenv("CODEQ_CONFIG_PATH", file)

	// The port comes from the file, so it is chosen before Run binds it and
	// another process can take it in between; then Run is tried again.
	var r *running
	for attempt := 1; r == nil; attempt++ {
		port := freePort(t)
		if err := os.WriteFile(file, fmt.Appendf(nil, "port: %d\nbindAddr: 127.0.0.1\nlogLevel: error\n", port), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		started, err := tryStart(t)
		switch {
		case err == nil && started.port == port && started.bound.Equal(loopback):
			r = started
		case err == nil:
			t.Fatalf("Run listens on %s, port %d; the file says %s and %d", started.bound, started.port, loopback, port)
		case !errors.Is(err, syscall.EADDRINUSE) || attempt == 5:
			t.Fatalf("Run (attempt %d): %v", attempt, err)
		}
	}

	if status, _ := r.call(t, http.MethodGet, "/metrics", "", ""); status != http.StatusOK {
		t.Fatalf("GET /metrics: status %d, want 200", status)
	}
	// The provider and its token come from the environment: the token is
	// accepted (the task is unknown), another one is not.
	if status, body := r.call(t, http.MethodGet, "/v1/codeq/tasks/unknown", producerToken, ""); status != http.StatusNotFound {
		t.Errorf("read with the configured token: status %d, body %s; want 404", status, body)
	}
	if status, body := r.call(t, http.MethodGet, "/v1/codeq/tasks/unknown", "another-token", ""); status != http.StatusUnauthorized {
		t.Errorf("read with another token: status %d, body %s; want 401", status, body)
	}
	if err := r.stop(t); err != nil {
		t.Fatalf("Run returned %v, want nil", err)
	}
}

// returned calls Run and returns its error. Run must come back on its own:
// these configurations never get as far as serving.
func returned(t *testing.T, opts ...Option) error {
	t.Helper()
	r, err := tryStart(t, opts...)
	if err == nil {
		_ = r.stop(t)
		t.Fatalf("Run serves on %s, want an error", r.url)
	}
	return err
}

// A configuration that cannot be loaded stops the start before anything is
// opened.
func TestRunRefusesAKeyThatIsNoSetting(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "pebble")
	serverEnvironment(t, dataDir)
	file := filepath.Join(t.TempDir(), "codeq.yaml")
	if err := os.WriteFile(file, []byte("port: 8080\nprot: 9090\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	t.Setenv("CODEQ_CONFIG_PATH", file)

	err := returned(t)
	var unknown *config.UnknownKeyError
	if !errors.As(err, &unknown) || unknown.Key != "prot" {
		t.Fatalf("Run returned %v, want a config.UnknownKeyError for prot", err)
	}
	if _, statErr := os.Stat(dataDir); !os.IsNotExist(statErr) {
		t.Errorf("the data directory was opened before the configuration was refused (stat: %v)", statErr)
	}
}

func TestRunRejectsAnInvalidConfiguration(t *testing.T) {
	cfg := testConfig(t)
	cfg.Env = "prod"
	cfg.WebhookHmacSecret = "" // which production needs
	cfg.WorkerAudience = ""
	err := returned(t, WithConfig(cfg))
	if validation := cfg.Validate(); validation == nil || !strings.Contains(err.Error(), validation.Error()) {
		t.Fatalf("Run returned %q, want it to carry the validation error %v", err, validation)
	}
}

// A server that cannot be built must leave nothing open: the same data
// directory starts once the configuration is fixed.
func TestRunReportsAServerThatCannotBeBuilt(t *testing.T) {
	cfg := testConfig(t)
	cfg.ProducerAuthProvider = "no-such-provider"
	if err := returned(t, WithConfig(cfg)); !strings.Contains(err.Error(), "no-such-provider") {
		t.Fatalf("Run returned %q, want the error that names the unknown auth provider", err)
	}

	cfg.ProducerAuthProvider = "static"
	r := start(t, WithConfig(cfg))
	r.createTask(t, producerToken)
	if err := r.stop(t); err != nil {
		t.Fatalf("Run returned %v, want nil", err)
	}
}

func TestRunReportsAPortInUseAndClosesTheStores(t *testing.T) {
	taken, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer taken.Close()
	cfg := testConfig(t)
	cfg.Port = taken.Addr().(*net.TCPAddr).Port

	if err := returned(t, WithConfig(cfg)); !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("Run returned %v, want the address-in-use error", err)
	}

	// The stores were open when the listener failed; they are closed now.
	cfg.Port = 0
	r := start(t, WithConfig(cfg))
	r.createTask(t, producerToken)
	if err := r.stop(t); err != nil {
		t.Fatalf("Run returned %v, want nil", err)
	}
}

// loopback is the address that keeps a server to its own machine.
var loopback = net.IPv4(127, 0, 0, 1)

// taking returns the addresses of this machine, loopback apart, at which a
// connection to port is taken. An address that does not answer in a second is
// not among them.
func taking(t *testing.T, port int) []string {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	var taken []string
	for _, addr := range addrs {
		network, ok := addr.(*net.IPNet)
		if !ok || network.IP.IsLoopback() {
			continue
		}
		conn, err := net.DialTimeout("tcp", net.JoinHostPort(network.IP.String(), strconv.Itoa(port)), time.Second)
		if err != nil {
			continue
		}
		_ = conn.Close()
		taken = append(taken, network.IP.String())
	}
	return taken
}

// A server that is given no address listens on every interface of its machine,
// as every server did before there was the setting. With one it listens there
// and nowhere else: 127.0.0.1 keeps it to its own machine.
func TestRunListensAtItsAddressAndNowhereElse(t *testing.T) {
	everywhere := start(t, WithConfig(testConfig(t)))
	if !everywhere.bound.IsUnspecified() {
		t.Fatalf("without bindAddr the server listens at %s, want every interface", everywhere.bound)
	}
	if status, _ := everywhere.call(t, http.MethodGet, "/livez", "", ""); status != http.StatusOK {
		t.Fatalf("GET /livez of a server on every interface: status %d, want 200", status)
	}
	// What other machines can reach, as far as this one has such addresses.
	others := taking(t, everywhere.port)
	if len(others) == 0 {
		t.Log("this machine takes connections at no address but loopback, so nothing shows who else a server is closed to")
	}

	cfg := testConfig(t)
	cfg.BindAddr = "127.0.0.1"
	local := start(t, WithConfig(cfg))
	if !local.bound.Equal(loopback) {
		t.Fatalf("with bindAddr 127.0.0.1 the server listens at %s", local.bound)
	}
	if status, _ := local.call(t, http.MethodGet, "/livez", "", ""); status != http.StatusOK {
		t.Fatalf("GET /livez of a server on loopback: status %d, want 200", status)
	}
	for _, addr := range others {
		if target := net.JoinHostPort(addr, strconv.Itoa(local.port)); !refusesConnections(target) {
			t.Errorf("a server with bindAddr 127.0.0.1 takes connections at %s", target)
		}
	}
	for _, r := range []*running{everywhere, local} {
		if err := r.stop(t); err != nil {
			t.Fatalf("Run returned %v, want nil", err)
		}
	}
}

// The listener takes the address as it is written, IPv6 included, and the port
// from its own setting.
func TestTheHTTPListenerJoinsItsAddressAndItsPort(t *testing.T) {
	for addr, want := range map[string]string{
		"": ":8080", "  ": ":8080", "127.0.0.1": "127.0.0.1:8080", " 127.0.0.1 ": "127.0.0.1:8080", "0.0.0.0": "0.0.0.0:8080",
		"::": "[::]:8080", "::1": "[::1]:8080", "fe80::1%eth0": "[fe80::1%eth0]:8080", "localhost": "localhost:8080",
	} {
		if got := listenAddr(&config.Config{BindAddr: addr, Port: 8080}); got != want {
			t.Errorf("bindAddr %q: the server listens at %q, want %q", addr, got, want)
		}
	}
	if got := listenAddr(&config.Config{BindAddr: "::1"}); got != "[::1]:0" {
		t.Errorf("port 0: the server listens at %q", got)
	}
}

// Only the machine knows which addresses it has. One that it does not have stops
// the start like a port in use does, and leaves nothing open.
func TestRunReportsAnAddressTheMachineDoesNotHave(t *testing.T) {
	cfg := testConfig(t)
	cfg.BindAddr = "192.0.2.1" // of a network for documents (RFC 5737), which no machine is in
	if err := returned(t, WithConfig(cfg)); !errors.Is(err, syscall.EADDRNOTAVAIL) || !strings.Contains(err.Error(), cfg.BindAddr) {
		t.Fatalf("Run returned %v, want the error of an address that cannot be assigned, with the address in it", err)
	}

	cfg.BindAddr = ""
	r := start(t, WithConfig(cfg))
	r.createTask(t, producerToken)
	if err := r.stop(t); err != nil {
		t.Fatalf("Run returned %v, want nil", err)
	}
}

func TestRunReportsAListenerThatFailsAndClosesTheStores(t *testing.T) {
	cfg := testConfig(t)
	ctx, cancel := context.WithTimeout(context.Background(), runTimeout)
	defer cancel()
	// Closing the listener under the server is the failure of the listener.
	err := Run(ctx, WithConfig(cfg), withListening(func(l net.Listener) { _ = l.Close() }))
	if !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Run returned %v, want the listener's error", err)
	}

	r := start(t, WithConfig(cfg))
	r.createTask(t, producerToken)
	if err := r.stop(t); err != nil {
		t.Fatalf("Run returned %v, want nil", err)
	}
}

// slowListener takes longer to close than the stores do, and says when it has.
type slowListener struct {
	net.Listener
	closed atomic.Bool
}

func (l *slowListener) Close() error {
	time.Sleep(500 * time.Millisecond)
	defer l.closed.Store(true)
	return l.Listener.Close()
}

// The reason to stop can be there before the server has begun to accept connections. Its
// port is closed all the same when serve returns.
func TestAServerThatStopsBeforeItAcceptsClosesItsPort(t *testing.T) {
	app, err := bootstrap.NewApplication(testConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := &slowListener{Listener: lis}
	reason, fatal := errors.New("this node cannot go on"), make(chan error, 1)
	fatal <- reason
	app.Fatal = fatal
	// With one processor the goroutine that accepts begins when this one waits.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	srv := &http.Server{Handler: app.Engine, ReadHeaderTimeout: readHeaderTimeout}
	if err := serve(t.Context(), srv, port, app, make(chan os.Signal, 1)); !errors.Is(err, reason) {
		t.Errorf("serve returned %v, want the reason", err)
	}
	if !port.closed.Load() {
		t.Error("the port is still open")
	}
}

// WithConfig serves the configuration as given: the environment that the
// loader would read is not consulted.
func TestWithConfigAppliesNothingFromTheEnvironment(t *testing.T) {
	t.Setenv("PORT", "1")
	t.Setenv("CLUSTER_ENABLED", "true")
	t.Setenv("PRODUCER_AUTH_CONFIG", `{"token":"from-the-environment"}`)
	r := start(t, WithConfig(testConfig(t)))
	if r.port == 1 {
		t.Fatal("Run listens on the port of the environment")
	}
	r.createTask(t, producerToken)
	if err := r.stop(t); err != nil {
		t.Fatalf("Run returned %v, want nil", err)
	}
}

func TestRunServesPprofOnItsOwnListenerWhenAsked(t *testing.T) {
	pprofAddr := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	t.Setenv("CODEQ_PPROF", "1")
	t.Setenv("CODEQ_PPROF_ADDR", pprofAddr)
	t.Cleanup(func() {
		// Run switches these on for the process; the other tests of this
		// binary do not need to pay for them.
		runtime.SetMutexProfileFraction(0)
		runtime.SetBlockProfileRate(0)
	})

	r := start(t, WithConfig(testConfig(t)))
	wait.Listening(t, pprofAddr)
	if status, _ := call(t, http.MethodGet, "http://"+pprofAddr+"/debug/pprof/cmdline", "", ""); status != http.StatusOK {
		t.Errorf("pprof on its own listener: status %d, want 200", status)
	}
	if status, _ := r.call(t, http.MethodGet, "/debug/pprof/cmdline", "", ""); status != http.StatusNotFound {
		t.Errorf("pprof on the API port: status %d, want 404", status)
	}
	if err := r.stop(t); err != nil {
		t.Fatalf("Run returned %v, want nil", err)
	}
	if !refusesConnections(pprofAddr) {
		t.Errorf("the pprof listener on %s is still open after Run returned", pprofAddr)
	}
}
