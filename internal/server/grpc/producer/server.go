// Package producer implements the producer-facing streaming gRPC server.
// Producers open a long-lived bidirectional stream, send Hello once to
// authenticate, then pipeline CreateTask, Publish and CancelTask events. The
// server fans out to the scheduler and acks each event by seq once durable. The
// tasks of a CreateTaskBatch are created together (SchedulerService.CreateTasks).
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

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/osvaldoandrade/codeq/internal/authclaims"
	"github.com/osvaldoandrade/codeq/internal/commandgrant"
	"github.com/osvaldoandrade/codeq/internal/core/leadership"
	"github.com/osvaldoandrade/codeq/internal/core/limits"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/observability/tracing"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/crew"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/drain"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/ending"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/handshake"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/leaders"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/oldnames"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Scheduler is what the producer stream needs to create tasks and to cancel
// them.
type Scheduler interface {
	CreateTask(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, maxAttempts int, idempotencyKey, deduplicationKey, taskID string, runAt time.Time, delaySeconds int, tenantID string) (*domain.Task, error)
	// CreateTasks creates the tasks of a batch together. Each create has its own
	// outcome.
	CreateTasks(creates []coretask.Create) []coretask.Created
	// CancellationAvailable returns why no task can be cancelled now, or nil.
	CancellationAvailable() error
	TaskToCancel(ctx context.Context, id string) (*domain.Task, error)
	CancelTask(ctx context.Context, cancel coretask.Cancel) (*domain.Task, error)
}

// Server hosts the ProducerStream service. One instance per codeq
// process; concurrent streams are isolated via per-stream goroutines.
type Server struct {
	producerv1.UnimplementedProducerStreamServer

	Scheduler Scheduler
	// Messages publishes to topics.
	Messages  MessagePublisher
	Validator auth.Validator
	Logger    *slog.Logger
	// Limits bounds the payload and the items of one message. The zero value
	// bounds neither.
	Limits limits.Limits
	// RateLimits bounds how much a tenant creates, publishes and cancels in a time.
	// nil does not.
	RateLimits *ratelimit.API
	// Audit has the cancels of administrators, as over HTTP. nil keeps none.
	Audit Trail
	// MaxMessageBytes is the largest message that the listener takes. The producer
	// is told, so that it does not lose its stream with a larger one.
	MaxMessageBytes int
	// Groups are the Raft groups of the node. An ack that was decided without
	// a commit, the task a create joined for example, is sent only once the
	// node is confirmed as their leader (ADR 0028). Empty without Raft.
	Groups []leadership.Group
	// Notice tells the streams when this node serves them no longer. nil never does.
	Notice *drain.Notice
	// Leaders knows whether this node can store tasks, and which one can when it
	// cannot. nil is for a node without Raft.
	Leaders *leaders.Guide

	oldName oldnames.Warning // about the clients that open the stream by it
}

// New builds a Server. Validator is required — without it the server
// has no way to authenticate Hello messages.
func New(scheduler Scheduler, validator auth.Validator, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	return &Server{
		Scheduler: scheduler,
		Validator: validator,
		Logger:    logger,
	}
}

// Register serves the stream under its name and under the one it had before
// v0.9.0.
func (s *Server) Register(to grpc.ServiceRegistrar) {
	producerv1.RegisterProducerStreamServer(to, s)
	to.RegisterService(oldnames.Producer(func(stream grpc.ServerStream) error {
		return s.open(&grpc.GenericServerStream[producerv1.ProducerEvent, producerv1.ServerEvent]{ServerStream: stream}, true)
	}), s)
}

// streamSession is the per-connection state. Sends are funneled through
// a dedicated writer goroutine reading from sendCh, mirroring the worker
// server (Phase 6 / M1) — profile showed sendMu mutex contention was the
// single largest source of delay across all the stream sessions.
type streamSession struct {
	stream   producerv1.ProducerStream_StreamServer
	tenantID string
	subject  string
	// grant decides which reserved cf- commands the stream may create.
	grant commandgrant.Grant
	// cancelsAny says that the token holds codeq:tasks:cancel, by itself or as an
	// administrator: it may cancel what it may not create.
	cancelsAny bool

	ctx        context.Context
	sendCh     chan *producerv1.ServerEvent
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

func newStreamSession(ctx context.Context, stream producerv1.ProducerStream_StreamServer) *streamSession {
	s := &streamSession{
		stream:     stream,
		ctx:        ctx,
		sendCh:     make(chan *producerv1.ServerEvent, sendChanBuffer),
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

func (s *streamSession) send(ev *producerv1.ServerEvent) error {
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

// sendError reports a failure that belongs to no message of the producer.
func (s *streamSession) sendError(e *domain.Error) error {
	return s.send(&producerv1.ServerEvent{Event: &producerv1.ServerEvent_Error{
		Error: &producerv1.ServerError{Refusal: refusalOf(e)},
	}})
}

// notLeader tells the producer that this node stores no tasks, and where the leader
// takes producers. It returns the error that ends the stream.
func (s *streamSession) notLeader(guide *leaders.Guide) error {
	if err := s.send(&producerv1.ServerEvent{Event: &producerv1.ServerEvent_Error{Error: &producerv1.ServerError{
		LeaderAddr: guide.Leader(s.ctx), Refusal: refusalOf(domain.ErrNotLeader),
	}}}); err != nil {
		return err
	}
	return ending.Because(codes.Unavailable, domain.ErrNotLeader)
}

// refusalOf is e as the producer gets it.
func refusalOf(e *domain.Error) *producerv1.Refusal {
	refusal := &producerv1.Refusal{Code: e.Code, Message: e.Message}
	if wait, passes := domain.RetryAfter(e); passes {
		refusal.RetryAfter = durationpb.New(wait)
	}
	return refusal
}

// Stream is the bidirectional rpc. First message MUST be Hello; the
// server validates the token and replies with HelloAck. Subsequent
// events fan out to the goroutines of a crew so a slow Pebble commit
// can't head-of-line the read loop.
func (s *Server) Stream(stream producerv1.ProducerStream_StreamServer) error {
	return s.open(stream, false)
}

// open serves a stream. old says that its client has opened it under the name from
// before v0.9.0, and does not understand everything that this package can say.
func (s *Server) open(stream producerv1.ProducerStream_StreamServer, old bool) error {
	return ending.Status(s.serve(stream, old), refusalOf)
}

func (s *Server) serve(stream producerv1.ProducerStream_StreamServer, old bool) error {
	call, leave := s.Notice.Join()
	defer leave()
	sess, err := s.handleHello(stream, call)
	if err != nil {
		return err
	}
	// Drain the writer before letting the rpc handler return; otherwise
	// a final CreateAck in flight could race the stream's runtime
	// teardown.
	defer sess.closeWriter()

	guide := s.Leaders
	if old {
		s.oldName.Log(sess.ctx, s.Logger, streamRoute, sess.tenantID)
		guide = nil // the stream stays, as it always has, and each create is refused
	}
	over, serves := guide.Serves()
	if !serves {
		return sess.notLeader(guide)
	}
	if err := sess.send(&producerv1.ServerEvent{Event: &producerv1.ServerEvent_HelloAck{
		HelloAck: &producerv1.HelloAck{TenantId: sess.tenantID, Subject: sess.subject, MaxMessageBytes: int64(s.MaxMessageBytes)},
	}}); err != nil {
		return err
	}
	err = s.work(sess, call, guide, over)
	if errors.Is(err, domain.ErrNotLeader) {
		return sess.notLeader(guide)
	}
	return err
}

// work takes the messages of the producer until the stream has to end, and returns
// why: domain.ErrNotLeader when over is done. Every message that it has taken is
// answered then.
func (s *Server) work(sess *streamSession, call *drain.Call, guide *leaders.Guide, over context.Context) error {
	ctx := sess.ctx
	messages := crew.New(crew.PerStream)
	defer messages.Wait()

	// The stream is read in a goroutine of its own, because a Recv ends only together
	// with this call.
	ended := make(chan error, 2) // room for what receive returns, and for the end of over
	go func() { ended <- s.receive(ctx, sess, messages) }()
	defer context.AfterFunc(over, func() { ended <- domain.ErrNotLeader })()
	var why error
	select {
	case why = <-ended:
	case <-call.Given():
		_ = sess.send(&producerv1.ServerEvent{Event: &producerv1.ServerEvent_Drain{Drain: &producerv1.Drain{
			GraceSeconds: call.GraceSeconds(), LeaderAddr: guide.Successor(ctx),
		}}})
		why = call.Await(ended, sess.taken, func() bool { return false })
	}
	if errors.Is(why, domain.ErrNotLeader) {
		<-sess.taken.Close()
	}
	return why
}

// receive reads the messages of a stream until the client closes it, and until the
// server has ended it.
func (s *Server) receive(ctx context.Context, sess *streamSession, messages *crew.Crew) error {
	for {
		ev, err := sess.stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			return err
		}
		if !sess.taken.Enter() {
			return nil
		}
		answer := s.take(ctx, sess, ev)
		if answer == nil {
			sess.taken.Leave()
			continue
		}
		messages.Do(func() { answer(); sess.taken.Leave() })
	}
}

// take looks at one event in the read loop. It returns what answers the event, which
// runs in a crew, or nil when the stream has refused the event already.
func (s *Server) take(ctx context.Context, sess *streamSession, ev *producerv1.ProducerEvent) func() {
	switch e := ev.Event.(type) {
	case *producerv1.ProducerEvent_Create:
		return func() { s.handleCreate(ctx, sess, e.Create) }
	case *producerv1.ProducerEvent_CreateBatch:
		return func() { s.handleCreateBatch(ctx, sess, e.CreateBatch) }
	case *producerv1.ProducerEvent_Publish:
		return func() { s.handlePublish(ctx, sess, e.Publish) }
	case *producerv1.ProducerEvent_Cancel:
		return func() { s.handleCancel(ctx, sess, e.Cancel) }
	case *producerv1.ProducerEvent_Hello:
		_ = sess.sendError(errAlreadyAuthenticated)
	default:
		_ = sess.sendError(errUnknownEvent)
	}
	return nil
}

func (s *Server) handleHello(stream producerv1.ProducerStream_StreamServer, call *drain.Call) (*streamSession, error) {
	first, err := handshake.First(stream.Recv, call)
	if err != nil {
		return nil, err
	}
	hello, ok := first.Event.(*producerv1.ProducerEvent_Hello)
	if !ok {
		return nil, ending.Because(codes.FailedPrecondition, domain.ErrInvalidRequest.Withf("first event must be Hello"))
	}
	if s.Validator == nil {
		return nil, ending.Because(codes.Internal, domain.ErrInternal.Withf("no producer validator configured"))
	}
	token := strings.TrimSpace(hello.Hello.Token)
	if token == "" {
		return nil, ending.Because(codes.Unauthenticated, domain.ErrUnauthorized.Withf("missing token"))
	}
	claims, err := auth.ValidateContext(stream.Context(), s.Validator, token)
	if err != nil {
		return nil, ending.Token(err, streamRoute)
	}
	// Binding-scoped tokens are HTTP-only: the stream has no per-command or
	// webhook authorization (platform ADR-0022 C1.2). A topic controller
	// creates no task over HTTP either.
	if refused := authclaims.RefusedOnStream(claims); refused != nil {
		return nil, ending.Token(refused, streamRoute)
	}
	tenantID, err := authclaims.ResolveTenantID(claims)
	if err != nil {
		return nil, ending.Because(codes.PermissionDenied, domain.ErrForbidden.Withf("invalid tenant claims"))
	}
	sess := newStreamSession(stream.Context(), stream)
	sess.tenantID = tenantID
	sess.subject = claims.Subject
	sess.grant = commandgrant.FromEventTypes(claims.EventTypes)
	sess.cancelsAny = authclaims.IsAdmin(claims) || claims.HasScope(auth.ScopeTasksCancel)
	return sess, nil
}

func (s *Server) handleCreate(ctx context.Context, sess *streamSession, req *producerv1.CreateTask) {
	ctx = s.begin(ctx)
	ack := s.confirmed(ctx, sess, s.processCreate(ctx, sess, req))
	_ = sess.send(&producerv1.ServerEvent{Event: &producerv1.ServerEvent_CreateAck{CreateAck: ack}})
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
func (s *Server) confirmed(ctx context.Context, sess *streamSession, ack *producerv1.CreateAck) *producerv1.CreateAck {
	if len(s.Groups) == 0 || !ack.Ok && !apierror.StatusDecidedFromTheStore(apierror.Status(ack.GetRefusal().GetCode())) {
		return ack
	}
	if err := leadership.Confirm(ctx); err != nil {
		return refusedCreate(ack.Seq, apierror.Stream(ctx, s.Logger, err, "route", streamRoute, "tenantId", sess.tenantID))
	}
	return ack
}

// processCreate validates one CreateTask request, invokes the scheduler,
// and returns the resulting CreateAck.
func (s *Server) processCreate(ctx context.Context, sess *streamSession, req *producerv1.CreateTask) *producerv1.CreateAck {
	c, refusal := s.accept(ctx, sess, req)
	if refusal != nil {
		return refusal
	}
	task, err := s.Scheduler.CreateTask(c.Context, c.Command, c.Payload, c.Priority, c.Webhook, c.MaxAttempts, c.IdempotencyKey, c.DeduplicationKey, c.TaskID, c.RunAt, c.DelaySeconds, c.TenantID)
	return s.ack(ctx, sess, req.Seq, task, err)
}

// accept returns what a CreateTask request, alone or in a batch, asks the scheduler
// for, or the ack that refuses it.
func (s *Server) accept(ctx context.Context, sess *streamSession, req *producerv1.CreateTask) (coretask.Create, *producerv1.CreateAck) {
	if req == nil {
		return coretask.Create{}, refusedCreate(0, errNilRequest)
	}
	if refusal := s.RateLimits.Take(ctx, ratelimit.CreateTask, sess.tenantID); refusal != nil {
		return coretask.Create{}, refusedCreate(req.Seq, refusal.Err())
	}
	cmd := domain.Command(strings.TrimSpace(req.Command))
	if !sess.grant.MayCreate(cmd) {
		return coretask.Create{}, refusedCreate(req.Seq, s.refuseReserved(sess, cmd))
	}
	if err := s.Limits.Body(int64(len(req.Payload))); err != nil {
		return coretask.Create{}, refusedCreate(req.Seq, domain.AsError(err))
	}
	c, err := newCreate(ctx, sess, cmd, req)
	if err != nil {
		return coretask.Create{}, s.ack(ctx, sess, req.Seq, nil, err)
	}
	return c, nil
}

// ack says what became of a create that was accepted.
func (s *Server) ack(ctx context.Context, sess *streamSession, seq uint64, task *domain.Task, err error) *producerv1.CreateAck {
	if err != nil {
		return refusedCreate(seq, apierror.Stream(ctx, s.Logger, err, "route", streamRoute, "tenantId", sess.tenantID))
	}
	return &producerv1.CreateAck{Seq: seq, Ok: true, TaskId: task.ID}
}

// refusedCreate is the ack of a create that failed.
func refusedCreate(seq uint64, e *domain.Error) *producerv1.CreateAck {
	return &producerv1.CreateAck{Seq: seq, Refusal: refusalOf(e)}
}

// newCreate returns what a request asks the scheduler for. It validates what the
// scheduler does not see of the request.
func newCreate(ctx context.Context, sess *streamSession, cmd domain.Command, req *producerv1.CreateTask) (coretask.Create, error) {
	if !domain.ValidCommand(cmd) {
		return coretask.Create{}, domain.ErrInvalidCommand
	}
	if req.DelaySeconds < 0 {
		return coretask.Create{}, errInvalidDelay
	}
	// NUL separates the components of a stored idempotency key; no client
	// key may contain it, on any transport.
	if !coretask.ValidIdempotencyKey(req.IdempotencyKey) {
		return coretask.Create{}, errInvalidIdempotency
	}
	runAt, err := startOf(req.RunAt)
	if err != nil {
		return coretask.Create{}, err
	}
	if req.ExpiresAt != nil {
		if req.ExpiresAt.CheckValid() != nil {
			return coretask.Create{}, errInvalidExpiresAt
		}
		ctx = domain.WithTaskExpiry(ctx, req.ExpiresAt.AsTime())
	}
	ctx = domain.WithMaxDeferrals(ctx, int(req.MaxDeferrals))
	ctx = domain.WithTaskMetadata(ctx, req.Metadata)
	ctx = domain.WithConcurrency(ctx, req.ConcurrencyKey, int(req.ConcurrencyLimit))
	// A stream has no headers per create: these fields are the trace of the
	// request that asked for this one.
	ctx = tracing.ContextWithRemoteParent(ctx, req.TraceParent, req.TraceState)
	return coretask.Create{
		Context: ctx, Command: cmd, Payload: storedPayload(req.Payload), Priority: int(req.Priority), Webhook: req.Webhook, MaxAttempts: int(req.MaxAttempts),
		// The key is scoped by the tenant of the session, as on HTTP: two
		// tenants can use the same client key (ADR 0018 rule 3).
		IdempotencyKey:   coretask.TenantIdempotencyKey(sess.tenantID, req.IdempotencyKey),
		DeduplicationKey: req.DeduplicationKey, TaskID: req.TaskId,
		RunAt: runAt, DelaySeconds: int(req.DelaySeconds), TenantID: sess.tenantID,
	}, nil
}

// startOf returns when a worker can have a task at the earliest. The zero time is
// that of a request that does not say.
func startOf(runAt *timestamppb.Timestamp) (time.Time, error) {
	if runAt == nil {
		return time.Time{}, nil
	}
	if runAt.CheckValid() != nil {
		return time.Time{}, errInvalidRunAt
	}
	return runAt.AsTime(), nil
}

// storedPayload returns the payload of a request as it is stored. That of a request
// without one is null.
func storedPayload(payload []byte) string {
	if len(payload) == 0 {
		return "null"
	}
	return string(payload)
}

// handleCreateBatch creates the tasks of one message together and answers all of
// them with one CreateAckBatch. Their order is part of the protocol: an ordered
// queue delivers the tasks of a concurrency key in the order of their creation
// (ADR 0021), and that is the order of the message.
func (s *Server) handleCreateBatch(ctx context.Context, sess *streamSession, req *producerv1.CreateTaskBatch) {
	_ = sess.send(&producerv1.ServerEvent{Event: &producerv1.ServerEvent_CreateAckBatch{
		CreateAckBatch: &producerv1.CreateAckBatch{Acks: s.processBatch(s.begin(ctx), sess, req.GetTasks())},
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
func (s *Server) processBatch(ctx context.Context, sess *streamSession, tasks []*producerv1.CreateTask) []*producerv1.CreateAck {
	acks := make([]*producerv1.CreateAck, len(tasks))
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
			acks[i] = refusedCreate(t.Seq, s.refuseReserved(sess, cmd))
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
	s.createTogether(ctx, sess, tasks, acks)
	return acks
}

// createTogether creates the tasks of a batch that nothing refuses as a whole, and
// puts their acks into acks. Each task is a create of its own, with its own part of
// the message: one that was written keeps its ack whatever happens to the ones
// beside it, and those that wait for a majority share the round.
func (s *Server) createTogether(ctx context.Context, sess *streamSession, tasks []*producerv1.CreateTask, acks []*producerv1.CreateAck) {
	parts := make([]context.Context, len(tasks))
	creates, items := make([]coretask.Create, 0, len(tasks)), make([]int, 0, len(tasks))
	for i, t := range tasks {
		parts[i], _ = leadership.Part(ctx)
		c, refusal := s.accept(parts[i], sess, t)
		if refusal != nil {
			acks[i] = refusal
			continue
		}
		creates, items = append(creates, c), append(items, i)
	}
	for n, created := range s.Scheduler.CreateTasks(creates) {
		i := items[n]
		acks[i] = s.ack(parts[i], sess, tasks[i].Seq, created.Task, created.Err)
	}
	for i, part := range parts {
		acks[i] = s.confirmed(part, sess, acks[i])
	}
}

// batchOverLimit refuses a batch with too many items or with too much payload.
// The payloads of a batch count together, as they do in the body of an HTTP
// batch.
func (s *Server) batchOverLimit(tasks []*producerv1.CreateTask) error {
	if err := s.Limits.CreateBatch(len(tasks)); err != nil {
		return err
	}
	var size int64
	for _, t := range tasks {
		size += int64(len(t.GetPayload()))
	}
	return s.Limits.Body(size)
}

// refuseReserved refuses a create or a publish that the session's grant may not
// make, with one secret-free audit line.
func (s *Server) refuseReserved(sess *streamSession, cmd domain.Command) *domain.Error {
	s.logReserved(sess, "reserved command create refused", "codeq_reserved_command_create_denied", cmd)
	return domain.ErrEventTypeNotAllowed
}

// logReserved writes the line about a reserved command that the session's grant does
// not name.
func (s *Server) logReserved(sess *streamSession, message, event string, cmd domain.Command) {
	logged := string(cmd)
	if len(logged) > maxLoggedCommand {
		logged = logged[:maxLoggedCommand]
	}
	s.Logger.Warn(message, "event", event, "route", streamRoute, "tenantId", sess.tenantID, "command", logged)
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
var _ producerv1.ProducerStreamServer = (*Server)(nil)
