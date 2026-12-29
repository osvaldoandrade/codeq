package producerclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"

	"google.golang.org/grpc"

	"github.com/osvaldoandrade/codeq/pkg/api/producerpb"
	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/internal/remote"
)

// ErrDraining is what a Session returns when its node stops or was taken out of the
// cluster. Nothing was sent, so the same call can be made on another Session: close this
// one, and call Connect again after a short pause.
//
// Deprecated: a Client goes on at another node by itself, and never returns it. v1.0.0
// removes ErrDraining together with Session.
var ErrDraining = errors.New("producerclient: the server takes no more creates on this session")

// Session is one stream to the server. Unlike a Client it ends with its connection.
// Its methods can be called from many goroutines at the same time.
//
// Deprecated: call Produce and ProduceBatch on the Client, which connects by itself and
// again after an outage. v1.0.0 removes Session.
type Session struct {
	log    *slog.Logger
	stream producerpb.ProducerStream_StreamClient
	cancel context.CancelFunc

	tenantID string
	subject  string

	// events are for the writer. closing tells it that no more come, and written says that
	// it has sent everything and closed the session's side of the stream.
	events  chan *producerpb.ProducerEvent
	closing chan struct{}
	written chan struct{}
	once    sync.Once // closes closing

	// calls counts the calls that wait for an answer. No other one begins once the session
	// is closed, or once leaving says that the server wants it to leave. The last call then
	// ends the writer.
	mu      sync.Mutex
	calls   int
	closed  bool
	leaving bool

	seq     atomic.Uint64
	pending sync.Map // seq → chan BatchResult

	// ended is closed when the stream has ended, for the reason err.
	ended chan struct{}
	err   error
}

// queuedEvents is how many events can wait for the writer.
const queuedEvents = 256

// sessions has the connection that the sessions of a client share, and counts their
// goroutines.
type sessions struct {
	mu      sync.Mutex
	conn    *grpc.ClientConn
	working sync.WaitGroup
}

// connection returns the connection to the first node of Config.Addr.
func (s *sessions) connection(server *remote.Remote) (*grpc.ClientConn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != nil {
		return s.conn, nil
	}
	conn, err := grpc.NewClient(server.Streams.Current(), server.Dial...)
	if err != nil {
		return nil, fmt.Errorf("dial: %w", err)
	}
	s.conn = conn
	return conn, nil
}

// close ends all sessions. The client makes no new one.
func (s *sessions) close() {
	if s.conn != nil {
		_ = s.conn.Close()
	}
	s.working.Wait()
}

// Connect opens a stream and checks the token. The Session ends with ctx.
//
// Deprecated: the first call of the Client connects. v1.0.0 removes Connect.
func (c *Client) Connect(ctx context.Context) (*Session, error) {
	if c.remote.Streams == nil {
		return nil, errors.New("producerclient: Config.Addr is required for a Session")
	}
	call, returned, err := c.life.Begin(ctx)
	if err != nil {
		return nil, named(err)
	}
	defer returned()
	s := &Session{
		log:    c.remote.Logger,
		events: make(chan *producerpb.ProducerEvent, queuedEvents), closing: make(chan struct{}), written: make(chan struct{}),
		ended: make(chan struct{}),
	}
	ctx, s.cancel = context.WithCancel(ctx)
	connected := context.AfterFunc(call, s.cancel)
	if err := s.open(ctx, c); err != nil {
		s.cancel()
		return nil, named(err)
	}
	connected()
	c.sessions.working.Go(s.write)
	c.sessions.working.Go(s.read)
	return s, nil
}

// open opens the stream and says Hello.
func (s *Session) open(ctx context.Context, c *Client) error {
	conn, err := c.sessions.connection(c.remote)
	if err != nil {
		return err
	}
	token, err := c.remote.Tokens.Get(ctx)
	if err != nil {
		return err
	}
	if s.stream, err = producerpb.NewProducerStreamClient(conn).Stream(ctx); err != nil {
		return fmt.Errorf("open stream: %w", err)
	}
	if err := s.stream.Send(&producerpb.ProducerEvent{Event: &producerpb.ProducerEvent_Hello{Hello: &producerpb.Hello{Token: token}}}); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("send hello: %w", err)
	}
	first, err := s.stream.Recv()
	if err != nil {
		return fmt.Errorf("recv helloack: %w", err)
	}
	switch e := first.Event.(type) {
	case *producerpb.ServerEvent_HelloAck:
		s.tenantID, s.subject = e.HelloAck.TenantId, e.HelloAck.Subject
		return nil
	case *producerpb.ServerEvent_Error:
		return fmt.Errorf("server rejected hello: %s (%s)", e.Error.Message, e.Error.Code)
	default:
		return fmt.Errorf("unexpected hello reply: %T", first.Event)
	}
}

// begin counts a call. It returns an error when the session takes no more of them.
func (s *Session) begin() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.closed:
		return named(errors.New("session closed"))
	case s.leaving:
		return ErrDraining
	}
	s.calls++
	return nil
}

// finish is the end of a call that has begun.
func (s *Session) finish() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls--
	s.leaveIfDone()
}

// leave lets no other call begin. Those that wait get their answers.
func (s *Session) leave() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.leaving = true
	s.leaveIfDone()
}

// leaveIfDone ends the writer when the session leaves and no call waits (locked).
func (s *Session) leaveIfDone() {
	if s.leaving && s.calls == 0 {
		s.endWriter()
	}
}

func (s *Session) endWriter() { s.once.Do(func() { close(s.closing) }) }

// write sends the events until the stream ends. Once no more come, it sends those that
// still wait, and closes the session's side of the stream.
func (s *Session) write() {
	defer close(s.written)
	defer func() { _ = s.stream.CloseSend() }()
	for {
		select {
		case event := <-s.events:
			if s.stream.Send(event) != nil {
				return // Recv says why
			}
		case <-s.closing:
			if len(s.events) == 0 {
				return
			}
		case <-s.ended:
			return
		}
	}
}

// send hands an event to the writer.
func (s *Session) send(event *producerpb.ProducerEvent) error {
	select {
	case <-s.ended:
		return s.whyEnded()
	default:
	}
	select {
	case s.events <- event:
		return nil
	case <-s.closing:
		return errors.New("session closed")
	case <-s.ended:
		return s.whyEnded()
	}
}

// read hands the answers to those who wait for them, until the stream ends.
func (s *Session) read() {
	defer s.cancel()
	defer close(s.ended)
	for {
		event, err := s.stream.Recv()
		if err != nil {
			s.err = err
			return
		}
		switch e := event.Event.(type) {
		case *producerpb.ServerEvent_CreateAck:
			s.deliver(e.CreateAck)
		case *producerpb.ServerEvent_CreateAckBatch:
			for _, ack := range e.CreateAckBatch.Acks {
				s.deliver(ack)
			}
		case *producerpb.ServerEvent_Error:
			s.log.Warn("producerclient: server error event", "code", e.Error.Code, "msg", e.Error.Message)
		case *producerpb.ServerEvent_Drain:
			s.log.Info("producerclient: the server takes no more creates on this session", "graceSeconds", e.Drain.GraceSeconds)
			s.leave()
		default:
			s.log.Warn("producerclient: unknown server event", "type", fmt.Sprintf("%T", event.Event))
		}
	}
}

// whyEnded returns why the stream has ended, once it has.
func (s *Session) whyEnded() error {
	if errors.Is(s.err, io.EOF) {
		return errors.New("stream closed")
	}
	return fmt.Errorf("stream closed: %w", s.err)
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
	waits, ok := s.pending.LoadAndDelete(ack.Seq)
	if !ok {
		s.log.Warn("producerclient: ack for unknown seq", "seq", ack.Seq)
		return
	}
	result := BatchResult{TaskID: ack.TaskId}
	if !ack.Ok {
		result = BatchResult{Err: refusal(ack)}
	}
	waits.(chan BatchResult) <- result // which has room for the one answer
}

// expect returns a create with a number of its own, and what gets its answer.
func (s *Session) expect(req CreateRequest) (*producerpb.CreateTask, chan BatchResult) {
	answer := make(chan BatchResult, 1)
	create := &producerpb.CreateTask{
		Seq:              s.seq.Add(1),
		Command:          req.Command,
		Payload:          req.Payload,
		Priority:         wireInt32(req.Priority),
		Webhook:          req.Webhook,
		MaxAttempts:      wireInt32(req.MaxAttempts),
		IdempotencyKey:   req.IdempotencyKey,
		RunAt:            timeOf(req.RunAt),
		DelaySeconds:     wireInt32(req.DelaySeconds),
		TraceParent:      req.TraceParent,
		TraceState:       req.TraceState,
		DeduplicationKey: req.DeduplicationKey,
		TaskId:           req.TaskID,
		ExpiresAt:        timeOf(req.ExpiresAt),
		MaxDeferrals:     wireInt32(req.MaxDeferrals),
		Metadata:         req.Metadata,
		ConcurrencyKey:   req.ConcurrencyKey,
		ConcurrencyLimit: wireInt32(req.ConcurrencyLimit),
	}
	s.pending.Store(create.Seq, answer)
	return create, answer
}

// await returns the answer to a create. ended is an error when there will be none.
func (s *Session) await(ctx context.Context, answer chan BatchResult) (result BatchResult, ended error) {
	select {
	case result = <-answer:
		return result, nil
	case <-ctx.Done():
		ended = ctx.Err()
	case <-s.ended:
		ended = named(s.whyEnded())
	}
	select {
	case result = <-answer: // at the last moment
		return result, nil
	default:
		return result, ended
	}
}

// Produce creates a task and returns its ID. After ErrDraining the create was not sent.
// When the stream has ended for another reason, the server may have stored the task: repeat
// it with the same IdempotencyKey or TaskID.
func (s *Session) Produce(ctx context.Context, req CreateRequest) (string, error) {
	if err := s.begin(); err != nil {
		return "", err
	}
	defer s.finish()
	create, answer := s.expect(req)
	defer s.pending.Delete(create.Seq)
	if err := s.send(&producerpb.ProducerEvent{Event: &producerpb.ProducerEvent_Create{Create: create}}); err != nil {
		return "", named(err)
	}
	result, err := s.await(ctx, answer)
	if err != nil {
		return "", err
	}
	return result.TaskID, result.Err
}

// ProduceBatch creates several tasks with one message, in the order of reqs. The error
// is only for a batch without an answer, and then there are only the results that came
// before that. A request that was refused has its error in its BatchResult. After
// domain.ErrOutcomeUnknown there its task may have been created: send it again only with
// the same TaskID or IdempotencyKey.
func (s *Session) ProduceBatch(ctx context.Context, reqs []CreateRequest) ([]BatchResult, error) {
	if len(reqs) == 0 {
		return nil, nil
	}
	if err := s.begin(); err != nil {
		return nil, err
	}
	defer s.finish()
	creates, answers := make([]*producerpb.CreateTask, len(reqs)), make([]chan BatchResult, len(reqs))
	for i, req := range reqs {
		creates[i], answers[i] = s.expect(req)
		defer s.pending.Delete(creates[i].Seq)
	}
	if err := s.send(&producerpb.ProducerEvent{Event: &producerpb.ProducerEvent_CreateBatch{CreateBatch: &producerpb.CreateTaskBatch{Tasks: creates}}}); err != nil {
		return nil, named(err)
	}
	results := make([]BatchResult, 0, len(reqs))
	for _, answer := range answers {
		result, err := s.await(ctx, answer)
		if err != nil {
			return results, err
		}
		results = append(results, result)
	}
	return results, nil
}

// TenantID is the tenant of the token.
func (s *Session) TenantID() string { return s.tenantID }

// Subject is the subject of the token.
func (s *Session) Subject() string { return s.subject }

// Close ends the stream. A create without an answer fails. Calling Close again does
// nothing.
func (s *Session) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.endWriter()
	<-s.written
	s.cancel()
	<-s.ended
	return nil
}
