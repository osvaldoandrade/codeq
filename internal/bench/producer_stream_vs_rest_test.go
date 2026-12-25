//go:build bench

package bench

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/bootstrap/server"
	_ "github.com/osvaldoandrade/codeq/pkg/auth/static"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/producerclient"
)

// Phase 3 throughput tests: same Pebble-backed Application, two
// producer paths. Each runs for a fixed window and reports creates/s.
//
//	go test -tags=bench -run='^TestProducerThroughput' -count=1 -timeout=180s ./internal/bench/...

const (
	phase3Concurrency = 32
	phase3Duration    = 6 * time.Second
)

func newPebbleAppForProducer(tb testing.TB, streamAddr string) *httptest.Server {
	tb.Helper()
	return newPebbleAppForProducerWithWorker(tb, streamAddr, "")
}

func newPebbleAppForProducerWithWorker(tb testing.TB, producerStreamAddr, workerStreamAddr string) *httptest.Server {
	tb.Helper()
	gin.SetMode(gin.ReleaseMode)

	producerCfg, _ := json.Marshal(map[string]any{
		"token":   phase2ProducerToken,
		"subject": "producer-bench",
		"raw":     map[string]any{"role": "ADMIN", "tenantId": phase2Tenant},
	})
	workerCfg, _ := json.Marshal(map[string]any{
		"token":      phase2WorkerToken,
		"subject":    "worker-bench",
		"scopes":     []string{"codeq:claim", "codeq:heartbeat", "codeq:abandon", "codeq:nack", "codeq:result", "codeq:subscribe"},
		"eventTypes": []string{"*"},
		"raw":        map[string]any{"tenantId": phase2Tenant},
	})
	numShards, _ := strconv.Atoi(os.Getenv("PHASE8_SHARDS"))
	pebbleCfg, _ := json.Marshal(map[string]any{
		"path":          tb.TempDir(),
		"fsyncOnCommit": false,
		"numShards":     numShards,
	})

	cfg := &config.Config{
		Env:                                "dev",
		Timezone:                           "UTC",
		LogLevel:                           "error",
		LogFormat:                          "json",
		DefaultLeaseSeconds:                300,
		RequeueInspectLimit:                50,
		LocalArtifactsDir:                  tb.TempDir(),
		MaxAttemptsDefault:                 5,
		BackoffPolicy:                      "fixed",
		BackoffBaseSeconds:                 1,
		BackoffMaxSeconds:                  3,
		WebhookHmacSecret:                  "bench-secret",
		WorkerAudience:                     "codeq-worker",
		SubscriptionMinIntervalSeconds:     5,
		SubscriptionCleanupIntervalSeconds: 60,
		ResultWebhookMaxAttempts:           3,
		ResultWebhookBaseBackoffSeconds:    1,
		ResultWebhookMaxBackoffSeconds:     2,
		ProducerAuthProvider:               "static",
		ProducerAuthConfig:                 producerCfg,
		WorkerAuthProvider:                 "static",
		WorkerAuthConfig:                   workerCfg,
		PersistenceProvider:                "pebble",
		PersistenceConfig:                  pebbleCfg,
		ProducerStreamAddr:                 producerStreamAddr,
		WorkerStreamAddr:                   workerStreamAddr,
		RateLimit:                          config.RateLimitConfig{},
		// PHASE6_BATCH sets worker batches larger than the default limit.
		Limits: config.LimitsConfig{MaxClaimBatch: 100},
	}
	if err := cfg.Validate(); err != nil {
		tb.Fatalf("validate cfg: %v", err)
	}
	a, err := server.NewApplication(cfg)
	if err != nil {
		tb.Fatalf("NewApplication: %v", err)
	}
	server.SetupMappings(a)
	srv := httptest.NewServer(a.Engine)
	tb.Cleanup(func() {
		srv.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = a.TracingShutdown(ctx)
	})
	if producerStreamAddr != "" || workerStreamAddr != "" {
		time.Sleep(150 * time.Millisecond)
	}
	return srv
}

func TestProducerThroughput_RESTPath(t *testing.T) {
	if testing.Short() {
		t.Skip("throughput tests are long; run without -short")
	}
	srv := newPebbleAppForProducer(t, "")

	httpClient := benchHTTPClient()
	payload := []byte(`{"command":"GENERATE_MASTER","payload":{"bench":true}}`)
	var created atomic.Int64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range phase3Concurrency {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/codeq/tasks", bytes.NewReader(payload))
				req.Header.Set("Authorization", "Bearer "+phase2ProducerToken)
				req.Header.Set("Content-Type", "application/json")
				resp, err := httpClient.Do(req)
				if err != nil {
					return
				}
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusAccepted {
					created.Add(1)
				}
			}
		})
	}

	start := time.Now()
	time.Sleep(phase3Duration)
	close(stop)
	wg.Wait()
	elapsed := time.Since(start)
	rate := float64(created.Load()) / elapsed.Seconds()
	t.Logf("REST: created=%d duration=%s rate=%.0f creates/s",
		created.Load(), elapsed.Round(time.Millisecond), rate)
}

func TestProducerThroughput_StreamPath(t *testing.T) {
	if testing.Short() {
		t.Skip("throughput tests are long; run without -short")
	}
	streamAddr := fmt.Sprintf("127.0.0.1:%d", freePortT(t))
	_ = newPebbleAppForProducer(t, streamAddr)

	cli, err := producerclient.New(producerclient.Config{
		Addr:     streamAddr,
		Token:    phase2ProducerToken,
		Insecure: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer cli.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sess, err := cli.Connect(ctx)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer sess.Close()

	body := []byte(`{"bench":true}`)
	var created atomic.Int64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range phase3Concurrency {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				_, err := sess.Produce(ctx, producerclient.CreateRequest{
					Command: "GENERATE_MASTER",
					Payload: body,
				})
				if err != nil {
					return
				}
				created.Add(1)
			}
		})
	}

	start := time.Now()
	time.Sleep(phase3Duration)
	close(stop)
	wg.Wait()
	elapsed := time.Since(start)
	rate := float64(created.Load()) / elapsed.Seconds()
	t.Logf("STREAM: created=%d duration=%s rate=%.0f creates/s",
		created.Load(), elapsed.Round(time.Millisecond), rate)
}

// TestProducerThroughput_StreamBatchPath measures the Phase 6 / Q3
// producer batch path: 32 goroutines pumping ProduceBatch with batches
// of 16. Net effect is the same total in-flight load as the single
// path but with N requests per stream message.
func TestProducerThroughput_StreamBatchPath(t *testing.T) {
	if testing.Short() {
		t.Skip("throughput tests are long; run without -short")
	}
	streamAddr := fmt.Sprintf("127.0.0.1:%d", freePortT(t))
	_ = newPebbleAppForProducer(t, streamAddr)

	cli, err := producerclient.New(producerclient.Config{
		Addr:     streamAddr,
		Token:    phase2ProducerToken,
		Insecure: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer cli.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sess, err := cli.Connect(ctx)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer sess.Close()

	const batchSize = 16
	body := []byte(`{"bench":true}`)
	var created atomic.Int64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range phase3Concurrency {
		wg.Go(func() {
			reqs := make([]producerclient.CreateRequest, batchSize)
			for i := range reqs {
				reqs[i] = producerclient.CreateRequest{Command: "GENERATE_MASTER", Payload: body}
			}
			for {
				select {
				case <-stop:
					return
				default:
				}
				results, err := sess.ProduceBatch(ctx, reqs)
				if err != nil {
					return
				}
				for _, r := range results {
					if r.Err == nil {
						created.Add(1)
					}
				}
			}
		})
	}

	start := time.Now()
	time.Sleep(phase3Duration)
	close(stop)
	wg.Wait()
	elapsed := time.Since(start)
	rate := float64(created.Load()) / elapsed.Seconds()
	t.Logf("STREAM-BATCH (size=%d): created=%d duration=%s rate=%.0f creates/s",
		batchSize, created.Load(), elapsed.Round(time.Millisecond), rate)
}
