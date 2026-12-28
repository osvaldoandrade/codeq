package producerclient_test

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
	"github.com/osvaldoandrade/codeq/pkg/producerclient"
)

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

type fixture struct {
	streamAddr string
	httpURL    string
	stop       func()
}

func newFixture(t *testing.T, changes ...func(*config.Config)) *fixture {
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
		ProducerStreamAddr:                 streamAddr,
	}
	for _, change := range changes {
		change(cfg)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	a, err := server.NewApplication(cfg)
	if err != nil {
		t.Fatalf("NewApplication: %v", err)
	}
	server.SetupMappings(a)
	httpSrv := httptest.NewServer(a.Engine)
	wait.Listening(t, streamAddr)
	return &fixture{
		streamAddr: streamAddr,
		httpURL:    httpSrv.URL,
		stop: func() {
			httpSrv.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = a.TracingShutdown(ctx)
		},
	}
}

func TestProduce_HappyPath(t *testing.T) {
	f := newFixture(t)
	defer f.stop()

	c, err := producerclient.New(producerclient.Config{
		Addr:  f.streamAddr,
		Token: "dev-token",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	sess, err := c.Connect(ctx)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer sess.Close()

	if sess.TenantID() != "dev-tenant" {
		t.Errorf("TenantID=%q, want dev-tenant", sess.TenantID())
	}

	id, err := sess.Produce(ctx, producerclient.CreateRequest{
		Command: "GENERATE_MASTER",
		Payload: []byte(`{"k":"v"}`),
	})
	if err != nil {
		t.Fatalf("Produce: %v", err)
	}
	if id == "" {
		t.Fatal("empty task id")
	}

	// Cross-check via REST.
	req, _ := http.NewRequest(http.MethodGet, f.httpURL+"/v1/codeq/tasks/"+id, nil)
	req.Header.Set("Authorization", "Bearer dev-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET task: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET task status=%d", resp.StatusCode)
	}
}

func TestProduce_PipelinedConcurrent(t *testing.T) {
	f := newFixture(t)
	defer f.stop()

	c, err := producerclient.New(producerclient.Config{
		Addr:  f.streamAddr,
		Token: "dev-token",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sess, err := c.Connect(ctx)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer sess.Close()

	const total = 200
	const concurrency = 16
	var (
		ok      atomic.Int64
		ids     sync.Map // id → struct{}
		wg      sync.WaitGroup
		jobs    = make(chan int, total)
		mu      sync.Mutex
		firstEr error
	)
	for i := range total {
		jobs <- i
	}
	close(jobs)
	for range concurrency {
		wg.Go(func() {
			for i := range jobs {
				id, err := sess.Produce(ctx, producerclient.CreateRequest{
					Command: "GENERATE_MASTER",
					Payload: []byte(fmt.Sprintf(`{"i":%d}`, i)),
				})
				if err != nil {
					mu.Lock()
					if firstEr == nil {
						firstEr = err
					}
					mu.Unlock()
					return
				}
				if id == "" {
					mu.Lock()
					if firstEr == nil {
						firstEr = fmt.Errorf("empty id for i=%d", i)
					}
					mu.Unlock()
					return
				}
				if _, dup := ids.LoadOrStore(id, struct{}{}); dup {
					mu.Lock()
					if firstEr == nil {
						firstEr = fmt.Errorf("duplicate id %s", id)
					}
					mu.Unlock()
					return
				}
				ok.Add(1)
			}
		})
	}
	wg.Wait()

	if firstEr != nil {
		t.Fatalf("produce: %v", firstEr)
	}
	if got := ok.Load(); got != total {
		t.Fatalf("ok=%d, want %d", got, total)
	}
}

func TestProduce_RejectsInvalid(t *testing.T) {
	f := newFixture(t)
	defer f.stop()

	c, err := producerclient.New(producerclient.Config{Addr: f.streamAddr, Token: "dev-token"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	sess, err := c.Connect(ctx)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer sess.Close()

	_, err = sess.Produce(ctx, producerclient.CreateRequest{
		Command: "", // missing
	})
	if err == nil {
		t.Fatal("expected error for empty command")
	}
}

func TestProduce_HandshakeRejectsBadToken(t *testing.T) {
	f := newFixture(t)
	defer f.stop()

	c, err := producerclient.New(producerclient.Config{Addr: f.streamAddr, Token: "wrong"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := c.Connect(ctx); err == nil {
		t.Fatal("expected handshake error")
	}
}

func TestNewValidatesRequiredFields(t *testing.T) {
	if _, err := producerclient.New(producerclient.Config{Token: "x"}); err == nil {
		t.Error("missing Addr should error")
	}
	if _, err := producerclient.New(producerclient.Config{Addr: "x"}); err == nil {
		t.Error("missing Token should error")
	}
}

// TestProduceBatch_HappyPath drives the Phase 6 / Q3 batch path
// end-to-end: 16 CreateTasks in one CreateTaskBatch, the server creates
// them together and replies with one CreateAckBatch. All results must come
// back with non-empty task ids and no error.
func TestProduceBatch_HappyPath(t *testing.T) {
	f := newFixture(t)
	defer f.stop()

	c, err := producerclient.New(producerclient.Config{Addr: f.streamAddr, Token: "dev-token"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sess, err := c.Connect(ctx)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer sess.Close()

	const n = 16
	reqs := make([]producerclient.CreateRequest, n)
	for i := range n {
		reqs[i] = producerclient.CreateRequest{
			Command: "GENERATE_MASTER",
			Payload: fmt.Appendf(nil, `{"i":%d}`, i),
		}
	}
	results, err := sess.ProduceBatch(ctx, reqs)
	if err != nil {
		t.Fatalf("ProduceBatch: %v", err)
	}
	if len(results) != n {
		t.Fatalf("results len=%d, want %d", len(results), n)
	}
	seenIDs := make(map[string]struct{}, n)
	for i, r := range results {
		if r.Err != nil {
			t.Errorf("result[%d].Err=%v", i, r.Err)
			continue
		}
		if r.TaskID == "" {
			t.Errorf("result[%d] empty TaskID", i)
			continue
		}
		if _, dup := seenIDs[r.TaskID]; dup {
			t.Errorf("result[%d] duplicate TaskID %s", i, r.TaskID)
		}
		seenIDs[r.TaskID] = struct{}{}
	}
}

// TestProduceBatch_RejectsInvalid mixes valid and invalid requests
// (empty command) in one batch and verifies acks come back per-index
// with the right ok/err split.
func TestProduceBatch_RejectsInvalid(t *testing.T) {
	f := newFixture(t)
	defer f.stop()

	c, err := producerclient.New(producerclient.Config{Addr: f.streamAddr, Token: "dev-token"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	sess, err := c.Connect(ctx)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer sess.Close()

	reqs := []producerclient.CreateRequest{
		{Command: "GENERATE_MASTER", Payload: []byte(`{"ok":1}`)},
		{Command: "", Payload: []byte(`{"bad":1}`)}, // invalid
		{Command: "GENERATE_MASTER", Payload: []byte(`{"ok":2}`)},
	}
	results, err := sess.ProduceBatch(ctx, reqs)
	if err != nil {
		t.Fatalf("ProduceBatch: %v", err)
	}
	if results[0].Err != nil || results[0].TaskID == "" {
		t.Errorf("results[0] should succeed: %+v", results[0])
	}
	if !errors.Is(results[1].Err, domain.ErrInvalidRequest) || domain.CodeOf(results[1].Err) != "invalid_request" {
		t.Errorf("results[1] should fail with the code invalid_request: %+v", results[1])
	}
	if results[2].Err != nil || results[2].TaskID == "" {
		t.Errorf("results[2] should succeed: %+v", results[2])
	}
}

// TestProduce_DeduplicationKey proves the key works end to end over both
// transports: gRPC creates and a REST create of the same tenant, command and
// key all resolve to the one task that is still waiting.
func TestProduce_DeduplicationKey(t *testing.T) {
	f := newFixture(t)
	defer f.stop()

	c, err := producerclient.New(producerclient.Config{Addr: f.streamAddr, Token: "dev-token"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sess, err := c.Connect(ctx)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer sess.Close()

	req := producerclient.CreateRequest{Command: "GENERATE_MASTER", Payload: []byte(`{}`), DeduplicationKey: "sync-1"}
	first, err := sess.Produce(ctx, req)
	if err != nil {
		t.Fatalf("Produce: %v", err)
	}
	again, err := sess.Produce(ctx, req)
	if err != nil || again != first {
		t.Fatalf("second Produce = %q, %v; want the waiting task %q", again, err, first)
	}

	results, err := sess.ProduceBatch(ctx, []producerclient.CreateRequest{req, req})
	if err != nil {
		t.Fatalf("ProduceBatch: %v", err)
	}
	for i, r := range results {
		if r.Err != nil || r.TaskID != first {
			t.Fatalf("batch item %d = %q, %v; want %q", i, r.TaskID, r.Err, first)
		}
	}

	body := `{"command":"GENERATE_MASTER","payload":{},"deduplicationKey":"sync-1"}`
	httpReq, _ := http.NewRequest(http.MethodPost, f.httpURL+"/v1/codeq/tasks", strings.NewReader(body))
	httpReq.Header.Set("Authorization", "Bearer dev-token")
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		t.Fatalf("POST task: %v", err)
	}
	defer resp.Body.Close()
	var task struct {
		ID               string `json:"id"`
		DeduplicationKey string `json:"deduplicationKey"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&task); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.StatusCode != http.StatusAccepted || task.ID != first || task.DeduplicationKey != "sync-1" {
		t.Fatalf("REST create = %d %+v; want 202 with task %q", resp.StatusCode, task, first)
	}

	both := req
	both.IdempotencyKey = "order-1"
	if _, err := sess.Produce(ctx, both); err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("Produce with both keys: err %v, want the mutual-exclusion error", err)
	}
}

// TestProduce_TaskID creates a named task over the producer stream, replays
// it, and reads it back over REST by the client's ID.
func TestProduce_TaskID(t *testing.T) {
	f := newFixture(t)
	defer f.stop()
	c, err := producerclient.New(producerclient.Config{Addr: f.streamAddr, Token: "dev-token"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sess, err := c.Connect(ctx)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer sess.Close()

	req := producerclient.CreateRequest{Command: "GENERATE_MASTER", Payload: []byte(`{"n":1}`), TaskID: "ws-1.export-42"}
	for i := range 2 {
		id, err := sess.Produce(ctx, req)
		if err != nil || id != "ws-1.export-42" {
			t.Fatalf("Produce %d = %q, %v; want the client's id", i, id, err)
		}
	}
	httpReq, _ := http.NewRequest(http.MethodGet, f.httpURL+"/v1/codeq/tasks/ws-1.export-42", nil)
	httpReq.Header.Set("Authorization", "Bearer dev-token")
	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		t.Fatalf("GET task: %v", err)
	}
	defer resp.Body.Close()
	var task struct {
		ID      string `json:"id"`
		Payload string `json:"payload"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&task); err != nil || resp.StatusCode != http.StatusOK || task.Payload != `{"n":1}` {
		t.Fatalf("GET by client id = %d %+v (%v)", resp.StatusCode, task, err)
	}

	bad := req
	bad.TaskID = "no/slash"
	if _, err := sess.Produce(ctx, bad); err == nil {
		t.Fatal("Produce with an invalid task id must fail")
	}
}

// TestProduce_MaxDeferrals sets the bound of a task over the producer stream,
// alone and per item of a batch, and reads it back over REST.
func TestProduce_MaxDeferrals(t *testing.T) {
	f := newFixture(t)
	defer f.stop()
	c, err := producerclient.New(producerclient.Config{Addr: f.streamAddr, Token: "dev-token"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sess, err := c.Connect(ctx)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer sess.Close()

	request := func(maxDeferrals int) producerclient.CreateRequest {
		return producerclient.CreateRequest{Command: "GENERATE_MASTER", Payload: []byte(`{}`), MaxDeferrals: maxDeferrals}
	}
	want := map[string]int{}
	single, err := sess.Produce(ctx, request(7))
	if err != nil {
		t.Fatalf("Produce: %v", err)
	}
	want[single] = 7
	batch, err := sess.ProduceBatch(ctx, []producerclient.CreateRequest{request(3), request(0), request(-1)})
	if err != nil || len(batch) != 3 || batch[0].Err != nil || batch[1].Err != nil {
		t.Fatalf("ProduceBatch = %+v, %v", batch, err)
	}
	if batch[2].Err == nil || !strings.Contains(batch[2].Err.Error(), "maxDeferrals") {
		t.Fatalf("a negative maxDeferrals: %v, want a refusal that names it", batch[2].Err)
	}
	want[batch[0].TaskID], want[batch[1].TaskID] = 3, 0

	for id, maxDeferrals := range want {
		httpReq, _ := http.NewRequest(http.MethodGet, f.httpURL+"/v1/codeq/tasks/"+id, nil)
		httpReq.Header.Set("Authorization", "Bearer dev-token")
		resp, err := http.DefaultClient.Do(httpReq)
		if err != nil {
			t.Fatalf("GET task: %v", err)
		}
		var task struct {
			MaxDeferrals int `json:"maxDeferrals"`
		}
		err = json.NewDecoder(resp.Body).Decode(&task)
		_ = resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK || task.MaxDeferrals != maxDeferrals {
			t.Fatalf("GET %s = %d, maxDeferrals %d (%v); want %d", id, resp.StatusCode, task.MaxDeferrals, err, maxDeferrals)
		}
	}
}

// TestProduce_ConcurrencyKey: the key and the limit of a create reach its task, alone
// and per item of a batch. A limit without a key is refused.
func TestProduce_ConcurrencyKey(t *testing.T) {
	f := newFixture(t)
	defer f.stop()
	c, err := producerclient.New(producerclient.Config{Addr: f.streamAddr, Token: "dev-token"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sess, err := c.Connect(ctx)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer sess.Close()

	request := func(key string, limit int) producerclient.CreateRequest {
		return producerclient.CreateRequest{Command: "GENERATE_MASTER", Payload: []byte(`{}`), ConcurrencyKey: key, ConcurrencyLimit: limit}
	}
	single, err := sess.Produce(ctx, request("alone", 7))
	if err != nil {
		t.Fatalf("Produce: %v", err)
	}
	batch, err := sess.ProduceBatch(ctx, []producerclient.CreateRequest{request("customer-1", 2), request("customer-2", 0), request("", 3)})
	if err != nil || len(batch) != 3 || batch[0].Err != nil || batch[1].Err != nil {
		t.Fatalf("ProduceBatch = %+v, %v", batch, err)
	}
	if batch[2].Err == nil || !strings.Contains(batch[2].Err.Error(), "concurrencyLimit") {
		t.Fatalf("a limit without a key: %v, want a refusal that names it", batch[2].Err)
	}
	type fields struct {
		ConcurrencyKey   string `json:"concurrencyKey"`
		ConcurrencyLimit int    `json:"concurrencyLimit"`
	}
	for id, want := range map[string]fields{single: {"alone", 7}, batch[0].TaskID: {"customer-1", 2}, batch[1].TaskID: {"customer-2", 0}} {
		req, _ := http.NewRequest(http.MethodGet, f.httpURL+"/v1/codeq/tasks/"+id, nil)
		req.Header.Set("Authorization", "Bearer dev-token")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET task: %v", err)
		}
		var got fields
		err = json.NewDecoder(resp.Body).Decode(&got)
		_ = resp.Body.Close()
		if err != nil || got != want {
			t.Fatalf("GET %s = %d, %+v (%v); want %+v", id, resp.StatusCode, got, err, want)
		}
	}
}
