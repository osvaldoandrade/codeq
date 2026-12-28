package workerclient

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bytedance/sonic"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
)

// Handler processes one task and returns the disposition. Implementations
// must be safe for concurrent invocation — Client.Run will fan out up to
// Config.Concurrency calls in parallel.
//
// ctx is in the trace the task was created in. A program that has set a
// tracer provider (otel.SetTracerProvider) gets one span around each call, a
// child of the span that created the task. Without a provider nothing is
// recorded, and the requests a handler makes with ctx still carry the trace.
//
// ctx ends when the handler returns, when Run ends, and when somebody asks to
// cancel the task, possibly before the handler is called. In the last case its
// cause is ErrCancelRequested, and a handler that stops for it returns
// Cancelled. One that goes on returns what became of the work, and that is how
// the task ends.
type Handler func(ctx context.Context, t Task) Result

// Config controls Client behavior. Addr and Token are required; the
// rest have sensible defaults documented per-field.
type Config struct {
	// Addr is the gRPC dial target of the codeq worker stream server
	// (e.g. "localhost:9091"). Required.
	Addr string

	// Token is the bearer token presented in Hello. Required.
	Token string

	// WorkerID identifies this worker for lease ownership. If empty the
	// server uses the JWT subject from Token.
	WorkerID string

	// Commands restricts what this worker pulls. nil/empty means the
	// commands that the token's eventTypes claim lists. "*" lists none, so
	// with a token that has nothing else Commands is required: the server
	// refuses a claim for no command, and Run returns the reason.
	Commands []string

	// Concurrency is the number of in-flight tasks the client maintains.
	// Defaults to 1. Each slot holds one Ready→Task(s)→Result(s) cycle.
	Concurrency int

	// LeaseSeconds is sent on each Ready. 0 means "server default".
	LeaseSeconds int

	// BatchSize controls how many tasks each slot tries to claim per
	// Ready, and how many Results coalesce into one ResultBatch. 0/1
	// keeps the legacy single-task path (one Ready → one Task → one
	// Result per cycle). >1 enables Phase 6 / Q2 batching: each cycle
	// pulls up to BatchSize Tasks via Ready{count=BatchSize} → server
	// replies with TaskBatch, and the resulting Results are sent back
	// as one ResultBatch. Amortizes gRPC framing + Pebble commit cost
	// across the batch. The server refuses a size over its
	// limits.maxClaimBatch, 10 unless the operator changed it.
	BatchSize int

	// IdleBackoff is how long a slot waits before it asks for a task again
	// when the server could not claim one, for example because another node
	// leads. It doubles with every such answer in a row, up to 5s, and a
	// task sets it back. Up to half of each wait is cut off at random. An
	// empty queue is no reason to wait: the server answers when it has a
	// task. Defaults to 50ms.
	IdleBackoff time.Duration

	// TLS encrypts the connection. An empty &tls.Config{} trusts the CAs of
	// the system. RootCAs names the CA of the server, and Certificates has the
	// client's own certificate for a server that asks for one;
	// GetClientCertificate can return one that is renewed while the client
	// runs. TLS wins over transport credentials in DialOptions.
	TLS *tls.Config

	// Insecure says that the connection is meant to be in plaintext, as it is
	// to a server on the same machine: the token and the payloads travel
	// readable for everybody on the way. Without it, and without TLS and
	// DialOptions, the connection is in plaintext too, and New logs a warning.
	Insecure bool

	// DialOptions are forwarded to grpc.NewClient. When neither TLS nor
	// Insecure is set, they have to bring the transport credentials.
	DialOptions []grpc.DialOption

	// Logger receives structured info/warn/error events. Defaults to
	// slog.Default().
	Logger *slog.Logger
}

func (c *Config) defaults() {
	if c.Concurrency <= 0 {
		c.Concurrency = 1
	}
	if c.IdleBackoff <= 0 {
		c.IdleBackoff = 50 * time.Millisecond
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
}

// dialOptions returns the options to dial with: what secures the connection,
// and what the caller adds. A later option wins over an earlier one, and the
// order is such that credentials always win over plaintext.
func (c *Config) dialOptions() ([]grpc.DialOption, error) {
	plaintext := []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}
	switch {
	case c.TLS != nil && c.Insecure:
		return nil, errors.New("workerclient: TLS and Insecure exclude each other")
	case c.TLS != nil:
		return append(slices.Clone(c.DialOptions), grpc.WithTransportCredentials(credentials.NewTLS(c.TLS))), nil
	case c.Insecure:
		return append(plaintext, c.DialOptions...), nil
	case len(c.DialOptions) == 0:
		c.Logger.Warn("the connection to codeQ is not encrypted: set TLS, or Insecure if that is meant", "addr", c.Addr)
		return plaintext, nil
	default:
		return c.DialOptions, nil
	}
}

// ErrDraining is what Run returns when the server has asked the worker to leave,
// because its node stops or was taken out of the cluster. The handlers have returned
// by then, and the server has answered their results. Call Run again after a short
// pause: behind a load balancer it gets to another node.
var ErrDraining = errors.New("workerclient: the server hands out no more tasks on this stream")

// Client is the long-lived worker stream client. Use New to construct
// one, Run to start dispatching tasks, and Close to release the
// underlying connection.
type Client struct {
	cfg  Config
	conn *grpc.ClientConn
}

// New dials the server and returns a Client ready for Run. The
// connection stays open until Close is called.
func New(cfg Config) (*Client, error) {
	if cfg.Addr == "" {
		return nil, errors.New("workerclient: Addr is required")
	}
	if cfg.Token == "" {
		return nil, errors.New("workerclient: Token is required")
	}
	cfg.defaults()

	opts, err := cfg.dialOptions()
	if err != nil {
		return nil, err
	}
	conn, err := grpc.NewClient(cfg.Addr, opts...)
	if err != nil {
		return nil, fmt.Errorf("workerclient: dial %s: %w", cfg.Addr, err)
	}
	return &Client{cfg: cfg, conn: conn}, nil
}

// Close releases the underlying gRPC connection. Safe to call multiple
// times.
func (c *Client) Close() error {
	if c == nil || c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

// Run opens a stream, completes the Hello handshake, and dispatches
// tasks to h until ctx is canceled or a fatal stream error occurs.
// The returned error is the cause of termination — nil only when the
// server cleanly closed the stream.
//
// Run ends with ErrDraining when the server stops. It asks for no more tasks then,
// lets the handlers finish and reports their results. The server waits for them, but
// not for ever (shutdown.gracePeriodSeconds). When it has ended the stream before, the
// error wraps that reason too, and the tasks without a result go back to the queue.
//
// A claim that the server refuses for good ends Run: a token without the scope
// to claim, a command the token does not cover, or a BatchSize over the limit of
// the server. The error has the code of the REST API, which errors.Is and
// domain.CodeOf read. A refused result, nack or abandon is logged with its code;
// the task goes back to the queue when its lease ends.
//
// After any other failure of a claim Run asks again, see Config.IdleBackoff. It
// logs once that claims fail and once that they work again. In a Raft cluster only
// a node that leads hands out tasks. Run stays connected to its node while another
// one leads, and gets tasks when its node does.
func (c *Client) Run(ctx context.Context, h Handler) error {
	if h == nil {
		return errors.New("workerclient: Handler is required")
	}
	// The stream ends with Run, also when Run ends before the server does.
	streamCtx, closeStream := context.WithCancel(ctx)
	defer closeStream()
	stream, err := workerpb.NewWorkerStreamClient(c.conn).Stream(streamCtx)
	if err != nil {
		return fmt.Errorf("workerclient: open stream: %w", err)
	}

	sess := newSession(ctx, c.cfg, stream)
	defer sess.closeWriter()
	return sess.run(ctx, h)
}

// session bundles the per-Run mutable state. One session per Run call.
// Sends are funneled through a single writer goroutine reading from
// sendCh instead of a mutex around stream.Send: profile (Phase 6)
// pinned the client-side sendMu at ~26% of the mutex profile under
// 128-slot load, with the per-slot Ready/Result loops fighting each
// other for the lock.
type session struct {
	cfg    Config
	stream workerpb.WorkerStream_StreamClient
	// batchCh delivers each Ready's response to one slot. For
	// BatchSize<=1 the batch contains exactly one task (legacy single-
	// task path). For BatchSize>1 it contains up to BatchSize tasks
	// from a single TaskBatch — kept together so the slot can issue
	// one ResultBatch in response without serial Send overhead. An empty
	// batch says that the Ready brought nothing and has to be sent again.
	batchCh chan []*heldTask
	// ended is closed when the stream has ended.
	ended chan struct{}
	// drained is closed when the server has said that no more tasks come. The reader
	// closes it.
	drained chan struct{}
	log     *slog.Logger
	tracer  trace.Tracer
	// held are the tasks that came through batchCh, for the cancels that come
	// after them.
	held heldTasks

	// Only the reader uses these two. served says that a task has come on
	// this stream, so the token has the scope to claim.
	served bool
	failed failures
	// draw returns a random time below n, for the pauses of the slots. A test
	// sets its own.
	draw func(n time.Duration) time.Duration

	ctx        context.Context
	sendCh     chan *workerpb.WorkerEvent
	sendErr    atomic.Pointer[error]
	noMore     sync.Once // closes sendCh
	writerDone chan struct{}
}

// sendChanBufferClient is sized to absorb a burst of Ready/Result
// messages from every slot in flight. 256 keeps queueing latency low
// while avoiding spurious context cancellations during gRPC flushes.
const sendChanBufferClient = 256

func newSession(ctx context.Context, cfg Config, stream workerpb.WorkerStream_StreamClient) *session {
	s := &session{
		cfg:        cfg,
		stream:     stream,
		batchCh:    make(chan []*heldTask),
		ended:      make(chan struct{}),
		drained:    make(chan struct{}),
		log:        cfg.Logger,
		tracer:     otel.Tracer(tracerName),
		draw:       rand.N[time.Duration],
		ctx:        ctx,
		sendCh:     make(chan *workerpb.WorkerEvent, sendChanBufferClient),
		writerDone: make(chan struct{}),
	}
	go s.writeLoop()
	return s
}

func (s *session) writeLoop() {
	defer close(s.writerDone)
	for ev := range s.sendCh {
		if s.sendErr.Load() != nil {
			continue
		}
		if err := s.stream.Send(ev); err != nil {
			cp := err
			s.sendErr.Store(&cp)
		}
	}
	// The server answers what it has got, and ends the stream after that.
	_ = s.stream.CloseSend()
}

// closeWriter sends what is waiting and closes the worker's side of the stream.
func (s *session) closeWriter() {
	s.noMore.Do(func() { close(s.sendCh) })
	<-s.writerDone
}

func (s *session) send(ev *workerpb.WorkerEvent) error {
	if errPtr := s.sendErr.Load(); errPtr != nil {
		return *errPtr
	}
	select {
	case s.sendCh <- ev:
		return nil
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

func (s *session) run(ctx context.Context, h Handler) error {
	if err := s.handshake(); err != nil {
		return err
	}

	// Reader fan-outs Task assignments into batchCh. The slot that sent a
	// result, a nack, a defer or an abandon has already moved on when its ack
	// arrives, so an ack is only looked at for a refusal to log.
	readerErrCh := make(chan error, 1)
	go func() {
		readerErrCh <- s.readLoop(ctx)
		close(s.ended)
	}()

	// N slots in parallel, each looping: Ready → Task → Handler → Result.
	var wg sync.WaitGroup
	wg.Add(s.cfg.Concurrency)
	for range s.cfg.Concurrency {
		go func() {
			defer wg.Done()
			s.slotLoop(ctx, h)
		}()
	}
	wg.Wait()

	// Slot loop only exits on ctx.Done, at the end of the stream, or when the
	// server hands out no more tasks. In the last case the results of the
	// handlers are on their way, and the server ends the stream when it has
	// answered them. readerErrCh delivers the underlying cause.
	leaves := s.isDrained()
	if leaves {
		s.closeWriter()
	}
	err := <-readerErrCh
	switch {
	case ctx.Err() != nil && err == nil:
		return ctx.Err()
	case leaves && err != nil:
		return fmt.Errorf("%w: %w", ErrDraining, err)
	case leaves:
		return ErrDraining
	}
	return err
}

// isDrained says whether the server has said that no more tasks come.
func (s *session) isDrained() bool {
	select {
	case <-s.drained:
		return true
	default:
		return false
	}
}

func (s *session) handshake() error {
	hello := &workerpb.WorkerEvent{Event: &workerpb.WorkerEvent_Hello{
		Hello: &workerpb.Hello{Token: s.cfg.Token, WorkerId: s.cfg.WorkerID},
	}}
	if err := s.send(hello); err != nil {
		return fmt.Errorf("workerclient: send hello: %w", err)
	}
	ack, err := s.stream.Recv()
	if err != nil {
		return fmt.Errorf("workerclient: recv helloack: %w", err)
	}
	switch e := ack.Event.(type) {
	case *workerpb.ServerEvent_HelloAck:
		s.log.Debug("workerclient: hello ok",
			"workerId", e.HelloAck.WorkerId,
			"tenantId", e.HelloAck.TenantId)
		return nil
	case *workerpb.ServerEvent_Error:
		return fmt.Errorf("workerclient: server rejected hello: %s (%s)",
			e.Error.Message, e.Error.Code)
	default:
		return fmt.Errorf("workerclient: unexpected hello reply: %T", ack.Event)
	}
}

func (s *session) readLoop(ctx context.Context) error {
	for {
		ev, err := s.stream.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) || ctx.Err() != nil {
				return nil //nolint:nilerr // a closed stream or a canceled context ends the loop normally
			}
			return fmt.Errorf("workerclient: stream recv: %w", err)
		}
		switch e := ev.Event.(type) {
		case *workerpb.ServerEvent_Task:
			if !s.assign(ctx, []*workerpb.Task{e.Task.Task}) {
				return nil
			}
		case *workerpb.ServerEvent_TaskBatch:
			if !s.assign(ctx, e.TaskBatch.Tasks) {
				return nil
			}
		case *workerpb.ServerEvent_TaskCancel:
			s.held.stop(e.TaskCancel.TaskId, e.TaskCancel.Reason)
		case *workerpb.ServerEvent_Error:
			if err := s.serverError(ctx, e.Error); err != nil {
				return err
			}
		case *workerpb.ServerEvent_HelloAck:
			// Re-HelloAck shouldn't happen; ignore.
		case *workerpb.ServerEvent_Drain:
			if !s.isDrained() {
				s.log.Info("workerclient: the server hands out no more tasks, Run ends with the handlers",
					"graceSeconds", e.Drain.GraceSeconds)
				close(s.drained)
			}
		default:
			s.logRefusedAck(ev)
		}
	}
}

// assign hands the answer to a Ready, the tasks of one assignment or none, to a
// slot that waits. It does not matter which: the Readys of a client are all the
// same. No slot waits any more when the server has said that no more tasks come.
// assign reports false when ctx ends first.
func (s *session) assign(ctx context.Context, tasks []*workerpb.Task) bool {
	if len(tasks) > 0 {
		s.tasksCame()
	}
	select {
	case s.batchCh <- s.held.take(ctx, tasks):
		return true
	case <-s.drained:
		return true
	case <-ctx.Done():
		return false
	}
}

// ack is what every ack of the worker stream has.
type ack interface {
	GetTaskId() string
	GetOk() bool
	GetCode() string
	GetErrorMessage() string
}

// logRefusedAck logs the refusals in an ack event. The worker can do nothing
// about them: the task has moved on, or goes back to the queue when its lease
// ends.
func (s *session) logRefusedAck(ev *workerpb.ServerEvent) {
	switch e := ev.Event.(type) {
	case *workerpb.ServerEvent_ResultAck:
		s.logRefusal(e.ResultAck)
	case *workerpb.ServerEvent_ResultAckBatch:
		for _, a := range e.ResultAckBatch.Acks {
			s.logRefusal(a)
		}
	case *workerpb.ServerEvent_HeartbeatAck:
		s.logRefusal(e.HeartbeatAck)
	case *workerpb.ServerEvent_NackAck:
		s.logRefusal(e.NackAck)
	case *workerpb.ServerEvent_DeferAck:
		s.logRefusal(e.DeferAck)
	case *workerpb.ServerEvent_AbandonAck:
		s.logRefusal(e.AbandonAck)
	default:
		s.log.Warn("workerclient: unknown server event", "type", fmt.Sprintf("%T", ev.Event))
	}
}

func (s *session) logRefusal(a ack) {
	if !a.GetOk() {
		s.log.Warn("workerclient: the server refused a message",
			"taskId", a.GetTaskId(), "code", a.GetCode(), "msg", a.GetErrorMessage())
	}
}

func (s *session) slotLoop(ctx context.Context, h Handler) {
	batchSize := s.cfg.BatchSize
	if batchSize < 1 {
		batchSize = 1
	}
	var pause time.Duration // before the last Ready, zero after a task
	for {
		if ctx.Err() != nil || s.isDrained() {
			return
		}
		if err := s.send(&workerpb.WorkerEvent{Event: &workerpb.WorkerEvent_Ready{
			Ready: &workerpb.Ready{
				Commands:     s.cfg.Commands,
				LeaseSeconds: wireInt32(s.cfg.LeaseSeconds),
				Count:        wireInt32(batchSize),
			},
		}}); err != nil {
			s.log.Warn("workerclient: send ready", "err", err)
			return
		}

		select {
		case batch := <-s.batchCh:
			if len(batch) == 0 {
				pause = s.cfg.nextPause(pause)
				if !s.pause(pause) {
					return
				}
				continue
			}
			pause = 0
			s.dispatchBatch(h, batch)
		case <-s.drained:
			return
		case <-s.ended:
			return
		case <-ctx.Done():
			return
		}
	}
}

// dispatchBatch invokes the handler for every task in the batch and
// coalesces the results into one ResultBatch send when len(batch)>1.
// Only the results that end a task carry through the batch path, because
// BatchSubmit on the server only handles Submit. Nack, Defer and Abandon are
// rare under load and fall back to per-message sends.
func (s *session) dispatchBatch(h Handler, batch []*heldTask) {
	if len(batch) == 1 {
		s.dispatch(h, batch[0])
		return
	}
	results := make([]*workerpb.Result, 0, len(batch))
	for _, task := range batch {
		res := s.runHandler(h, task)
		if !res.ends() {
			_ = s.applyResult(task.Id, res)
			continue
		}
		// Unlike a task that came alone, one of a batch ends without its body
		// when the body does not marshal.
		end, _ := endOf(task.Id, res)
		results = append(results, end)
	}
	if len(results) > 0 {
		if err := s.send(&workerpb.WorkerEvent{Event: &workerpb.WorkerEvent_ResultBatch{
			ResultBatch: &workerpb.ResultBatch{Results: results},
		}}); err != nil {
			s.log.Warn("workerclient: send result batch", "err", err)
		}
	}
}

// runHandler runs h for a task, which a cancel reaches until h returns.
func (s *session) runHandler(h Handler, task *heldTask) Result {
	defer s.held.settle(task)
	return s.handle(task.ctx, h, protoToTask(task.Task))
}

func (s *session) dispatch(h Handler, task *heldTask) {
	res := s.runHandler(h, task)
	if err := s.applyResult(task.Id, res); err != nil {
		s.log.Warn("workerclient: apply result",
			"taskId", task.Id, "kind", res.kind, "err", err)
	}
}

// endOf is the message for a result that ends the task. With an error it is
// complete but for the body.
func endOf(taskID string, r Result) (*workerpb.Result, error) {
	end := &workerpb.Result{TaskId: taskID, Status: string(endings[r.kind]), Error: r.err}
	if r.body == nil {
		return end, nil
	}
	body, err := sonic.Marshal(r.body)
	if err != nil {
		return end, fmt.Errorf("marshal result body: %w", err)
	}
	end.ResultJson = body
	return end, nil
}

func (s *session) applyResult(taskID string, r Result) error {
	if r.ends() {
		end, err := endOf(taskID, r)
		if err != nil {
			return err
		}
		return s.send(&workerpb.WorkerEvent{Event: &workerpb.WorkerEvent_Result{Result: end}})
	}
	switch r.kind {
	case resultNacked:
		return s.send(&workerpb.WorkerEvent{Event: &workerpb.WorkerEvent_Nack{
			Nack: &workerpb.Nack{
				TaskId:       taskID,
				DelaySeconds: wireInt32(r.delaySeconds),
				Backoff:      r.backoff,
				Reason:       r.reason,
			},
		}})
	case resultDeferred:
		return s.send(&workerpb.WorkerEvent{Event: &workerpb.WorkerEvent_Defer{
			Defer: &workerpb.Defer{
				TaskId:       taskID,
				DelaySeconds: wireInt32(r.delaySeconds),
				Reason:       r.reason,
			},
		}})
	case resultAbandoned:
		return s.send(&workerpb.WorkerEvent{Event: &workerpb.WorkerEvent_Abandon{
			Abandon: &workerpb.Abandon{TaskId: taskID},
		}})
	default:
		return errors.New("workerclient: invalid Result (zero value?)")
	}
}

func protoToTask(p *workerpb.Task) Task {
	if p == nil {
		return Task{}
	}
	result := Task{
		ID:           p.Id,
		Command:      p.Command,
		Payload:      p.Payload,
		Priority:     int(p.Priority),
		Attempts:     int(p.Attempts),
		MaxAttempts:  int(p.MaxAttempts),
		Deferrals:    int(p.Deferrals),
		MaxDeferrals: int(p.MaxDeferrals),
		TenantID:     p.TenantId,
		Webhook:      p.Webhook,
		LeaseUntil:   p.LeaseUntil,
		Metadata:     p.Metadata,
		TraceParent:  p.TraceParent,
		TraceState:   p.TraceState,

		ConcurrencyKey:   p.ConcurrencyKey,
		ConcurrencyLimit: int(p.ConcurrencyLimit),
	}
	if p.CreatedAt != nil {
		result.CreatedAt = p.CreatedAt.AsTime()
	}
	if p.ExpiresAt != nil {
		value := p.ExpiresAt.AsTime()
		result.ExpiresAt = &value
	}
	if origin := p.DeadLetter; origin != nil {
		result.DeadLetter = &DeadLetter{
			SourceCommand: origin.SourceCommand,
			TaskID:        origin.TaskId,
			Attempts:      int(origin.Attempts),
			Error:         origin.Error,
			FailedAt:      origin.FailedAt.AsTime(),
		}
	}
	return result
}
