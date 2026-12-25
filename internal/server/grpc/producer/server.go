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
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/osvaldoandrade/codeq/internal/authclaims"
	"github.com/osvaldoandrade/codeq/internal/authstatus"
	"github.com/osvaldoandrade/codeq/internal/commandgrant"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/internal/upcoming"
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

// Stream is the bidirectional rpc. First message MUST be Hello; the
// server validates the token and replies with HelloAck. Subsequent
// CreateTask events fan out to per-event goroutines so a slow Pebble
// commit can't head-of-line the read loop.
func (s *Server) Stream(stream producerpb.ProducerStream_StreamServer) error {
	ctx := stream.Context()
	sess, err := s.handleHello(stream)
	if err != nil {
		return err
	}
	// Drain the writer before letting the rpc handler return; otherwise
	// a final CreateAck in flight could race the stream's runtime
	// teardown.
	defer sess.closeWriter()

	var wg sync.WaitGroup
	for {
		ev, err := stream.Recv()
		if err != nil {
			wg.Wait()
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		select {
		case <-ctx.Done():
			wg.Wait()
			return ctx.Err()
		default:
		}

		switch e := ev.Event.(type) {
		case *producerpb.ProducerEvent_Hello:
			_ = sess.send(&producerpb.ServerEvent{Event: &producerpb.ServerEvent_Error{
				Error: &producerpb.ServerError{
					Code:    codes.FailedPrecondition.String(),
					Message: "already-authenticated",
				},
			}})
		case *producerpb.ProducerEvent_Create:
			wg.Add(1)
			go func(req *producerpb.CreateTask) {
				defer wg.Done()
				s.handleCreate(ctx, sess, req)
			}(e.Create)
		case *producerpb.ProducerEvent_CreateBatch:
			wg.Add(1)
			go func(req *producerpb.CreateTaskBatch) {
				defer wg.Done()
				s.handleCreateBatch(ctx, sess, req)
			}(e.CreateBatch)
		default:
			_ = sess.send(&producerpb.ServerEvent{Event: &producerpb.ServerEvent_Error{
				Error: &producerpb.ServerError{Code: codes.InvalidArgument.String(), Message: "unknown-event"},
			}})
		}
	}
}

func (s *Server) handleHello(stream producerpb.ProducerStream_StreamServer) (*streamSession, error) {
	first, err := stream.Recv()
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
	// webhook authorization (platform ADR-0022 C1.2).
	if authclaims.RequiresBindingScope(claims) {
		metrics.BindingScopeDeniedTotal.WithLabelValues(authclaims.ErrStreamNotAllowed.Error(), "grpc_producer_stream").Inc()
		return nil, status.Error(codes.PermissionDenied, authclaims.ErrStreamNotAllowed.Error())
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
	s.warnUpcoming(sess, upcoming.BodyTooLarge(int64(len(req.GetPayload()))))
	ack := s.processCreate(ctx, sess, req)
	_ = sess.send(&producerpb.ServerEvent{Event: &producerpb.ServerEvent_CreateAck{CreateAck: ack}})
}

// processCreate validates one CreateTask request, invokes the scheduler,
// and returns the resulting CreateAck. Shared by handleCreate (single
// ack) and handleCreateBatch (acks coalesced into CreateAckBatch).
func (s *Server) processCreate(ctx context.Context, sess *streamSession, req *producerpb.CreateTask) *producerpb.CreateAck {
	if req == nil {
		return &producerpb.CreateAck{Ok: false, ErrorMessage: "nil request"}
	}
	cmd := domain.Command(strings.TrimSpace(req.Command))
	if cmd == "" {
		return &producerpb.CreateAck{Seq: req.Seq, Ok: false, ErrorMessage: "command is required"}
	}
	if !sess.grant.MayCreate(cmd) {
		return s.reservedRefusal(sess, req.Seq, cmd)
	}
	if req.DelaySeconds < 0 {
		return &producerpb.CreateAck{Seq: req.Seq, Ok: false, ErrorMessage: "delaySeconds must be >= 0"}
	}
	// NUL separates the components of a stored idempotency key; no client
	// key may contain it, on any transport.
	if !coretask.ValidIdempotencyKey(req.IdempotencyKey) {
		return &producerpb.CreateAck{Seq: req.Seq, Ok: false, ErrorMessage: "invalid 'idempotencyKey'"}
	}
	var runAt time.Time
	if req.RunAt != nil {
		runAt = req.RunAt.AsTime()
	}
	payload := string(req.Payload)
	if payload == "" {
		payload = "null"
	}
	if req.ExpiresAt != nil {
		if err := req.ExpiresAt.CheckValid(); err != nil {
			return &producerpb.CreateAck{Seq: req.Seq, Ok: false, ErrorMessage: "invalid expiresAt"}
		}
		ctx = domain.WithTaskExpiry(ctx, req.ExpiresAt.AsTime())
	}
	s.warnUpcoming(sess, upcoming.CommandInvalid(cmd), upcoming.DelayTooLong(int(req.DelaySeconds), runAt))
	task, err := s.Scheduler.CreateTask(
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
	if err != nil {
		return &producerpb.CreateAck{Seq: req.Seq, Ok: false, ErrorMessage: err.Error()}
	}
	return &producerpb.CreateAck{Seq: req.Seq, Ok: true, TaskId: task.ID}
}

// handleCreateBatch fans out N CreateTasks in parallel goroutines so
// the Pebble write loop and notifier still process them concurrently
// (the Phase 1.1 commit coalescer merges the writes into fewer Pebble
// commits). All N results are then bundled into one CreateAckBatch
// so the wire-side ack is a single Send instead of N. Net effect on
// the producer hot path: one Recv + one fan-out goroutine + one Send,
// vs N Recv + N fan-out goroutines + N Sends.
func (s *Server) handleCreateBatch(ctx context.Context, sess *streamSession, req *producerpb.CreateTaskBatch) {
	if req == nil || len(req.Tasks) == 0 {
		return
	}
	// Phase 6 / F3: process the batch serially. The previous fan-out
	// (one goroutine per task) showed up under runtime.newstack in the
	// profile: ~8 goroutine spawns per Recv, each one allocating its
	// own stack and contending on the Pebble commit coalescer that
	// already serializes commits. Doing the work inline lets a single
	// goroutine accumulate all N CreateTask invocations and emit one
	// CreateAckBatch — same wire shape, no fan-out overhead.
	_ = sess.send(&producerpb.ServerEvent{Event: &producerpb.ServerEvent_CreateAckBatch{
		CreateAckBatch: &producerpb.CreateAckBatch{Acks: s.processBatch(ctx, sess, req.Tasks)},
	}})
}

// processBatch creates every task of a batch, or none: a batch holding a
// reserved cf- command the session's grant does not name is refused whole
// before any create (CFP-122 contracts §8). The refused item's ack carries
// event_type_not_allowed; every other item's ack carries batch_refused.
func (s *Server) processBatch(ctx context.Context, sess *streamSession, tasks []*producerpb.CreateTask) []*producerpb.CreateAck {
	acks := make([]*producerpb.CreateAck, len(tasks))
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
			if acks[i] != nil {
				continue
			}
			var seq uint64
			if t != nil {
				seq = t.Seq
			}
			acks[i] = &producerpb.CreateAck{Seq: seq, Ok: false, ErrorMessage: errBatchRefused}
		}
		return acks
	}
	var size int64
	for _, t := range tasks {
		size += int64(len(t.GetPayload()))
	}
	s.warnUpcoming(sess, upcoming.BodyTooLarge(size), upcoming.BatchTooLarge(len(tasks), upcoming.MaxBatchItems))
	for i, t := range tasks {
		acks[i] = s.processCreate(ctx, sess, t)
	}
	return acks
}

// warnUpcoming tells the operator that v0.6.0 will refuse a message of this
// stream. The message is handled as before.
func (s *Server) warnUpcoming(sess *streamSession, refusals ...upcoming.Refusal) {
	upcoming.Report(s.Logger, "grpc_producer_stream", sess.tenantID, refusals...)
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
		"route", "grpc_producer_stream", "tenantId", sess.tenantID, "command", logged)
	return &producerpb.CreateAck{Seq: seq, Ok: false, ErrorMessage: errEventTypeNotAllowed}
}

// Stable refusal codes of a reserved cf- create on the stream.
const (
	errEventTypeNotAllowed = "event_type_not_allowed"
	errBatchRefused        = "batch_refused"
	maxLoggedCommand       = 128
)

// pre-flight check that the gRPC server interface is satisfied.
var _ producerpb.ProducerStreamServer = (*Server)(nil)
