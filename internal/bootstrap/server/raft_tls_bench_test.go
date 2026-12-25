//go:build bench

package server

import (
	"context"
	"crypto/tls"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/testutil/pki"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/config"
	"github.com/osvaldoandrade/codeq/pkg/producerclient"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

const (
	tlsBenchRounds = 90
	tlsBenchWindow = time.Second
	// tlsBenchWaiting bounds the tasks that are created and have not reached a
	// worker. Without a bound the producers outrun the workers, by more or less
	// from run to run, and no two runs do the same work.
	tlsBenchWaiting = 256
)

// TestRaftBench_GRPCWithTLS measures what TLS costs a Raft cluster (ADR 0022).
// It has the cluster of TestRaftBench_GRPC with one shard three times: in
// plaintext, with TLS between the nodes, and with TLS on the streams as well.
//
// The three run side by side. The load goes to one after the other, for a
// short time and many times over, and each round is compared by itself, so
// whatever else the machine does slows down all three alike. The clients talk
// to the leader, because a create that a follower refuses costs processor time
// and replicates nothing.
//
// The nodes do not sync, because the wait for a disk would hide what TLS costs.
//
// The nodes and the clients share the machine: both ends of every connection
// pay for TLS here, and no network hides it. A cluster on three machines
// notices less.
//
// Skipped under -short. Run with:
//
//	go test -tags=bench -v -run='^TestRaftBench_GRPCWithTLS$' -count=1 -timeout=900s ./internal/bootstrap/server
func TestRaftBench_GRPCWithTLS(t *testing.T) {
	if testing.Short() {
		t.Skip("bench is long; run without -short")
	}
	ca := pki.NewCA(t, "cluster")
	files := pki.Write(t, t.TempDir(), ca.Issue(t, "node"), ca)
	stream := config.TLSListenerConfig{CertFile: files.Cert, KeyFile: files.Key}
	raft := config.TLSRaftConfig{TLSListenerConfig: stream, Mode: config.RaftTLSStrict}
	raft.ClientCAFile = files.CA
	clients := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: ca.Pool()}

	plaintext := startTLSBench(t, "plaintext", config.TLSConfig{}, nil)
	clusters := []*tlsBenchCluster{
		plaintext,
		startTLSBench(t, "TLS between the nodes", config.TLSConfig{Raft: raft}, nil),
		startTLSBench(t, "TLS between the nodes and on the streams",
			config.TLSConfig{Raft: raft, ProducerStream: stream, WorkerStream: stream}, clients),
	}
	const warmup = 3
	for round := range warmup + tlsBenchRounds {
		for i := range clusters {
			// Another one begins each round, so none always follows the same.
			c := clusters[(round+i)%len(clusters)]
			if rate, cost := c.load(t); round >= warmup {
				c.rates, c.costs = append(c.rates, rate), append(c.costs, cost)
			}
		}
	}
	for _, c := range clusters {
		_, rate, _ := median(c.rates)
		_, cost, _ := median(c.costs)
		t.Logf("%-42s %.0f tasks/s (%s), %.0f µs of processor time a task (%s)",
			c.name, rate, change(c.rates, plaintext.rates), cost, change(c.costs, plaintext.costs))
	}
}

// tlsBenchCluster is a cluster and the clients of its leader.
type tlsBenchCluster struct {
	name     string
	leader   *grpcNode
	sessions []*producerclient.Session
	worker   *workerclient.Client
	// rates and costs are what each window measured: tasks a second, and the
	// microseconds of processor time that this process, which is the three nodes
	// and their clients, spent on a task.
	rates, costs []float64
}

// startTLSBench starts a cluster with the tls block security. The clients
// speak plaintext when their configuration is nil.
func startTLSBench(t *testing.T, name string, security config.TLSConfig, clients *tls.Config) *tlsBenchCluster {
	t.Helper()
	nodes, stop := startGRPCCluster(t, 3, 1, false, func(cfg *config.Config) { cfg.TLS = security })
	t.Cleanup(stop)
	c := &tlsBenchCluster{name: name}
	wait.Until(t, time.Minute, "a leader", func() bool {
		i := slices.IndexFunc(nodes, func(n *grpcNode) bool { return n.app.RaftGroups[0].IsLeader() })
		if i >= 0 {
			c.leader = nodes[i]
		}
		return i >= 0
	})
	for range 4 {
		producer, err := producerclient.New(producerclient.Config{
			Addr: c.leader.producerAddr, Token: "dev-token", TLS: clients, Insecure: clients == nil,
		})
		if err != nil {
			t.Fatalf("%s: producerclient.New: %v", name, err)
		}
		session, err := producer.Connect(t.Context())
		if err != nil {
			t.Fatalf("%s: connect: %v", name, err)
		}
		t.Cleanup(func() { _ = session.Close() })
		c.sessions = append(c.sessions, session)
	}
	worker, err := workerclient.New(workerclient.Config{
		Addr: c.leader.workerAddr, Token: "dev-token", TLS: clients, Insecure: clients == nil,
		Commands: []string{"GENERATE_MASTER"}, Concurrency: 128, LeaseSeconds: 60,
	})
	if err != nil {
		t.Fatalf("%s: workerclient.New: %v", name, err)
	}
	t.Cleanup(func() { _ = worker.Close() })
	c.worker = worker
	return c
}

// load keeps the cluster busy for one window, and measures it until the server
// has completed every task of it. Each window does all of its own work, then,
// and none of another one's, and a result that the server refuses ends the
// benchmark instead of counting as a task.
func (c *tlsBenchCluster) load(t *testing.T) (rate, cost float64) {
	t.Helper()
	ctx, stop := context.WithCancel(t.Context())
	// waiting has an entry for each task that has not reached the worker.
	waiting, ended := make(chan struct{}, tlsBenchWaiting), make(chan struct{})
	defer func() {
		stop()
		<-ended
	}()
	started, spent, before := time.Now(), processorTime(t), completedTasks(t)
	go func() {
		defer close(ended)
		defer stop()
		err := c.worker.Run(ctx, func(context.Context, workerclient.Task) workerclient.Result {
			select {
			case <-waiting:
			case <-ctx.Done():
			}
			return workerclient.Completed(map[string]any{"ok": true})
		})
		if ctx.Err() == nil {
			t.Errorf("%s: the worker stopped: %v", c.name, err)
		}
	}()
	tasks := c.create(ctx, t, started.Add(tlsBenchWindow), waiting)
	if t.Failed() {
		t.FailNow()
	}
	wait.Until(t, time.Minute, "the server to complete every task", func() bool { return completedTasks(t)-before >= tasks })
	elapsed, used := time.Since(started), processorTime(t)-spent
	return tasks / elapsed.Seconds(), float64(used.Microseconds()) / tasks
}

// create creates tasks until the time is up, and at least one for each
// producer. It returns how many there are.
func (c *tlsBenchCluster) create(ctx context.Context, t *testing.T, until time.Time, waiting chan<- struct{}) float64 {
	t.Helper()
	request := producerclient.CreateRequest{Command: "GENERATE_MASTER", Payload: []byte(`{"bench":true}`)}
	var created atomic.Int64
	var producers sync.WaitGroup
	for i := range 128 {
		session := c.sessions[i%len(c.sessions)]
		producers.Go(func() {
			for more := true; more; more = time.Now().Before(until) {
				select {
				case waiting <- struct{}{}:
				case <-ctx.Done():
					return
				}
				if _, err := session.Produce(ctx, request); err != nil {
					t.Errorf("%s: create: %v", c.name, err)
					return
				}
				created.Add(1)
			}
		})
	}
	producers.Wait()
	return float64(created.Load())
}

// completedTasks returns how many tasks have been completed in this process.
// The leader counts each once, and only one cluster at a time has any.
func completedTasks(t *testing.T) float64 {
	t.Helper()
	return labeledValue(t, "codeq_task_completed_total", map[string]string{"command": "GENERATE_MASTER", "status": "COMPLETED"})
}

// processorTime returns the processor time that this process has used.
func processorTime(t *testing.T) time.Duration {
	t.Helper()
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		t.Fatalf("getrusage: %v", err)
	}
	return time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
}

// median returns the median of values, and the two values between which it
// would lie, with a confidence of 95%, if there were no end of rounds. A busy
// machine scatters the rounds, and these two say how much that matters: their
// distance from the median of n values is the one of a binomial distribution,
// 1.96 times half the root of n, whatever the distribution of the values is.
func median(values []float64) (low, middle, high float64) {
	sorted := slices.Sorted(slices.Values(values))
	half, reach := len(sorted)/2, int(math.Ceil(0.98*math.Sqrt(float64(len(sorted)))))
	return sorted[half-reach], sorted[half], sorted[half+reach]
}

// change says how values differ from base, round by round.
func change(values, base []float64) string {
	percent := make([]float64, len(values))
	for i := range values {
		percent[i] = 100 * (values[i]/base[i] - 1)
	}
	low, middle, high := median(percent)
	return fmt.Sprintf("%+.1f%%, 95%% confidence %+.1f%% to %+.1f%%", middle, low, high)
}
