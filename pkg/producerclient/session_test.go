package producerclient_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/producerclient"
)

func TestProduce_HappyPath(t *testing.T) {
	f := startServer(t)

	c, err := producerclient.New(producerclient.Config{
		Addr:  f.Config.ProducerStreamAddr,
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
	req, _ := http.NewRequest(http.MethodGet, "http://"+f.Address+"/v1/codeq/tasks/"+id, nil)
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
	f := startServer(t)

	c, err := producerclient.New(producerclient.Config{
		Addr:  f.Config.ProducerStreamAddr,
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
	f := startServer(t)

	c, err := producerclient.New(producerclient.Config{Addr: f.Config.ProducerStreamAddr, Token: "dev-token"})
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
	f := startServer(t)

	c, err := producerclient.New(producerclient.Config{Addr: f.Config.ProducerStreamAddr, Token: "wrong"})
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
	f := startServer(t)

	c, err := producerclient.New(producerclient.Config{Addr: f.Config.ProducerStreamAddr, Token: "dev-token"})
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
	f := startServer(t)

	c, err := producerclient.New(producerclient.Config{Addr: f.Config.ProducerStreamAddr, Token: "dev-token"})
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
	f := startServer(t)

	c, err := producerclient.New(producerclient.Config{Addr: f.Config.ProducerStreamAddr, Token: "dev-token"})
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
	httpReq, _ := http.NewRequest(http.MethodPost, "http://"+f.Address+"/v1/codeq/tasks", strings.NewReader(body))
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
	f := startServer(t)
	c, err := producerclient.New(producerclient.Config{Addr: f.Config.ProducerStreamAddr, Token: "dev-token"})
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
	httpReq, _ := http.NewRequest(http.MethodGet, "http://"+f.Address+"/v1/codeq/tasks/ws-1.export-42", nil)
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
	f := startServer(t)
	c, err := producerclient.New(producerclient.Config{Addr: f.Config.ProducerStreamAddr, Token: "dev-token"})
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
		httpReq, _ := http.NewRequest(http.MethodGet, "http://"+f.Address+"/v1/codeq/tasks/"+id, nil)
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
	f := startServer(t)
	c, err := producerclient.New(producerclient.Config{Addr: f.Config.ProducerStreamAddr, Token: "dev-token"})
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
		req, _ := http.NewRequest(http.MethodGet, "http://"+f.Address+"/v1/codeq/tasks/"+id, nil)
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

// connect returns a session with the server.
func (s *codeq) connect(c *producerclient.Client) *producerclient.Session {
	s.t.Helper()
	sess, err := c.Connect(context.Background())
	if err != nil {
		s.t.Fatal(err)
	}
	return sess
}

// Those who still create with a session that is closed get an error, and the program goes
// on. The client of v0.8.0 panicked in one of about 30 rounds, because its Close closed
// the channel that Produce sends on.
func TestASessionThatIsClosedMeanwhile(t *testing.T) {
	s := startServer(t)
	c := s.client(transports["stream"], producerclient.Config{})
	req := producerclient.CreateRequest{Command: command, Payload: []byte(`{}`)}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	for round := range 200 {
		sess := s.connect(c)
		var calls sync.WaitGroup
		for i := range 16 {
			calls.Go(func() {
				var err error
				for err == nil {
					if i%4 == 0 {
						_, err = sess.ProduceBatch(ctx, []producerclient.CreateRequest{req, req})
					} else {
						_, err = sess.Produce(ctx, req)
					}
				}
				if ctx.Err() != nil {
					t.Error("a create has waited for its context, though the session was closed")
				}
			})
		}
		time.Sleep(time.Duration(round%7) * time.Millisecond) // another moment each time
		for range 2 {
			calls.Go(func() {
				if err := sess.Close(); err != nil {
					t.Error(err)
				}
			})
		}
		calls.Wait()
		if _, err := sess.Produce(ctx, req); err == nil || !strings.Contains(err.Error(), "session closed") {
			t.Errorf("Produce returned %v after Close", err)
		}
	}
}

func TestTheSessionsOfAClosedClient(t *testing.T) {
	s := startServer(t)
	c := s.client(transports["stream"], producerclient.Config{})
	one, other := s.connect(c), s.connect(c)
	if err := one.Close(); err != nil {
		t.Error(err)
	}
	if id, err := other.Produce(t.Context(), producerclient.CreateRequest{Command: command, Payload: []byte(`{}`)}); err != nil || id == "" {
		t.Errorf("Produce returned %q, %v after another session was closed", id, err)
	}
	if other.Subject() != "producer-dev" || other.TenantID() != "dev-tenant" {
		t.Errorf("the session belongs to %s of %s", other.Subject(), other.TenantID())
	}
	if err := c.Close(); err != nil {
		t.Error(err)
	}
	if _, err := other.Produce(t.Context(), producerclient.CreateRequest{Command: command, Payload: []byte(`{}`)}); err == nil || !strings.Contains(err.Error(), "stream closed") {
		t.Errorf("Produce returned %v", err)
	}
	if err := other.Close(); err != nil {
		t.Error(err)
	}
	if _, err := c.Connect(t.Context()); err == nil || !strings.Contains(err.Error(), "the client is closed") {
		t.Errorf("Connect returned %v", err)
	}
	if _, err := s.client(overHTTP, producerclient.Config{}).Connect(t.Context()); err == nil || !strings.Contains(err.Error(), "Config.Addr is required") {
		t.Errorf("Connect returned %v without an address", err)
	}
}

// Close ends a Connect that waits for a server.
func TestAConnectToNobody(t *testing.T) {
	silent, err := net.Listen("tcp", "127.0.0.1:0") // it accepts nobody
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	c, err := producerclient.New(producerclient.Config{Addr: silent.Addr().String(), Token: token, Insecure: true})
	if err != nil {
		t.Fatal(err)
	}
	connected := make(chan error, 1)
	go func() {
		_, err := c.Connect(context.Background())
		connected <- err
	}()
	time.Sleep(50 * time.Millisecond)
	if err := c.Close(); err != nil {
		t.Error(err)
	}
	if err := <-connected; err == nil {
		t.Error("Connect has found a server")
	}
}
