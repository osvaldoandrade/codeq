//go:build bench

package bench

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/producerclient"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

// BenchmarkIdleDelivery measures how long a new task takes to reach a worker
// that is already waiting for one: from the moment the producer sends the
// create to the moment the worker has the task. It reports the median and the
// 99th percentile; ns/op would only show the pauses between two tasks.
// create-p99-ms is the round trip of the creates alone, the control: on a busy
// machine it grows as well, and what it explains is not the wait of the claim.
//
//	go test -tags=bench -run='^$' -bench='^BenchmarkIdleDelivery$' -benchtime=500x ./internal/bench
//
// A task is created only once the previous one was delivered and the worker
// had time to ask again, and the pause is random, so that a server that polls
// is hit at any point of its interval.
func BenchmarkIdleDelivery(b *testing.B) {
	for _, slots := range []int{1, 1000} {
		b.Run(fmt.Sprintf("worker-stream/slots=%d", slots), func(b *testing.B) {
			producerAddr := fmt.Sprintf("127.0.0.1:%d", freePortT(b))
			workerAddr := fmt.Sprintf("127.0.0.1:%d", freePortT(b))
			newPebbleAppForProducerWithWorker(b, producerAddr, workerAddr)
			measureIdleDelivery(b, produceOn(b, producerAddr), streamDeliveries(b, workerAddr, slots), 50*time.Millisecond)
		})
	}
	b.Run("long-poll", func(b *testing.B) {
		producerAddr := fmt.Sprintf("127.0.0.1:%d", freePortT(b))
		srv := newPebbleAppForProducerWithWorker(b, producerAddr, "")
		measureIdleDelivery(b, produceOn(b, producerAddr), longPollDeliveries(b, srv.URL), 250*time.Millisecond)
	})
}

// measureIdleDelivery creates one task at a time. spread is the poll interval
// the pauses have to cover.
func measureIdleDelivery(b *testing.B, produce func(), deliveries <-chan time.Time, spread time.Duration) {
	b.Helper()
	const settle = 20 * time.Millisecond // the worker reports its result and asks again
	var delivered, created []time.Duration
	for b.Loop() {
		time.Sleep(settle + rand.N(spread))
		start := time.Now()
		produce()
		created = append(created, time.Since(start))
		delivered = append(delivered, (<-deliveries).Sub(start))
	}
	b.ReportMetric(0, "ns/op")
	b.ReportMetric(percentileMS(delivered, 50), "p50-ms")
	b.ReportMetric(percentileMS(delivered, 99), "p99-ms")
	b.ReportMetric(percentileMS(created, 99), "create-p99-ms")
}

func percentileMS(took []time.Duration, p int) float64 {
	slices.Sort(took)
	return took[(len(took)-1)*p/100].Seconds() * 1000
}

func produceOn(b *testing.B, addr string) func() {
	b.Helper()
	cli, err := producerclient.New(producerclient.Config{Addr: addr, Token: phase2ProducerToken, Insecure: true})
	if err != nil {
		b.Fatalf("producerclient.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	sess, err := cli.Connect(ctx)
	if err != nil {
		b.Fatalf("producer Connect: %v", err)
	}
	b.Cleanup(func() {
		sess.Close()
		cancel()
		_ = cli.Close()
	})
	return func() {
		req := producerclient.CreateRequest{Command: "GENERATE_MASTER", Payload: []byte(`{"bench":true}`)}
		if _, err := sess.Produce(ctx, req); err != nil {
			b.Errorf("produce: %v", err)
		}
	}
}

// streamDeliveries runs one worker stream with the given number of idle slots
// and reports when each task arrives.
func streamDeliveries(b *testing.B, addr string, slots int) <-chan time.Time {
	b.Helper()
	cli, err := workerclient.New(workerclient.Config{
		Addr: addr, Token: phase2WorkerToken, Insecure: true, Commands: []string{"GENERATE_MASTER"}, Concurrency: slots, LeaseSeconds: 300,
	})
	if err != nil {
		b.Fatalf("workerclient.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	b.Cleanup(func() {
		cancel()
		_ = cli.Close()
	})
	deliveries := make(chan time.Time, 1)
	go func() {
		_ = cli.Run(ctx, func(context.Context, workerclient.Task) workerclient.Result {
			deliveries <- time.Now()
			return workerclient.Completed(nil)
		})
	}()
	time.Sleep(200 * time.Millisecond) // every slot has asked for a task
	return deliveries
}

// longPollDeliveries claims over HTTP with waitSeconds, on one connection.
func longPollDeliveries(b *testing.B, baseURL string) <-chan time.Time {
	b.Helper()
	client := benchHTTPClient()
	client.Timeout = 0
	ctx, cancel := context.WithCancel(context.Background())
	b.Cleanup(func() {
		cancel()
		client.CloseIdleConnections()
	})
	post := func(path, body string) (int, []byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+path, strings.NewReader(body))
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("Authorization", "Bearer "+phase2WorkerToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer func() { _ = resp.Body.Close() }()
		raw, err := io.ReadAll(resp.Body)
		return resp.StatusCode, raw, err
	}
	deliveries := make(chan time.Time, 1)
	go func() {
		for ctx.Err() == nil {
			status, raw, err := post("/v1/codeq/tasks/claim", `{"commands":["GENERATE_MASTER"],"leaseSeconds":300,"waitSeconds":30}`)
			if err != nil || status != http.StatusOK {
				continue
			}
			deliveries <- time.Now()
			var task struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(raw, &task) == nil {
				_, _, _ = post("/v1/codeq/tasks/"+task.ID+"/result", `{"status":"COMPLETED","result":{"ok":true}}`)
			}
		}
	}()
	time.Sleep(200 * time.Millisecond)
	return deliveries
}
