//go:build chaos && unix

package chaos

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"

	"github.com/osvaldoandrade/codeq/internal/testutil/ports"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/producerclient"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

const (
	// commandStreams is the queue of the clients on the streams. The workload has
	// nothing to do with it, so whatever becomes of its tasks came over a stream.
	commandStreams = "chaos-streams"

	streamWorkers   = 3
	streamProducers = 2
	// handlersPerWorker is how many tasks one worker runs at the same time, and
	// callsPerProducer how many creates one producer has open.
	handlersPerWorker = 6
	callsPerProducer  = 2
	// streamLease, in seconds, is much longer than an election and the way to the next
	// leader. So a worker can keep its tasks through a fault, and when a server gives one
	// to somebody else after it, that lease still runs and proves the server wrong.
	streamLease = 15
	// drainOfWorkers bounds how long a worker waits for its handlers when it stops.
	// None of them takes that long.
	drainOfWorkers = 2 * streamLease * time.Second
)

// listenForStreams gives every node a listener for workers and one for producers.
// Clients reach them directly, as they reach the HTTP API.
func (c *Cluster) listenForStreams() error {
	free, err := ports.Free(2 * len(c.ids))
	if err != nil {
		return err
	}
	for i, id := range c.ids {
		n := c.nodes[id]
		n.workerStream = net.JoinHostPort("127.0.0.1", strconv.Itoa(free[2*i]))
		n.producerStream = net.JoinHostPort("127.0.0.1", strconv.Itoa(free[2*i+1]))
		n.env = append(n.env, "WORKER_STREAM_ADDR="+n.workerStream, "PRODUCER_STREAM_ADDR="+n.producerStream)
	}
	return nil
}

// streamClients are workers and producers as a user writes them, with the clients of
// this repository. Each has the addresses of all nodes and is never told of a fault.
type streamClients struct {
	s *scenario
	// history is what they did. finish adds it to that of the scenario.
	history   *History
	names     []string
	producers []*streamProducer
	workers   []*streamWorker
	log       *os.File

	stopProducing chan struct{}
	stopWorking   context.CancelFunc
	producing     sync.WaitGroup
	// ended gets what Run returned, of every worker.
	ended chan error
	// back are the times from each fault until all of them were back.
	back []time.Duration
}

// startStreams starts the clients and waits until each of them has done something.
func (s *scenario) startStreams() (*streamClients, bool) {
	s.more = append(s.more, commandStreams)
	ctx, cancel := context.WithCancel(context.Background())
	c := &streamClients{
		s: s, history: &History{}, stopProducing: make(chan struct{}), stopWorking: cancel,
		ended: make(chan error, streamWorkers),
	}
	// The clients say there which node they talk to and why they leave it.
	log, err := os.Create(filepath.Join(s.dir, "stream-clients.log"))
	if err != nil {
		s.problem("%v", err)
		return c, false
	}
	c.log = log
	var workerAddrs, producerAddrs []string
	nodeOf := map[string]string{}
	for _, id := range s.cluster.ids {
		n := s.cluster.nodes[id]
		workerAddrs, producerAddrs = append(workerAddrs, n.workerStream), append(producerAddrs, n.producerStream)
		nodeOf[n.workerStream], nodeOf[n.producerStream] = id, id
	}
	for i := range streamWorkers {
		name := "stream-worker-" + strconv.Itoa(i+1)
		w := &streamWorker{name: name, history: c.history, tap: newWiretap(nodeOf), rng: stream(s.seed, name), open: map[string]Op{}, running: map[string]string{}}
		w.tap.renewed = w.renewed
		// Every other worker takes its tasks in batches, and so reports in batches.
		client, err := workerclient.New(workerclient.Config{
			Addr: strings.Join(workerAddrs, ","), Token: workerToken(i), WorkerID: name, Commands: []string{commandStreams},
			Concurrency: handlersPerWorker, BatchSize: 1 + i%2, LeaseSeconds: streamLease, DrainTimeout: drainOfWorkers,
			OnSettled: w.settled, Insecure: true, DialOptions: w.tap.options(), Logger: c.logger(name),
		})
		if err != nil {
			s.problem("%s: %v", name, err)
			return c, false
		}
		w.client = client
		c.workers, c.names = append(c.workers, w), append(c.names, name)
		go func() {
			err := client.Run(ctx, w.handle)
			if err == nil && ctx.Err() == nil {
				err = errors.New("Run has returned before its context ended")
			}
			if err != nil {
				err = fmt.Errorf("%s: %w", name, err)
			}
			c.ended <- err
		}()
	}
	for i := range streamProducers {
		name := "stream-producer-" + strconv.Itoa(i+1)
		p := &streamProducer{name: name, history: c.history, tap: newWiretap(nodeOf)}
		client, err := producerclient.New(producerclient.Config{
			Addr: strings.Join(producerAddrs, ","), Token: producerToken, Insecure: true, DialOptions: p.tap.options(), Logger: c.logger(name),
		})
		if err != nil {
			s.problem("%s: %v", name, err)
			return c, false
		}
		p.client = client
		c.producers, c.names = append(c.producers, p), append(c.names, name)
		for call := range callsPerProducer {
			c.producing.Add(1)
			go func() {
				defer c.producing.Done()
				p.produce(fmt.Sprintf("%s-%d", name, call+1), stream(s.seed, name+strconv.Itoa(call)), c.stopProducing)
			}()
		}
	}
	return c, c.settle("the start")
}

func (c *streamClients) logger(name string) *slog.Logger {
	return slog.New(slog.NewTextHandler(c.log, &slog.HandlerOptions{Level: slog.LevelDebug})).With("client", name)
}

// settle waits until the cluster takes writes again after the last fault, and until
// every client has begun and ended something since then. Nobody helps a client: one
// that stays on a node that has nothing for it, or that gives up, is not back.
func (c *streamClients) settle(after string) bool {
	s, since := c.s, time.Now()
	if !s.settle(after) {
		return false
	}
	for {
		select {
		case err := <-c.ended:
			c.ended <- nil // finish waits for as many as there are workers
			s.problem("%v", err)
			return false
		default:
		}
		missing := notBackSince(c.history.Ops(), c.names, since)
		if len(missing) == 0 {
			took := time.Since(since)
			c.back = append(c.back, took)
			s.t.Logf("every client on a stream is back %s after %s, %s", took.Round(time.Millisecond), after, c.whereabouts())
			return true
		}
		if time.Since(since) > *flagRecovery {
			s.stalled = true
			s.problem("stream-client-not-back: %s did nothing that the server acknowledged within %s after %s, although the cluster takes writes: %s",
				strings.Join(missing, ", "), *flagRecovery, after, c.whereabouts())
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// whereabouts says to which node each client opened its last stream.
func (c *streamClients) whereabouts() string {
	var parts []string
	for _, w := range c.workers {
		parts = append(parts, w.name+" on "+w.tap.at())
	}
	for _, p := range c.producers {
		parts = append(parts, p.name+" on "+p.tap.at())
	}
	return strings.Join(parts, ", ")
}

// finish stops the producers, lets the workers empty their queue, stops them too and
// adds what all of them did to the history that the checker judges.
func (c *streamClients) finish() {
	s := c.s
	if c.log != nil {
		defer func() { _ = c.log.Close() }()
	}
	// A scenario that stopped in the middle of a fault has left it in place.
	if s.stalled || len(s.problems) > 0 {
		if err := s.undoEverything(); err != nil {
			s.problem("%v", err)
		}
	}
	close(c.stopProducing)
	c.producing.Wait()
	if !c.drain() {
		s.t.Logf("the queue of the streams did not drain; the checker reports what is left")
		s.more = nil // without workers it does not drain in finale either
	}
	c.stopWorking()
	for range c.workers {
		if err := <-c.ended; err != nil {
			s.problem("%v", err)
		}
	}
	for _, w := range c.workers {
		_ = w.client.Close()
	}
	for _, p := range c.producers {
		_ = p.client.Close()
	}
	c.handOver()
}

// drain waits until no node lists a task of the streams that waits or is in progress,
// twice in a row. When a client has not come back from a fault there is less to wait for.
func (c *streamClients) drain() bool {
	bound := drainTimeout
	if c.s.stalled {
		bound = 2 * *flagRecovery
	}
	quiet := 0
	for started := time.Now(); quiet < 2 && time.Since(started) < bound; time.Sleep(100 * time.Millisecond) {
		quiet++
		if !c.s.nothingListedIn([]string{commandStreams}) {
			quiet = 0
		}
	}
	return quiet == 2
}

// handOver adds the operations of the clients to the history of the scenario. The
// stream answers a create with nothing but the ID of its task, so what the checker
// wants to know of the task comes from a node that has it. If none does, the
// acknowledged create stands with its ID alone, and the checker asks for its task.
func (c *streamClients) handOver() {
	s, ops := c.s, c.history.Ops()
	for i := range ops {
		if op := &ops[i]; op.Kind == KindCreate && op.Outcome == Ack {
			op.Task = s.readAnywhere(op.Task)
		}
		s.history.Append(ops[i])
	}
	tally := Summarize(ops, s.options())
	slices.Sort(c.back)
	longest := time.Duration(0)
	if n := len(c.back); n > 0 {
		longest = c.back[n-1]
	}
	s.t.Logf("over the streams: %d creates, %d of them acknowledged; %d deliveries, %d tasks delivered more than once; "+
		"%d results acknowledged, %d refused, %d without an answer that says so; all clients were back at most %s after a fault",
		count(tally, KindCreate), tally.Counts[KindCreate][Ack],
		tally.Deliveries, tally.Redelivered, tally.Counts[KindResult][Ack], tally.Counts[KindResult][Rejected], tally.Counts[KindResult][Unknown], longest.Round(time.Millisecond))
}

func count(t Tally, kind Kind) int {
	n := 0
	for _, of := range t.Counts[kind] {
		n += of
	}
	return n
}

// readAnywhere returns a task as the first node that has it returns it, and what is
// known of it already when none has.
func (s *scenario) readAnywhere(known *Task) *Task {
	for _, node := range s.cluster.ids {
		if t, found, err := s.api.GetTask(node, known.ID); err == nil && found {
			return &t
		}
	}
	return known
}

// ---------- a producer ----------

type streamProducer struct {
	name    string
	client  *producerclient.Client
	history *History
	tap     *wiretap
}

// produce creates tasks until it is told to stop, one call after the other. A call
// lasts as long as the client tries: the producer never sends a create itself again.
func (p *streamProducer) produce(name string, rng *rand.Rand, stop <-chan struct{}) {
	for n := 1; pause(stop, between(rng, 200*time.Millisecond, 700*time.Millisecond)); n++ {
		size := 1
		if rng.IntN(5) == 0 {
			size = 2 + rng.IntN(3)
		}
		ops, requests := make([]Op, size), make([]producerclient.CreateRequest, size)
		for i := range ops {
			logical := fmt.Sprintf("%s-%d-%d", name, n, i+1)
			ops[i] = Op{Kind: KindCreate, Client: p.name, Node: p.tap.at(), Logical: logical, Command: commandStreams, Batched: size > 1}
			requests[i] = producerclient.CreateRequest{Command: commandStreams, Payload: []byte(mustJSON(payload{K: logical})), MaxAttempts: maxAttempts}
			switch rng.IntN(3) { // otherwise the client chooses an ID
			case 0:
				ops[i].TaskID = "t-" + logical
				requests[i].TaskID = ops[i].TaskID
			case 1:
				ops[i].IdemKey = "i-" + logical
				requests[i].IdempotencyKey = ops[i].IdemKey
			}
			ops[i].Start = time.Now()
		}
		for i, result := range p.send(requests) {
			op := ops[i]
			op.End, op.Outcome = time.Now(), Ack
			if result.Err != nil {
				op.Outcome, op.Error, op.TaskID = Unknown, result.Err.Error(), result.TaskID
			} else {
				op.Task = &Task{ID: result.TaskID, Command: commandStreams, Logical: op.Logical}
			}
			p.history.Append(op)
		}
	}
}

// send sends one create alone, and several in one batch. An outage may last as long as
// the cluster may take to recover from two faults.
func (p *streamProducer) send(requests []producerclient.CreateRequest) []producerclient.BatchResult {
	ctx, cancel := context.WithTimeout(context.Background(), 2**flagRecovery)
	defer cancel()
	if len(requests) > 1 {
		results, _ := p.client.ProduceBatch(ctx, requests) // every result has its own error
		return results
	}
	id, err := p.client.Produce(ctx, requests[0])
	return []producerclient.BatchResult{{TaskID: id, Err: err}}
}

// ---------- a worker ----------

type streamWorker struct {
	name    string
	client  *workerclient.Client
	history *History
	tap     *wiretap

	mu  sync.Mutex
	rng *rand.Rand
	// open has what the handlers returned and the client has not reported yet, by
	// delivery.
	open map[string]Op
	// running is the latest delivery of each task to a handler.
	running map[string]string
}

// handle runs one task: most of them end at once, some are held through the next
// fault, and a few for longer than a lease, which the client has to renew.
func (w *streamWorker) handle(ctx context.Context, t workerclient.Task) workerclient.Result {
	began := time.Now()
	hold, end, status := w.plan()
	task := &Task{
		ID: t.ID, Command: t.Command, Logical: logicalOf(t.Payload), Status: StatusInProgress, WorkerID: w.name,
		Attempts: t.Attempts, Deferrals: t.Deferrals, MaxAttempts: t.MaxAttempts, CreatedAt: t.CreatedAt.UTC(),
	}
	// The lease began when the server claimed the task, which the client does not tell.
	// What it waited since then, the handler does not have any more.
	leased := w.tap.claimedAt(t.ID, began)
	task.UpdatedAt = leased
	op := Op{
		Kind: KindClaim, Client: w.name, Node: w.tap.at(), Start: leased, End: began, Outcome: Ack,
		Worker: w.name, LeaseSeconds: streamLease, Delivery: w.delivery(t), Task: task,
	}
	w.history.Append(op)
	w.mu.Lock()
	w.running[t.ID] = op.Delivery
	w.mu.Unlock()
	select {
	case <-time.After(hold):
	case <-ctx.Done(): // the lease is lost: the client drops what follows
	}
	done := Op{Kind: end, Client: w.name, Worker: w.name, Delivery: op.Delivery, TaskID: t.ID, Start: time.Now()}
	var result workerclient.Result
	switch {
	case end == KindNack:
		result = workerclient.Nack(0, "chaos")
	case end == KindAbandon:
		result = workerclient.Defer(0, "chaos")
	case status == StatusCompleted:
		result = workerclient.Completed(map[string]string{"token": op.Delivery})
	default:
		result = workerclient.Failed(tokenPrefix + op.Delivery)
	}
	if end == KindResult {
		done.ResultStatus, done.Token = status, op.Delivery
	}
	w.mu.Lock()
	w.open[op.Delivery] = done
	w.mu.Unlock()
	return result
}

// plan says how long the next task takes, and what the handler returns for it: a result
// with a status, a nack, or the task as it was.
func (w *streamWorker) plan() (hold time.Duration, end Kind, status string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	switch roll := w.rng.IntN(100); {
	case roll < 80:
		hold = between(w.rng, 0, 50*time.Millisecond)
	case roll < 96:
		hold = between(w.rng, time.Second, (streamLease-5)*time.Second)
	default:
		hold = between(w.rng, streamLease*time.Second, (streamLease+2)*time.Second)
	}
	switch roll := w.rng.IntN(100); {
	case roll < 6:
		return hold, KindNack, ""
	case roll < 9:
		return hold, KindAbandon, ""
	case roll < 12:
		return hold, KindResult, StatusFailed
	default:
		return hold, KindResult, StatusCompleted
	}
}

// settled is told by the client what became of a delivery. Without an error the
// server has stored it. With one the client may have sent it all the same, more than
// once even, so nobody knows. Only when the lease is lost does the client say which it
// is. If nothing that it sent can have counted, this worker has not given the task back:
// whoever got it while the lease ran got it too early, and the checker has to see that.
func (w *streamWorker) settled(t workerclient.Task, err error) {
	w.mu.Lock()
	op := w.open[w.delivery(t)]
	delete(w.open, op.Delivery)
	w.mu.Unlock()
	op.Node, op.End, op.Outcome = w.tap.at(), time.Now(), Ack
	if err != nil {
		op.Outcome, op.Error = Unknown, err.Error()
	}
	if errors.Is(err, workerclient.ErrLeaseLost) && !errors.Is(err, domain.ErrOutcomeUnknown) {
		op.Outcome = Rejected
	}
	w.history.Append(op)
}

// renewed is told by the wiretap that the server has renewed a lease, which the client
// does not tell its user. One that it renews before the handler has begun is not noted.
func (w *streamWorker) renewed(id string, sent, until time.Time) {
	w.mu.Lock()
	delivery := w.running[id]
	w.mu.Unlock()
	if delivery != "" {
		w.history.Append(Op{
			Kind: KindHeartbeat, Client: w.name, Node: w.tap.at(), Worker: w.name, Delivery: delivery, TaskID: id,
			Start: sent, End: time.Now(), Outcome: Ack, LeaseUntil: until,
		})
	}
}

// delivery names a delivery of a task to this worker. Every one that the task had
// counts as an attempt or as a deferral.
func (w *streamWorker) delivery(t workerclient.Task) string {
	return fmt.Sprintf("%s-%s-%d", w.name, t.ID, t.Attempts+t.Deferrals)
}

func logicalOf(body []byte) string {
	var p payload
	_ = json.Unmarshal(body, &p)
	return p.K
}

// ---------- what goes over the wire ----------

// wiretap notes what the clients do not tell their user and the checker needs: the
// node of the last stream, when the server claimed each task, and how long it has renewed
// each lease.
type wiretap struct {
	nodeOf map[string]string
	// renewed, if set, is called with the task, when the worker asked, and when the lease
	// ends now.
	renewed func(id string, sent, until time.Time)

	mu      sync.Mutex
	node    string
	claimed map[string]time.Time
	// asked is when the worker last asked to renew the lease of a task.
	asked map[string]time.Time
}

func newWiretap(nodeOf map[string]string) *wiretap {
	return &wiretap{nodeOf: nodeOf, node: "no node", claimed: map[string]time.Time{}, asked: map[string]time.Time{}}
}

func (w *wiretap) options() []grpc.DialOption {
	return []grpc.DialOption{grpc.WithStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, open grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		inner, err := open(ctx, desc, cc, method, opts...)
		if err != nil {
			return nil, err
		}
		target := cc.Target()
		w.mu.Lock()
		w.node = w.nodeOf[target[strings.LastIndex(target, "/")+1:]]
		w.mu.Unlock()
		return tapped{inner, w}, nil
	})}
}

func (w *wiretap) at() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.node
}

// claimedAt returns when the server says that it claimed the task for this worker, and
// the given time when that is earlier or the server has not said.
func (w *wiretap) claimedAt(id string, received time.Time) time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	if at, said := w.claimed[id]; said && at.Before(received) {
		return at
	}
	return received.UTC()
}

type tapped struct {
	grpc.ClientStream
	tap *wiretap
}

func (t tapped) SendMsg(m any) error {
	if event, ok := m.(*workerv1.WorkerEvent); ok {
		if beat := event.GetHeartbeat(); beat != nil {
			t.tap.mu.Lock()
			t.tap.asked[beat.GetTaskId()] = time.Now()
			t.tap.mu.Unlock()
		}
	}
	return t.ClientStream.SendMsg(m)
}

func (t tapped) RecvMsg(m any) error {
	if err := t.ClientStream.RecvMsg(m); err != nil {
		return err
	}
	if event, ok := m.(*workerv1.ServerEvent); ok {
		t.tap.note(append(event.GetTaskBatch().GetTasks(), event.GetTask().GetTask())...)
		if beat := event.GetHeartbeatAck(); beat.GetOk() && beat.GetLeaseUntil() != nil && t.tap.renewed != nil {
			t.tap.mu.Lock()
			sent := t.tap.asked[beat.GetTaskId()]
			t.tap.mu.Unlock()
			t.tap.renewed(beat.GetTaskId(), sent, beat.GetLeaseUntil().AsTime())
		}
	}
	return nil
}

func (w *wiretap) note(tasks ...*workerv1.Task) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, t := range tasks {
		if t.GetClaimedAt() != nil {
			w.claimed[t.GetId()] = t.GetClaimedAt().AsTime()
		}
	}
}
