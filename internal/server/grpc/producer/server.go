// Package producer implements the producer-facing streaming gRPC server.
// Producers open a long-lived bidirectional stream, send Hello once to
// authenticate, then pipeline CreateTask events. The server fans out to
// SchedulerService.CreateTask and acks each event by seq once durable.
// This removes the per-call HTTP middleware tax that dominated CPU at
// peak load after Phase 2 lifted the worker side.
package producer

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/osvaldoandrade/codeq/internal/authclaims"
	"github.com/osvaldoandrade/codeq/internal/authstatus"
	"github.com/osvaldoandrade/codeq/internal/commandgrant"
	"github.com/osvaldoandrade/codeq/internal/core/leadership"
	"github.com/osvaldoandrade/codeq/internal/core/limits"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/internal/observability/tracing"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/crew"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/drain"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/handshake"
	"github.com/osvaldoandrade/codeq/pkg/api/producerpb"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// TaskCreator is the one scheduler operation the producer stream needs.
type TaskCreator interface {
	CreateTask(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, maxAttempts int, idempotencyKey, deduplicationKey, taskID string, runAt time.Time, delaySeconds int, tenantID string) (*domain.Task, error)
}

// Server hosts the ProducerStream service. One instance per codeq
// process; concurrent streams are isolated via per-stream goroutines.
type Server struct {
	producerpb.UnimplementedProducerStreamServer

	Scheduler TaskCreator
	Validator auth.Validator
	Logger    *slog.Logger
	// Limits bounds the payload and the items of one message. The zero value
	// bounds neither.
	Limits limits.Limits
	// RateLimits bounds how many tasks a tenant creates in a time. nil does not.
	RateLimits *ratelimit.API
	// Groups are the Raft groups of the node. An ack that was decided without
	// a commit, the task a create joined for example, is sent only once the
	// node is confirmed as their leader (ADR 0028). Empty without Raft.
	Groups []leadership.Group
	// Notice tells the streams when this node serves them no longer. nil never does.
	Notice *drain.Notice
}

// New builds a Server. Validator is required — without it the server
// has no way to authenticate Hello messages.
func New(scheduler TaskCreator, validator auth.Validator, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	return &Server{
		Scheduler: scheduler,
		Validator: validator,
		Logger:    logger,
	}
}

// streamSession is the per-connection state. Sends are funneled through
// a dedicated writer goroutine reading from sendCh, mirroring the worker
// server (Phase 6 / M1) — profile showed sendMu mutex contention was the
// single largest source of delay across all the stream sessions.
type streamSession struct {
	stream   producerpb.ProducerStream_StreamServer
	tenantID string
	subject  string
	// grant decides which reserved cf- commands the stream may create.
	grant commandgrant.Grant

	ctx        context.Context
	sendCh     chan *producerpb.ServerEvent
	sendErr    atomic.Pointer[error]
	writerDone chan struct{}
	// taken has the messages that the server works on. It closes when the server ends
	// the stream.
	taken *drain.Gate
}

// sendChanBuffer caps how many CreateAcks queue ahead of the writer.
// A producer pipelining N CreateTask events in flight will generate at
// most N acks in close succession; 256 keeps the writer-side queue
// shallow without forcing handlers to block on ctx-canceled paths.
const sendChanBuffer = 256

func newStreamSession(ctx context.Context, stream producerpb.ProducerStream_StreamServer) *streamSession {
	s := &streamSession{
		stream:     stream,
		ctx:        ctx,
		sendCh:     make(chan *producerpb.ServerEvent, sendChanBuffer),
		writerDone: make(chan struct{}),
		taken:      drain.NewGate(),
	}
	go s.writeLoop()
	return s
}

func (s *streamSession) writeLoop() {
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
}

func (s *streamSession) closeWriter() {
	close(s.sendCh)
	<-s.writerDone
}

func (s *streamSession) send(ev *producerpb.ServerEvent) error {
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

// sendError reports a failure that belongs to no create.
func (s *streamSession) sendError(e *domain.Error) error {
	return s.send(&producerpb.ServerEvent{Event: &producerpb.ServerEvent_Error{
		Error: &producerpb.ServerError{Code: e.Code, Message: e.Message},
	}})
}

// Stream is the bidirectional rpc. First message MUST be Hello; the
// server validates the token and replies with HelloAck. Subsequent
// CreateTask events fan out to the goroutines of a crew so a slow Pebble
// commit can't head-of-line the read loop.
func (s *Server) Stream(stream producerpb.ProducerStream_StreamServer) error {
	call, leave := s.Notice.Join()
	defer leave()
	ctx := stream.Context()
	sess, err := s.handleHello(stream, call)
	if err != nil {
		return err
	}
	// Drain the writer before letting the rpc handler return; otherwise
	// a final CreateAck in flight could race the stream's runtime
	// teardown.
	defer sess.closeWriter()
	creates := crew.New(crew.PerStream)
	defer creates.Wait()

	// The stream is read in a goroutine of its own, because a Recv ends only together
	// with this call.
	received := make(chan error, 1)
	go func() { received <- s.receive(ctx, sess, creates) }()
	select {
	case err := <-received:
		return err
	case <-call.Given():
	}
	_ = sess.send(&producerpb.ServerEvent{Event: &producerpb.ServerEvent_Drain{Drain: &producerpb.Drain{GraceSeconds: call.GraceSeconds()}}})
	return call.Await(received, sess.taken, func() bool { return false })
}

// receive reads the messages of a stream until the client closes it, and until the
// server has ended it.
func (s *Server) receive(ctx context.Context, sess *streamSession, creates *crew.Crew) error {
	for {
		ev, err := sess.stream.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !sess.taken.Enter() {
			return nil
		}
		switch e := ev.Event.(type) {
		case *producerpb.ProducerEvent_Create:
			creates.Do(func() { s.handleCreate(ctx, sess, e.Create); sess.taken.Leave() })
		case *producerpb.ProducerEvent_CreateBatch:
			creates.Do(func() { s.handleCreateBatch(ctx, sess, e.CreateBatch); sess.taken.Leave() })
		case *producerpb.ProducerEvent_Hello:
			_ = sess.sendError(errAlreadyAuthenticated)
			sess.taken.Leave()
		default:
			_ = sess.sendError(errUnknownEvent)
			sess.taken.Leave()
		}
	}
}

func (s *Server) handleHello(stream producerpb.ProducerStream_StreamServer, call *drain.Call) (*streamSession, error) {
	first, err := handshake.First(stream.Recv, call)
	if err != nil {
		return nil, err
	}
	hello, ok := first.Event.(*producerpb.ProducerEvent_Hello)
	if !ok {
		return nil, status.Errorf(codes.FailedPrecondition, "first event must be Hello")
	}
	if s.Validator == nil {
		return nil, status.Errorf(codes.Internal, "no producer validator configured")
	}
	token := strings.TrimSpace(hello.Hello.Token)
	if token == "" {
		return nil, status.Errorf(codes.Unauthenticated, "missing token")
	}
	claims, err := auth.ValidateContext(stream.Context(), s.Validator, token)
	if err != nil {
		return nil, authstatus.Stream(err)
	}
	// Binding-scoped tokens are HTTP-only: the stream has no per-command or
	// webhook authorization (platform ADR-0022 C1.2). A topic controller
	// creates no task over HTTP either.
	if refused := authclaims.RefusedOnStream(claims); refused != nil {
		if errors.Is(refused, authclaims.ErrStreamNotAllowed) {
			metrics.BindingScopeDeniedTotal.WithLabelValues(authclaims.ErrStreamNotAllowed.Error(), streamRoute).Inc()
		}
		return nil, status.Error(codes.PermissionDenied, refused.Error())
	}
	tenantID, err := authclaims.ResolveTenantID(claims)
	if err != nil {
		return nil, status.Error(codes.PermissionDenied, "invalid tenant claims")
	}
	sess := newStreamSession(stream.Context(), stream)
	sess.tenantID = tenantID
	sess.subject = claims.Subject
	sess.grant = commandgrant.FromEventTypes(claims.EventTypes)
	if err := sess.send(&producerpb.ServerEvent{Event: &producerpb.ServerEvent_HelloAck{
		HelloAck: &producerpb.HelloAck{TenantId: sess.tenantID, Subject: sess.subject},
	}}); err != nil {
		sess.closeWriter()
		return nil, err
	}
	return sess, nil
}

func (s *Server) handleCreate(ctx context.Context, sess *streamSession, req *producerpb.CreateTask) {
	ctx = s.begin(ctx)
	ack := s.confirmed(ctx, sess, s.processCreate(ctx, sess, req))
	_ = sess.send(&producerpb.ServerEvent{Event: &producerpb.ServerEvent_CreateAck{CreateAck: ack}})
}

// begin returns the context of one message, in which the leader gates of the
// stores note the groups its acks are decided from.
func (s *Server) begin(ctx context.Context) context.Context {
	if len(s.Groups) == 0 {
		return ctx
	}
	ctx, _ = leadership.Begin(ctx, s.Groups)
	return ctx
}

// confirmed returns ack, unless it says something that the store of this
// node has to bear out and the node is not confirmed as the leader: then the
// producer is told that no leader took the create, and nothing was written
// for it. The acks of one message share a confirmation.
func (s *Server) confirmed(ctx context.Context, sess *streamSession, ack *producerpb.CreateAck) *producerpb.CreateAck {
	if len(s.Groups) == 0 || ack == nil || !ack.Ok && !apierror.StatusDecidedFromTheStore(apierror.Status(ack.Code)) {
		return ack
	}
	if err := leadership.Confirm(ctx); err != nil {
		return refusedCreate(ack.Seq, apierror.Stream(ctx, s.Logger, err, "route", streamRoute, "tenantId", sess.tenantID))
	}
	return ack
}

// processCreate validates one CreateTask request, invokes the scheduler,
// and returns the resulting CreateAck. Shared by handleCreate (single
// ack) and handleCreateBatch (acks coalesced into CreateAckBatch).
func (s *Server) processCreate(ctx context.Context, sess *streamSession, req *producerpb.CreateTask) *producerpb.CreateAck {
	if req == nil {
		return refusedCreate(0, errNilRequest)
	}
	if refusal := s.RateLimits.Take(ctx, ratelimit.CreateTask, sess.tenantID); refusal != nil {
		return refusedCreate(req.Seq, refusal.Err())
	}
	cmd := domain.Command(strings.TrimSpace(req.Command))
	if !sess.grant.MayCreate(cmd) {
		return s.reservedRefusal(sess, req.Seq, cmd)
	}
	if err := s.Limits.Body(int64(len(req.Payload))); err != nil {
		return refusedCreate(req.Seq, domain.AsError(err))
	}
	task, err := s.create(ctx, sess, cmd, req)
	if err != nil {
		return refusedCreate(req.Seq, apierror.Stream(ctx, s.Logger, err, "route", streamRoute, "tenantId", sess.tenantID))
	}
	return &producerpb.CreateAck{Seq: req.Seq, Ok: true, TaskId: task.ID}
}

// refusedCreate is the ack of a create that failed. The text starts with the
// code for the clients that predate the code field.
func refusedCreate(seq uint64, e *domain.Error) *producerpb.CreateAck {
	return &producerpb.CreateAck{Seq: seq, Code: e.Code, ErrorMessage: e.Error()}
}

// create validates what the scheduler does not see of a request and creates
// its task.
func (s *Server) create(ctx context.Context, sess *streamSession, cmd domain.Command, req *producerpb.CreateTask) (*domain.Task, error) {
	if !domain.ValidCommand(cmd) {
		return nil, domain.ErrInvalidCommand
	}
	if req.DelaySeconds < 0 {
		return nil, errInvalidDelay
	}
	// NUL separates the components of a stored idempotency key; no client
	// key may contain it, on any transport.
	if !coretask.ValidIdempotencyKey(req.IdempotencyKey) {
		return nil, errInvalidIdempotency
	}
	var runAt time.Time
	if req.RunAt != nil {
		if req.RunAt.CheckValid() != nil {
			return nil, errInvalidRunAt
		}
		runAt = req.RunAt.AsTime()
	}
	payload := string(req.Payload)
	if payload == "" {
		payload = "null"
	}
	if req.ExpiresAt != nil {
		if req.ExpiresAt.CheckValid() != nil {
			return nil, errInvalidExpiresAt
		}
		ctx = domain.WithTaskExpiry(ctx, req.ExpiresAt.AsTime())
	}
	ctx = domain.WithMaxDeferrals(ctx, int(req.MaxDeferrals))
	ctx = domain.WithTaskMetadata(ctx, req.Metadata)
	ctx = domain.WithConcurrency(ctx, req.ConcurrencyKey, int(req.ConcurrencyLimit))
	// A stream has no headers per create: these fields are the trace of the
	// request that asked for this one.
	ctx = tracing.ContextWithRemoteParent(ctx, req.TraceParent, req.TraceState)
	return s.Scheduler.CreateTask(
		ctx,
		cmd,
		payload,
		int(req.Priority),
		req.Webhook,
		int(req.MaxAttempts),
		// The key is scoped by the tenant of the session, as on HTTP: two
		// tenants can use the same client key (ADR 0018 rule 3).
		coretask.TenantIdempotencyKey(sess.tenantID, req.IdempotencyKey),
		req.DeduplicationKey,
		req.TaskId,
		runAt,
		int(req.DelaySeconds),
		sess.tenantID,
	)
}

// handleCreateBatch creates the tasks of one message one after another and
// answers all of them with one CreateAckBatch. Their order is part of the
// protocol: an ordered queue delivers the tasks of a concurrency key in the order
// of their creation (ADR 0021). It is also cheaper than a goroutine for each task.
// Those showed up in the profile with a stack each, and all of them waited for the
// commit coalescer of the storage, which writes one after another anyway.
func (s *Server) handleCreateBatch(ctx context.Context, sess *streamSession, req *producerpb.CreateTaskBatch) {
	if req == nil || len(req.Tasks) == 0 {
		return
	}
	_ = sess.send(&producerpb.ServerEvent{Event: &producerpb.ServerEvent_CreateAckBatch{
		CreateAckBatch: &producerpb.CreateAckBatch{Acks: s.processBatch(s.begin(ctx), sess, req.Tasks)},
	}})
}

// processBatch creates every task of a batch, or none, and returns the acks
// as they may be sent: see confirmed. A batch over a limit is
// refused whole, like the same batch over HTTP. So is a batch holding a
// reserved cf- command the session's grant does not name, before any create
// (CFP-122 contracts §8): the refused item's ack has the code
// event_type_not_allowed; every other item's ack has batch_refused. The rate of
// the tenant counts each item by itself: those beyond it are refused, and the
// others are created.
func (s *Server) processBatch(ctx context.Context, sess *streamSession, tasks []*producerpb.CreateTask) []*producerpb.CreateAck {
	acks := make([]*producerpb.CreateAck, len(tasks))
	if err := s.batchOverLimit(tasks); err != nil {
		for i, t := range tasks {
			acks[i] = s.confirmed(ctx, sess, refusedCreate(t.GetSeq(), domain.AsError(err)))
		}
		return acks
	}
	refused := false
	for i, t := range tasks {
		if t == nil {
			continue
		}
		if cmd := domain.Command(strings.TrimSpace(t.Command)); !sess.grant.MayCreate(cmd) {
			acks[i] = s.reservedRefusal(sess, t.Seq, cmd)
			refused = true
		}
	}
	if refused {
		for i, t := range tasks {
			if acks[i] == nil {
				acks[i] = refusedCreate(t.GetSeq(), domain.ErrBatchRefused)
			}
			acks[i] = s.confirmed(ctx, sess, acks[i])
		}
		return acks
	}
	// Each task is a create of its own, with its own part of the message: one
	// that was written keeps its ack whatever happens to the ones beside it,
	// and those that wait for a majority share the round.
	for i, t := range tasks {
		item, _ := leadership.Part(ctx)
		acks[i] = s.confirmed(item, sess, s.processCreate(item, sess, t))
	}
	return acks
}

// batchOverLimit refuses a batch with too many items or with too much payload.
// The payloads of a batch count together, as they do in the body of an HTTP
// batch.
func (s *Server) batchOverLimit(tasks []*producerpb.CreateTask) error {
	if err := s.Limits.CreateBatch(len(tasks)); err != nil {
		return err
	}
	var size int64
	for _, t := range tasks {
		size += int64(len(t.GetPayload()))
	}
	return s.Limits.Body(size)
}

// reservedRefusal is the ack of a create the session's grant may not make,
// with one secret-free audit line.
func (s *Server) reservedRefusal(sess *streamSession, seq uint64, cmd domain.Command) *producerpb.CreateAck {
	logged := string(cmd)
	if len(logged) > maxLoggedCommand {
		logged = logged[:maxLoggedCommand]
	}
	s.Logger.Warn("reserved command create refused",
		"event", "codeq_reserved_command_create_denied",
		"route", streamRoute, "tenantId", sess.tenantID, "command", logged)
	return refusedCreate(seq, domain.ErrEventTypeNotAllowed)
}

const (
	// maxLoggedCommand bounds the client-chosen command in an audit line.
	maxLoggedCommand = 128
	// streamRoute names this stream in logs, where the HTTP API has a route.
	streamRoute = "grpc_producer_stream"
)

// Messages of a producer the stream refuses with invalid_request.
var (
	errAlreadyAuthenticated = domain.ErrInvalidRequest.Withf("the stream is already authenticated: Hello is only its first message")
	errUnknownEvent         = domain.ErrInvalidRequest.Withf("unknown event")
	errNilRequest           = domain.ErrInvalidRequest.Withf("empty create")
	errInvalidDelay         = domain.ErrInvalidRequest.Withf("invalid 'delaySeconds' (must be >= 0)")
	errInvalidIdempotency   = domain.ErrInvalidRequest.Withf("invalid 'idempotencyKey' (it must not contain a NUL character)")
	errInvalidRunAt         = domain.ErrInvalidRequest.Withf("invalid 'runAt'")
	errInvalidExpiresAt     = domain.ErrInvalidRequest.Withf("invalid 'expiresAt'")
)

// pre-flight check that the gRPC server interface is satisfied.
var _ producerpb.ProducerStreamServer = (*Server)(nil)
