//go:build chaos && unix

package chaos

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"

	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/testutil/ports"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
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
		w := &streamWorker{name: name, history: c.history, tap: newWiretap(nodeOf, name, c.history), rng: stream(s.seed, name), open: map[string]Op{}, running: map[string]string{}}
		w.tap.told = w.told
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
		p := &streamProducer{name: name, history: c.history, tap: newWiretap(nodeOf, name, c.history)}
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
//
// A cluster that takes no writes over HTTP does not hide which clients of the streams are
// not back either.
func (c *streamClients) settle(after string) bool {
	s, since, cluster := c.s, time.Now(), "the cluster takes writes"
	if !s.settle(after) {
		cluster = "the cluster takes no writes over HTTP"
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
			return !s.stalled
		}
		if time.Since(since) > *flagRecovery {
			s.stalled = true
			s.problem("stream-client-not-back: %s did nothing that the server acknowledged within %s after %s, and %s: %s",
				strings.Join(missing, ", "), time.Since(since).Round(time.Millisecond), after, cluster, c.whereabouts())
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
	s.t.Logf("what the servers refused on the streams: %s", refusals(ops))
}

// refusals counts what the servers refused, by what it was and why.
func refusals(ops []Op) string {
	counts := map[string]int{}
	for i := range ops {
		if op := &ops[i]; op.Kind == KindRefusal {
			counts[fmt.Sprintf("%s %s", op.Refused, op.Error)]++
		}
	}
	var all []string
	for _, what := range sortedKeys(counts) {
		all = append(all, fmt.Sprintf("%d x %s", counts[what], what))
	}
	return cmp.Or(strings.Join(all, ", "), "nothing")
}

func count(t Tally, kind Kind) int {
	n := 0
	for _, of := range t.Counts[kind] {
		n += of
	}
	return n
}

// readAnywhere returns a task as the first node that has it returns it. When none does,
// it returns what is known already, which has no creation time.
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
			op.End, op.Outcome, op.Status, op.Error = time.Now(), Ack, 0, ""
			if result.Err != nil {
				ans := answerOf(result.Err)
				op.Outcome, op.Status, op.Error, op.TaskID = ans.outcome(), ans.status, ans.reason(), result.TaskID
			} else {
				op.Task = &Task{ID: result.TaskID, Command: commandStreams, Logical: op.Logical}
			}
			p.history.Append(op)
		}
	}
}

// answerOf returns the error of a client as the answer that the HTTP API has for it, so
// that one rule judges both. An error that does not come from the server, or that leaves
// open whether an earlier try was applied, keeps its code when it has one, and says
// nothing about the outcome.
func answerOf(err error) answer {
	var why *domain.Error
	if !errors.As(err, &why) {
		return answer{err: err}
	}
	ans := answerWith(why.Code)
	if errors.Is(err, domain.ErrOutcomeUnknown) {
		ans.err = errors.New(why.Code)
	}
	return ans
}

// answerWith returns the answer that the HTTP API has for a code.
func answerWith(code string) answer {
	return answer{status: apierror.Status(code), body: []byte(mustJSON(map[string]string{"error": code}))}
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
		ans := answerOf(err)
		op.Outcome, op.Status, op.Error = Unknown, ans.status, ans.reason()
	}
	if errors.Is(err, workerclient.ErrLeaseLost) && !errors.Is(err, domain.ErrOutcomeUnknown) {
		op.Outcome = Rejected
	}
	w.history.Append(op)
}

// told gets from the wiretap what the server has said of a lease, as the heartbeat that
// it answers. The client does not tell its user. What comes before the handler has begun
// is not noted: nobody knows yet to which delivery it belongs.
func (w *streamWorker) told(op Op) {
	w.mu.Lock()
	op.Delivery, op.Worker = w.running[op.TaskID], w.name
	w.mu.Unlock()
	if op.Delivery != "" {
		w.history.Append(op)
	}
}

func (w *streamWorker) delivery(t workerclient.Task) string {
	return deliveryTo(w.name, t.ID, t.Attempts+t.Deferrals)
}

// deliveryTo names the n-th delivery of a task, which went to that worker. Every one that
// the task had counts as an attempt or as a deferral.
func deliveryTo(worker, taskID string, n int) string {
	return fmt.Sprintf("%s-%s-%d", worker, taskID, n)
}

func logicalOf(body []byte) string {
	var p payload
	_ = json.Unmarshal(body, &p)
	return p.K
}

// ---------- what goes over the wire ----------

// wiretap notes what the clients do not tell their user and the checker needs: the
// node of the last stream, when the server claimed each task, what it said of each lease,
// and everything that it refused.
type wiretap struct {
	nodeOf  map[string]string
	client  string
	history *History
	// told, if set, gets what the server says of a lease, as a heartbeat without the
	// delivery that it is for.
	told func(Op)

	mu      sync.Mutex
	node    string
	claimed map[string]time.Time
	// asked has the heartbeat of each task that waits for its answer, the first one if
	// there are several.
	asked map[string]heartbeat
	// came has the deliveries that the server has sent. A client gives its user a task
	// once, however often it comes.
	came map[string]bool
}

// heartbeat is when a worker asked to keep a task, and for how long.
type heartbeat struct {
	at     time.Time
	extend time.Duration
}

func newWiretap(nodeOf map[string]string, client string, history *History) *wiretap {
	return &wiretap{nodeOf: nodeOf, client: client, history: history, node: "no node", claimed: map[string]time.Time{}, asked: map[string]heartbeat{}, came: map[string]bool{}}
}

func (w *wiretap) options() []grpc.DialOption {
	return []grpc.DialOption{grpc.WithStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, open grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		inner, err := open(ctx, desc, cc, method, opts...)
		if err != nil {
			return nil, err
		}
		target := cc.Target()
		node := w.nodeOf[target[strings.LastIndex(target, "/")+1:]]
		w.mu.Lock()
		w.node = node
		w.mu.Unlock()
		return tapped{inner, w, node}, nil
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

// tapped is one stream, and the node that it goes to.
type tapped struct {
	grpc.ClientStream
	tap  *wiretap
	node string
}

func (t tapped) SendMsg(m any) error {
	if event, ok := m.(*workerv1.WorkerEvent); ok && event.GetHeartbeat() != nil {
		t.tap.asks(event.GetHeartbeat())
	}
	return t.ClientStream.SendMsg(m)
}

func (t tapped) RecvMsg(m any) error {
	if err := t.ClientStream.RecvMsg(m); err != nil {
		t.ended(err)
		return err
	}
	switch event := m.(type) {
	case *workerv1.ServerEvent:
		t.toWorker(event)
	case *producerv1.ServerEvent:
		t.toProducer(event)
	}
	return nil
}

// endings are the codes with which a server sends a client away for good, and the
// status that the HTTP API has for the same. Any other code is that of a connection
// that broke, or of a node that stops.
var endings = map[codes.Code]int{
	codes.Unauthenticated:    http.StatusUnauthorized,
	codes.PermissionDenied:   http.StatusForbidden,
	codes.InvalidArgument:    http.StatusBadRequest,
	codes.FailedPrecondition: http.StatusBadRequest,
	codes.ResourceExhausted:  http.StatusRequestEntityTooLarge,
	codes.Unimplemented:      http.StatusNotImplemented,
}

// ended notes that the server has ended the stream because of the client.
func (t tapped) ended(err error) {
	st, _ := grpcstatus.FromError(err)
	if code, refused := endings[st.Code()]; refused {
		now := time.Now()
		t.tap.history.Append(Op{
			Kind: KindRefusal, Refused: KindStream, Client: t.tap.client, Node: t.node,
			Start: now, End: now, Outcome: Rejected, Status: code, Error: st.Code().String() + ": " + st.Message(),
		})
	}
}

// refusal is the message of that name, which the packages of both streams have.
type refusal interface{ GetCode() string }

// refused notes that the server refuses something that the client asked for. A refusal
// without a code is a failure of the server, as an unknown code is over HTTP.
func (t tapped) refused(asked Kind, taskID string, why refusal) {
	ans, now := answerWith(why.GetCode()), time.Now()
	t.tap.history.Append(Op{
		Kind: KindRefusal, Refused: asked, Client: t.tap.client, Node: t.node, TaskID: taskID,
		Start: now, End: now, Outcome: ans.outcome(), Status: ans.status, Error: why.GetCode(),
	})
}

// settled is what the answers to the end of a delivery have in common.
type settled interface {
	GetTaskId() string
	GetOk() bool
	GetRefusal() *workerv1.Refusal
}

func (t tapped) answers(asked Kind, ack settled) {
	if !ack.GetOk() || ack.GetRefusal() != nil {
		t.refused(asked, ack.GetTaskId(), ack.GetRefusal())
	}
}

// toWorker notes what an event tells a worker. Of a Drain there is nothing to note: it
// costs a client its stream, and settle asks whether it finds the next one.
func (t tapped) toWorker(event *workerv1.ServerEvent) {
	switch e := event.Event.(type) {
	case *workerv1.ServerEvent_Task:
		t.tap.note(e.Task.GetTask())
	case *workerv1.ServerEvent_TaskBatch:
		t.tap.note(e.TaskBatch.GetTasks()...)
	case *workerv1.ServerEvent_ReadyRefused:
		t.refused(KindClaim, "", e.ReadyRefused.GetRefusal())
	case *workerv1.ServerEvent_ResultAck:
		t.answers(KindResult, e.ResultAck)
	case *workerv1.ServerEvent_ResultAckBatch:
		for _, ack := range e.ResultAckBatch.GetAcks() {
			t.answers(KindResult, ack)
		}
	case *workerv1.ServerEvent_NackAck:
		t.answers(KindNack, e.NackAck)
	case *workerv1.ServerEvent_DeferAck:
		t.answers(KindAbandon, e.DeferAck)
	case *workerv1.ServerEvent_AbandonAck:
		t.answers(KindAbandon, e.AbandonAck)
	case *workerv1.ServerEvent_HeartbeatAck:
		t.lease(e.HeartbeatAck)
	case *workerv1.ServerEvent_TaskCancel:
		now := time.Now()
		t.tap.told(Op{Kind: KindHeartbeat, Client: t.tap.client, Node: t.node, TaskID: e.TaskCancel.GetTaskId(), Start: now, End: now, Outcome: Ack, CancelRequested: true})
	case *workerv1.ServerEvent_Error:
		t.refused(KindStream, "", e.Error.GetRefusal())
	}
}

// toProducer notes what an event tells a producer.
func (t tapped) toProducer(event *producerv1.ServerEvent) {
	acks := event.GetCreateAckBatch().GetAcks()
	if ack := event.GetCreateAck(); ack != nil {
		acks = []*producerv1.CreateAck{ack}
	}
	for _, ack := range acks {
		if !ack.GetOk() || ack.GetRefusal() != nil {
			t.refused(KindCreate, ack.GetTaskId(), ack.GetRefusal())
		}
	}
	if event.GetError() != nil {
		t.refused(KindStream, "", event.GetError().GetRefusal())
	}
}

// lease notes what the server says of a lease. When it has renewed it, the lease lasts as
// long as the worker has asked for, whatever the answer says, or longer if the answer does.
//
// An answer that no heartbeat waits for is not noted at all. The server knows a worker by its
// name, so it is about an earlier delivery of the task to the same worker (note has dropped
// that heartbeat), and says nothing of the one that runs now.
func (t tapped) lease(ack *workerv1.HeartbeatAck) {
	id := ack.GetTaskId()
	t.tap.mu.Lock()
	sent, known := t.tap.asked[id]
	delete(t.tap.asked, id)
	t.tap.mu.Unlock()
	if !known {
		return
	}
	op := Op{Kind: KindHeartbeat, Client: t.tap.client, Node: t.node, TaskID: id, Start: sent.at, End: time.Now(), Outcome: Ack, CancelRequested: ack.GetCancelRequested()}
	if !ack.GetOk() || ack.GetRefusal() != nil {
		ans := answerWith(ack.GetRefusal().GetCode())
		op.Outcome, op.Status, op.Error = ans.outcome(), ans.status, ack.GetRefusal().GetCode()
		t.refused(KindHeartbeat, id, ack.GetRefusal())
	} else {
		op.LeaseUntil = later(sent.at.Add(sent.extend), ack.GetLeaseUntil().AsTime())
	}
	t.tap.told(op)
}

// asks notes a heartbeat. One whose answer never came stays the one that counts: then
// the lease is taken to end sooner than it does, and never later.
func (w *wiretap) asks(beat *workerv1.Heartbeat) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, waits := w.asked[beat.GetTaskId()]; !waits {
		w.asked[beat.GetTaskId()] = heartbeat{at: time.Now(), extend: time.Duration(beat.GetExtendSeconds()) * time.Second}
	}
}

func (w *wiretap) note(tasks ...*workerv1.Task) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, t := range tasks {
		delete(w.asked, t.GetId()) // that was about an earlier delivery
		if t.GetClaimedAt() != nil {
			w.claimed[t.GetId()] = t.GetClaimedAt().AsTime()
		}
		name := deliveryTo(w.client, t.GetId(), int(t.GetAttempts()+t.GetDeferrals()))
		if w.came[name] {
			now := time.Now()
			w.history.Append(Op{
				Kind: KindClaim, Client: w.client, Node: w.node, Start: now, End: now, Outcome: Ack, Worker: w.client, Delivery: name,
				Task: &Task{ID: t.GetId(), Command: t.GetCommand(), Logical: logicalOf(t.GetPayload()), Status: StatusInProgress, WorkerID: w.client},
			})
		}
		w.came[name] = true
	}
}
