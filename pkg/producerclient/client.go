// Package producerclient is the Go SDK for the codeq producer streaming
// gRPC API. The high-level entry point is Client.Connect, which opens a
// long-lived bidirectional stream, authenticates once, and returns a
// Session whose Produce method pipelines CreateTask events. Each call
// to Produce blocks only until the matching CreateAck arrives — many
// Produces from different goroutines can be in flight at once.
//
// Phase 3 of the throughput refactor relies on this client to bypass
// the per-call HTTP middleware tax on POST /tasks.
package producerclient

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/osvaldoandrade/codeq/pkg/api/producerpb"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Config controls Client behavior. Addr and Token are required.
type Config struct {
	// Addr is the gRPC dial target of the codeq producer stream server
	// (e.g. "localhost:9092"). Required.
	Addr string

	// Token is the bearer token presented in Hello. Required.
	Token string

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
		return nil, errors.New("producerclient: TLS and Insecure exclude each other")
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

// Client owns the gRPC connection. Use Connect to open a streaming
// Session; one Client can serve many sessions over its lifetime.
type Client struct {
	cfg  Config
	conn *grpc.ClientConn
}

// New dials the server and returns a Client ready for Connect.
func New(cfg Config) (*Client, error) {
	if cfg.Addr == "" {
		return nil, errors.New("producerclient: Addr is required")
	}
	if cfg.Token == "" {
		return nil, errors.New("producerclient: Token is required")
	}
	cfg.defaults()
	opts, err := cfg.dialOptions()
	if err != nil {
		return nil, err
	}
	conn, err := grpc.NewClient(cfg.Addr, opts...)
	if err != nil {
		return nil, fmt.Errorf("producerclient: dial %s: %w", cfg.Addr, err)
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

// CreateRequest mirrors the REST POST /tasks body. Command and Payload
// are the only required fields; the rest default to zero.
type CreateRequest struct {
	Command  string
	Payload  []byte
	Priority int
	Webhook  string
	// MaxAttempts is how many times the task is delivered at most. 0 means
	// the default of the server.
	MaxAttempts int
	// MaxDeferrals bounds how often the task may be given back unused before
	// giving it back counts as a delivery. 0 means the default of the server.
	MaxDeferrals   int
	IdempotencyKey string
	RunAt          time.Time
	DelaySeconds   int
	// TraceParent and TraceState are the W3C trace context the task belongs
	// to, spelled like the headers traceparent and tracestate. The worker and
	// the result callback continue that trace. A value that is not valid is
	// ignored.
	TraceParent string
	TraceState  string
	// Metadata is stored with the task and returned to every reader and
	// worker. domain.ValidateMetadata checks its bounds, as the server does.
	Metadata map[string]string
	// DeduplicationKey collapses the create into a task of the same tenant,
	// command and key that still waits to be claimed; the server then acks
	// with that task's ID. Exclusive with IdempotencyKey (ADR 0004).
	DeduplicationKey string
	// TaskID is the ID the client chose for this task. Exclusive with
	// IdempotencyKey and DeduplicationKey (ADR 0008), and with ConcurrencyKey on
	// a server with more than one shard.
	TaskID    string
	ExpiresAt time.Time
	// ConcurrencyKey is what the task has in common with other tasks of the tenant
	// and the command, of which only ConcurrencyLimit may be in progress at once
	// (ADR 0021). IdempotencyKey and DeduplicationKey count within it. On a topic
	// that is ordered the tasks of a key run one at a time in the order of their
	// creation: that of a ProduceBatch, or that of Produce calls of which each
	// waits for the one before.
	ConcurrencyKey string
	// ConcurrencyLimit is 1 to 10000. 0 means what the topic says, or 1.
	ConcurrencyLimit int
}

// ErrDraining is what Produce and ProduceBatch return when the server has asked the
// producer to leave, because its node stops or was taken out of the cluster. Nothing
// was sent, so the same call can be made on another Session: close this one, and call
// Connect again after a short pause. Behind a load balancer it gets to another node.
var ErrDraining = errors.New("producerclient: the server takes no more creates on this session")

// Session is one authenticated stream. Produce on it is safe to call
// from many goroutines concurrently. Close to release reader goroutine
// and stream resources. Sends go through a dedicated writer goroutine
// reading from sendCh — Phase 6 / M1 profile showed sendMu contention
// across pipelined Produce callers was a meaningful chunk of total
// delay.
type Session struct {
	cli     *Client
	stream  producerpb.ProducerStream_StreamClient
	cancel  context.CancelFunc
	closed  atomic.Bool
	closeMu sync.Mutex

	tenantID string
	subject  string

	streamCtx  context.Context
	sendCh     chan *producerpb.ProducerEvent
	sendErr    atomic.Pointer[error]
	noMore     sync.Once // closes sendCh
	writerDone chan struct{}

	seq     atomic.Uint64
	pending sync.Map // seq → chan ackResult

	// calls counts the calls that wait for an answer. When the server has asked
	// the producer to leave, no other begins, and the last one that ends closes
	// the producer's side of the stream.
	callsMu  sync.Mutex
	calls    int
	draining bool

	readErr   error
	readErrMu sync.Mutex
	readDone  chan struct{}
}

// sendChanBufferClient is sized to absorb N pipelined CreateTask events
// from many goroutines. 256 keeps the writer's queue shallow while
// avoiding ctx-canceled errors during transient gRPC flush latency.
const sendChanBufferClient = 256

// ackResult is what slot goroutines receive from the reader.
type ackResult struct {
	taskID string
	err    error
}

// Connect opens the stream, completes the Hello handshake, and starts
// the reader goroutine. The returned Session lives until the parent
// context is canceled or Close is called.
func (c *Client) Connect(ctx context.Context) (*Session, error) {
	// Use a derived context so we can cancel the stream on Close
	// independently of the caller's parent.
	streamCtx, cancel := context.WithCancel(ctx)
	stream, err := producerpb.NewProducerStreamClient(c.conn).Stream(streamCtx)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("producerclient: open stream: %w", err)
	}
	sess := &Session{
		cli:        c,
		stream:     stream,
		cancel:     cancel,
		readDone:   make(chan struct{}),
		streamCtx:  streamCtx,
		sendCh:     make(chan *producerpb.ProducerEvent, sendChanBufferClient),
		writerDone: make(chan struct{}),
	}
	go sess.writeLoop()
	if err := sess.handshake(); err != nil {
		sess.closeWriter()
		<-sess.writerDone
		cancel()
		return nil, err
	}
	go sess.readLoop()
	return sess, nil
}

func (s *Session) writeLoop() {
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

// closeWriter has the writer send what is waiting and close the producer's side of
// the stream.
func (s *Session) closeWriter() {
	s.noMore.Do(func() { close(s.sendCh) })
}

// begin counts a call, unless the server has asked the producer to leave.
func (s *Session) begin() error {
	s.callsMu.Lock()
	defer s.callsMu.Unlock()
	if s.draining {
		return ErrDraining
	}
	s.calls++
	return nil
}

// finish is the end of a call that has begun.
func (s *Session) finish() {
	s.callsMu.Lock()
	defer s.callsMu.Unlock()
	s.calls--
	if s.draining && s.calls == 0 {
		s.closeWriter()
	}
}

// drain lets no other call begin. The ones that wait get their answers.
func (s *Session) drain() {
	s.callsMu.Lock()
	defer s.callsMu.Unlock()
	s.draining = true
	if s.calls == 0 {
		s.closeWriter()
	}
}

func (s *Session) send(ev *producerpb.ProducerEvent) error {
	if errPtr := s.sendErr.Load(); errPtr != nil {
		return *errPtr
	}
	select {
	case s.sendCh <- ev:
		return nil
	case <-s.streamCtx.Done():
		return s.streamCtx.Err()
	}
}

func (s *Session) handshake() error {
	if err := s.send(&producerpb.ProducerEvent{Event: &producerpb.ProducerEvent_Hello{
		Hello: &producerpb.Hello{Token: s.cli.cfg.Token},
	}}); err != nil {
		return fmt.Errorf("producerclient: send hello: %w", err)
	}
	ack, err := s.stream.Recv()
	if err != nil {
		return fmt.Errorf("producerclient: recv helloack: %w", err)
	}
	switch e := ack.Event.(type) {
	case *producerpb.ServerEvent_HelloAck:
		s.tenantID = e.HelloAck.TenantId
		s.subject = e.HelloAck.Subject
		s.cli.cfg.Logger.Debug("producerclient: hello ok",
			"tenantId", s.tenantID, "subject", s.subject)
		return nil
	case *producerpb.ServerEvent_Error:
		return fmt.Errorf("producerclient: server rejected hello: %s (%s)",
			e.Error.Message, e.Error.Code)
	default:
		return fmt.Errorf("producerclient: unexpected hello reply: %T", ack.Event)
	}
}

func (s *Session) readLoop() {
	defer close(s.readDone)
	for {
		ev, err := s.stream.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = nil
			}
			s.readErrMu.Lock()
			s.readErr = err
			s.readErrMu.Unlock()
			// Fan out the error to any pending sequences so callers don't
			// block forever waiting for an ack that will never come.
			s.pending.Range(func(k, v any) bool {
				ch := v.(chan ackResult)
				select {
				case ch <- ackResult{err: deadStreamErr(err)}:
				default:
				}
				return true
			})
			return
		}
		switch e := ev.Event.(type) {
		case *producerpb.ServerEvent_CreateAck:
			s.deliver(e.CreateAck)
		case *producerpb.ServerEvent_CreateAckBatch:
			for _, ack := range e.CreateAckBatch.Acks {
				s.deliver(ack)
			}
		case *producerpb.ServerEvent_Error:
			s.cli.cfg.Logger.Warn("producerclient: server error event",
				"code", e.Error.Code, "msg", e.Error.Message)
		case *producerpb.ServerEvent_HelloAck:
			// Re-HelloAck shouldn't happen; ignore.
		case *producerpb.ServerEvent_Drain:
			s.cli.cfg.Logger.Info("producerclient: the server takes no more creates on this session",
				"graceSeconds", e.Drain.GraceSeconds)
			s.drain()
		default:
			s.cli.cfg.Logger.Warn("producerclient: unknown server event",
				"type", fmt.Sprintf("%T", ev.Event))
		}
	}
}

func deadStreamErr(err error) error {
	if err == nil {
		return errors.New("producerclient: stream closed")
	}
	return fmt.Errorf("producerclient: stream closed: %w", err)
}

// refusal is the error of a create the server refused: a *domain.Error with
// the server's code. A server that predates the code field sends only a text.
func refusal(ack *producerpb.CreateAck) error {
	if ack.Code == "" {
		return errors.New(ack.ErrorMessage)
	}
	return &domain.Error{Code: ack.Code, Message: strings.TrimPrefix(ack.ErrorMessage, ack.Code+": ")}
}

func (s *Session) deliver(ack *producerpb.CreateAck) {
	v, ok := s.pending.LoadAndDelete(ack.Seq)
	if !ok {
		s.cli.cfg.Logger.Warn("producerclient: ack for unknown seq", "seq", ack.Seq)
		return
	}
	ch := v.(chan ackResult)
	res := ackResult{taskID: ack.TaskId}
	if !ack.Ok {
		res.err = refusal(ack)
	}
	select {
	case ch <- res:
	default:
		// Buffered channel cap=1, should never be full unless caller
		// already moved on (e.g. ctx canceled) and channel was drained.
	}
}

// Produce sends one CreateTask and blocks until the server acks (or
// ctx fires, or the underlying stream dies). Returns the assigned task
// id on success. Safe to call from many goroutines concurrently.
//
// The error of a create the server refused has the code of the REST API:
//
//	if errors.Is(err, domain.ErrTaskIDConflict) { ... }
//
// domain.CodeOf reads the code of any error; docs/errors.md lists them. After
// ErrDraining the create was not sent. After any other end of the stream the server
// may have stored it: repeat it with the same IdempotencyKey or TaskID.
func (s *Session) Produce(ctx context.Context, req CreateRequest) (string, error) {
	if s.closed.Load() {
		return "", errors.New("producerclient: session closed")
	}
	if err := s.begin(); err != nil {
		return "", err
	}
	defer s.finish()
	if err := s.peekReadErr(); err != nil {
		return "", err
	}

	seq := s.seq.Add(1)
	ch := make(chan ackResult, 1)
	s.pending.Store(seq, ch)

	var runAt *timestamppb.Timestamp
	if !req.RunAt.IsZero() {
		runAt = timestamppb.New(req.RunAt)
	}
	ev := &producerpb.ProducerEvent{Event: &producerpb.ProducerEvent_Create{
		Create: &producerpb.CreateTask{
			Seq:            seq,
			Command:        req.Command,
			Payload:        req.Payload,
			Priority:       wireInt32(req.Priority),
			Webhook:        req.Webhook,
			MaxAttempts:    wireInt32(req.MaxAttempts),
			IdempotencyKey: req.IdempotencyKey,
			RunAt:          runAt,
			DelaySeconds:   wireInt32(req.DelaySeconds),
			TraceParent:    req.TraceParent,
			TraceState:     req.TraceState,

			DeduplicationKey: req.DeduplicationKey,
			TaskId:           req.TaskID,
			MaxDeferrals:     wireInt32(req.MaxDeferrals),
			Metadata:         req.Metadata,
			ConcurrencyKey:   req.ConcurrencyKey,
			ConcurrencyLimit: wireInt32(req.ConcurrencyLimit),
		},
	}}
	if !req.ExpiresAt.IsZero() {
		ev.GetCreate().ExpiresAt = timestamppb.New(req.ExpiresAt)
	}
	if err := s.send(ev); err != nil {
		s.pending.Delete(seq)
		return "", fmt.Errorf("producerclient: send create: %w", err)
	}

	select {
	case res := <-ch:
		if res.err != nil {
			return "", res.err
		}
		return res.taskID, nil
	case <-ctx.Done():
		s.pending.Delete(seq)
		return "", ctx.Err()
	}
}

// ProduceBatch pipelines N CreateTasks into a single CreateTaskBatch
// message and waits for the matching CreateAckBatch. Returns one
// BatchResult per request in input order — Err non-nil on rejection,
// TaskID set on success. Phase 6 / Q3 batch entry point.
//
// Compared to N concurrent Produce calls: one stream Send (vs N), one
// goroutine on the server (vs N event handlers), one CreateAckBatch on the
// wire (vs N CreateAcks). The server creates the tasks in the order of reqs and
// writes them together, so a batch takes about as long as a single Produce. When
// that write fails, every task in it has the same Err. After
// domain.ErrOutcomeUnknown each of them may have been created: send it again only
// with the same TaskID or IdempotencyKey.
func (s *Session) ProduceBatch(ctx context.Context, reqs []CreateRequest) ([]BatchResult, error) {
	if len(reqs) == 0 {
		return nil, nil
	}
	if s.closed.Load() {
		return nil, errors.New("producerclient: session closed")
	}
	if err := s.begin(); err != nil {
		return nil, err
	}
	defer s.finish()
	if err := s.peekReadErr(); err != nil {
		return nil, err
	}

	pbTasks := make([]*producerpb.CreateTask, len(reqs))
	channels := make([]chan ackResult, len(reqs))
	seqs := make([]uint64, len(reqs))
	for i, req := range reqs {
		seq := s.seq.Add(1)
		ch := make(chan ackResult, 1)
		s.pending.Store(seq, ch)
		seqs[i] = seq
		channels[i] = ch

		var runAt *timestamppb.Timestamp
		if !req.RunAt.IsZero() {
			runAt = timestamppb.New(req.RunAt)
		}
		pbTasks[i] = &producerpb.CreateTask{
			Seq:            seq,
			Command:        req.Command,
			Payload:        req.Payload,
			Priority:       wireInt32(req.Priority),
			Webhook:        req.Webhook,
			MaxAttempts:    wireInt32(req.MaxAttempts),
			IdempotencyKey: req.IdempotencyKey,
			RunAt:          runAt,
			DelaySeconds:   wireInt32(req.DelaySeconds),
			TraceParent:    req.TraceParent,
			TraceState:     req.TraceState,

			DeduplicationKey: req.DeduplicationKey,
			TaskId:           req.TaskID,
			MaxDeferrals:     wireInt32(req.MaxDeferrals),
			Metadata:         req.Metadata,
			ConcurrencyKey:   req.ConcurrencyKey,
			ConcurrencyLimit: wireInt32(req.ConcurrencyLimit),
		}
		if !req.ExpiresAt.IsZero() {
			pbTasks[i].ExpiresAt = timestamppb.New(req.ExpiresAt)
		}
	}

	ev := &producerpb.ProducerEvent{Event: &producerpb.ProducerEvent_CreateBatch{
		CreateBatch: &producerpb.CreateTaskBatch{Tasks: pbTasks},
	}}
	if err := s.send(ev); err != nil {
		for _, seq := range seqs {
			s.pending.Delete(seq)
		}
		return nil, fmt.Errorf("producerclient: send batch: %w", err)
	}

	results := make([]BatchResult, len(reqs))
	for i, ch := range channels {
		select {
		case res := <-ch:
			results[i] = BatchResult{TaskID: res.taskID, Err: res.err}
		case <-ctx.Done():
			// Cancel cleanup: drop pending entries for the remaining seqs so
			// late acks don't leak into stale channels. The reader will see
			// "ack for unknown seq" but that's harmless.
			for _, seq := range seqs[i:] {
				s.pending.Delete(seq)
			}
			return results[:i], ctx.Err()
		}
	}
	return results, nil
}

// BatchResult is one slot of a ProduceBatch reply. Err is set if the
// server rejected the request, with its code as in Produce; otherwise
// TaskID is the assigned id.
type BatchResult struct {
	TaskID string
	Err    error
}

// peekReadErr returns a non-nil error if the reader goroutine has
// already terminated, so callers don't bother sending into a dead stream.
func (s *Session) peekReadErr() error {
	s.readErrMu.Lock()
	defer s.readErrMu.Unlock()
	if s.readErr != nil {
		return deadStreamErr(s.readErr)
	}
	select {
	case <-s.readDone:
		return errors.New("producerclient: stream closed")
	default:
		return nil
	}
}

// TenantID returns the tenant the server resolved this session to.
func (s *Session) TenantID() string { return s.tenantID }

// Subject returns the JWT subject the server resolved this session to.
func (s *Session) Subject() string { return s.subject }

// Close cancels the stream, releases the reader + writer goroutines,
// and unblocks any pending Produce calls with an error. Safe to call
// multiple times.
func (s *Session) Close() error {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	if s.closed.Swap(true) {
		return nil
	}
	// Drain the writer first so any in-flight send completes (or fails
	// cleanly via sendErr) before we tear the stream down. Closing
	// sendCh signals writeLoop to exit once it finishes the queue. Its last
	// act tells the server we're done writing — it gets a clean EOF on its
	// Recv loop. cancel() then propagates the close to the reader so it
	// exits as well.
	s.closeWriter()
	<-s.writerDone
	s.cancel()
	<-s.readDone
	return nil
}
