// Package worker implements the worker-facing streaming gRPC server.
// Workers open a long-lived bidirectional stream, send Hello once to
// authenticate, then loop sending Ready/Result/Nack/Defer/Heartbeat/Abandon
// events. The server pushes Task assignments down the same stream when
// claims succeed, and a TaskCancel when somebody asks to cancel a task the
// worker holds. This removes the per-call HTTP middleware tax that
// dominated CPU at peak load after Phase 1.2.
package worker

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"

	"github.com/bytedance/sonic"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/osvaldoandrade/codeq/internal/authclaims"
	"github.com/osvaldoandrade/codeq/internal/authstatus"
	"github.com/osvaldoandrade/codeq/internal/commandgrant"
	"github.com/osvaldoandrade/codeq/internal/core/leadership"
	"github.com/osvaldoandrade/codeq/internal/core/limits"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	"github.com/osvaldoandrade/codeq/internal/safeint"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/crew"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/drain"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/handshake"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/oldnames"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/auth"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Scheduler is what the worker stream needs to hand out tasks and keep
// their leases.
type Scheduler interface {
	// AwaitTask and AwaitManyTasks claim under ctx and wait for a task until
	// wait ends. They return nothing when wait ended first.
	AwaitTask(ctx, wait context.Context, workerID string, commands []domain.Command, leaseSeconds int, tenantID string) (*domain.Task, error)
	AwaitManyTasks(ctx, wait context.Context, workerID string, commands []domain.Command, leaseSeconds int, max int, tenantID string) ([]*domain.Task, error)
	// ReleaseClaims gives back claimed tasks that did not reach the worker.
	ReleaseClaims(ctx context.Context, claimed []*domain.Task)
	// The lease-holder operations take the session's worker ID and tenant:
	// the worker ID a client sends in Hello is a label inside the tenant of
	// its token, never an identity on its own (ADR 0018 rule 2).
	Heartbeat(ctx context.Context, taskID, workerID, tenantID string, extendSeconds int) (coretask.Extended, error)
	NackTask(ctx context.Context, taskID, workerID, tenantID string, nack coretask.Nack) (coretask.Returned, error)
	DeferTask(ctx context.Context, taskID, workerID, tenantID string, delaySeconds int, reason string) (coretask.Returned, error)
	Abandon(ctx context.Context, taskID, workerID, tenantID string) (coretask.Returned, error)
}

// ResultSubmitter stores the results workers report.
type ResultSubmitter interface {
	Submit(ctx context.Context, taskID string, req domain.SubmitResultRequest) (*domain.ResultRecord, error)
	BatchSubmit(ctx context.Context, items []domain.BatchSubmitItem) ([]domain.BatchSubmitResponse, error)
}

// Server hosts the WorkerStream service. One instance per codeq process;
// concurrent streams are isolated via per-stream goroutines.
type Server struct {
	workerv1.UnimplementedWorkerStreamServer

	Scheduler         Scheduler
	Results           ResultSubmitter
	Validator         auth.Validator
	ProducerValidator auth.Validator
	Logger            *slog.Logger
	DefaultLease      int
	// Limits bounds the items of one message, the payload of its results and
	// the Readys that a stream holds open. The zero value bounds nothing.
	Limits limits.Limits
	// RateLimits bounds how many Readys of a tenant claim in a time. The others
	// wait. nil does not bound them.
	RateLimits *ratelimit.API
	// Sessions gets every stream while it is open, so that its worker can be
	// told of a cancel request. nil means that nobody tells the workers.
	Sessions *Sessions
	// Groups are the Raft groups of the node. An ack that was decided without
	// a commit, the refusal of a result for example, is sent only once the
	// node is confirmed as their leader (ADR 0028). Empty without Raft.
	Groups []leadership.Group
	// Notice tells the streams when this node serves them no longer. nil never does.
	Notice *drain.Notice
}

// begin returns the context of one message that is not a Ready, in which the
// leader gates of the stores note the groups its acks are decided from. A
// Ready has none: the task it gets was leased with a commit, and when it
// finds none in a store that is behind, it goes on waiting.
func (s *Server) begin(ctx context.Context) context.Context {
	if len(s.Groups) == 0 {
		return ctx
	}
	ctx, _ = leadership.Begin(ctx, s.Groups)
	return ctx
}

// confirmed returns err, the outcome of what a worker asked for, unless it
// says something that the store of this node has to bear out and the node is
// not confirmed as the leader: then the worker is told that no leader took
// its request, and nothing was written for it.
func (s *Server) confirmed(ctx context.Context, err error) error {
	if len(s.Groups) == 0 {
		return err
	}
	return apierror.Confirmed(ctx, err)
}

// New builds a Server.
func New(scheduler Scheduler, results ResultSubmitter, validator auth.Validator, logger *slog.Logger, defaultLease int) *Server {
	return &Server{
		Scheduler:    scheduler,
		Results:      results,
		Validator:    validator,
		Logger:       logger,
		DefaultLease: defaultLease,
	}
}

// Register serves the stream under its name and under the one it had before
// v0.9.0.
func (s *Server) Register(to grpc.ServiceRegistrar) {
	workerv1.RegisterWorkerStreamServer(to, s)
	to.RegisterService(oldnames.Worker(func(stream grpc.ServerStream) error {
		return s.Stream(&grpc.GenericServerStream[workerv1.WorkerEvent, workerv1.ServerEvent]{ServerStream: stream})
	}), s)
}

// streamSession holds per-connection state. Sends are serialized via a
// dedicated writer goroutine reading from sendCh rather than a mutex
// around stream.Send: profile (Phase 6) showed the sendMu mutex
// accounting for ~74% of the mutex profile under load. The channel
// approach avoids the cache-line ping-pong that mutex contention
// produces across the many per-event handler goroutines.
type streamSession struct {
	stream   workerv1.WorkerStream_StreamServer
	workerID string
	tenantID string
	claims   *auth.Claims
	// grant is resolved from the eventTypes claim; a wildcard never
	// matches a reserved cf- command (ADR-0032 §4.8).
	grant commandgrant.Grant

	// sendCh is the writer's inbox. Buffered so per-event goroutines
	// pushing acks don't block during transient Send latency; on
	// overflow the producer falls through to ctx-canceled or the
	// channel close path.
	sendCh chan *workerv1.ServerEvent
	// sendErr captures the first Send failure so subsequent senders bail
	// fast instead of queuing into a dead stream. atomic.Pointer for
	// lock-free read on the hot path.
	sendErr atomic.Pointer[error]
	// writerDone closes when the writer goroutine has fully drained and
	// stopped. Used by Stream() to ensure no in-flight Send races the
	// rpc handler return.
	writerDone chan struct{}
	// ctx mirrors stream.Context() so send() can fall through on
	// cancellation without consulting stream.Context() each call.
	ctx context.Context
	// release gives back the tasks of an assignment that did not reach the
	// worker; see undelivered.
	release func(claimed []*domain.Task)
	// openReadys counts the Readys without an answer. admitReady adds one and
	// handleReady takes it off.
	openReadys atomic.Int64
	// taken has the messages that the server works on, and held the Readys. The gates
	// close when the server ends the stream, held first.
	taken, held *drain.Gate
}

// sendChanBuffer bounds how many ServerEvents we'll queue ahead of the
// writer. Sized large enough to absorb a burst of acks from a worker
// with N concurrent Ready/Result slots without blocking, small enough
// that pathological backpressure surfaces quickly as ctx cancellation.
const sendChanBuffer = 256

// newStreamSession wires the writer goroutine. Caller is responsible
// for invoking sess.close() before Stream() returns so the writer
// exits cleanly.
func newStreamSession(ctx context.Context, stream workerv1.WorkerStream_StreamServer) *streamSession {
	s := &streamSession{
		stream:     stream,
		sendCh:     make(chan *workerv1.ServerEvent, sendChanBuffer),
		writerDone: make(chan struct{}),
		ctx:        ctx,
		taken:      drain.NewGate(),
		held:       drain.NewGate(),
	}
	go s.writeLoop()
	return s
}

// writeLoop owns the stream's Send side. It drains sendCh until the
// channel is closed, marking the first Send failure on sendErr so
// readers can short-circuit.
func (s *streamSession) writeLoop() {
	defer close(s.writerDone)
	for ev := range s.sendCh {
		if s.sendErr.Load() != nil {
			// Already failed; drain remaining events without sending so
			// the producers' channel sends don't block.
			s.undelivered(ev)
			continue
		}
		// gRPC may take an event for a stream that is ending and drop it, so
		// the end of the stream counts as a failed Send.
		err := s.ctx.Err()
		if err == nil {
			err = s.stream.Send(ev)
		}
		if err != nil {
			s.sendErr.Store(&err)
			s.undelivered(ev)
		}
	}
}

// closeWriter signals the writer to drain and exit, then waits.
func (s *streamSession) closeWriter() {
	close(s.sendCh)
	<-s.writerDone
}

// Stream is the bidirectional rpc. First message MUST be Hello; the
// server validates the token and replies with HelloAck. Subsequent
// events fan out to the goroutines of two crews, so the read loop blocks
// on Pebble or the scheduler only when a whole crew does.
func (s *Server) Stream(stream workerv1.WorkerStream_StreamServer) error {
	call, leave := s.Notice.Join()
	defer leave()
	ctx := stream.Context()
	sess, err := s.handleHello(stream, call)
	if err != nil {
		return err
	}
	// Ensure the writer goroutine drains and exits before we return,
	// otherwise the gRPC runtime can reap the stream while a final Send
	// is still in flight.
	defer sess.closeWriter()
	// From here on the worker hears of cancel requests for the tasks it holds.
	s.Sessions.add(sess)
	defer s.Sessions.remove(sess) // before the writer closes

	// Readys wait for a task until the worker closes its side of the stream.
	// After that it could not report a result, and a Ready that went on
	// waiting would keep the stream open for good.
	wait, stopWaiting := context.WithCancel(ctx)
	// The Readys have a crew of their own, so that they never take the place of a
	// result, however many of them wait.
	readys, messages := crew.New(int(s.Limits.MaxReadyPerStream)), crew.New(crew.PerStream)
	defer messages.Wait()
	defer readys.Wait()
	defer stopWaiting()

	// The read loop has a goroutine of its own, because a Recv ends only together
	// with this call. Per-event work goes to the crews so a slow ClaimTask can't
	// head-of-line a Result.
	received := make(chan error, 1)
	go func() { received <- s.receive(ctx, wait, sess, readys, messages) }()
	select {
	case err := <-received:
		return err
	case <-call.Given():
	}
	// This node hands out no more tasks. The assignments that are on their way go out
	// before Drain does.
	stopWaiting()
	<-sess.held.Close()
	_ = sess.send(&workerv1.ServerEvent{Event: &workerv1.ServerEvent_Drain{Drain: &workerv1.Drain{GraceSeconds: call.GraceSeconds()}}})
	return call.Await(received, sess.taken, func() bool { return s.Sessions.busy(sess) })
}

// receive reads the messages of a stream until the client closes it, and until the
// server has ended it.
func (s *Server) receive(ctx, wait context.Context, sess *streamSession, readys, messages *crew.Crew) error {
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
		if e, ok := ev.Event.(*workerv1.WorkerEvent_Ready); ok {
			s.takeReady(ctx, wait, sess, readys, e.Ready)
		} else {
			s.takeMessage(ctx, sess, messages, ev)
		}
	}
}

// takeMessage has the crew work on a message, which leaves sess.taken when it has its
// answer.
func (s *Server) takeMessage(ctx context.Context, sess *streamSession, messages *crew.Crew, ev *workerv1.WorkerEvent) {
	// answer has the crew work on the message, if the token allows it.
	answer := func(scope string, work func(context.Context)) {
		if !sess.requireScope(scope) {
			sess.taken.Leave()
			return
		}
		messages.Do(func() { work(s.begin(ctx)); sess.taken.Leave() })
	}
	switch e := ev.Event.(type) {
	case *workerv1.WorkerEvent_Result:
		answer("codeq:result", func(ctx context.Context) { s.handleResult(ctx, sess, e.Result) })
	case *workerv1.WorkerEvent_ResultBatch:
		answer("codeq:result", func(ctx context.Context) { s.handleResultBatch(ctx, sess, e.ResultBatch) })
	case *workerv1.WorkerEvent_Nack:
		answer("codeq:nack", func(ctx context.Context) { s.handleNack(ctx, sess, e.Nack) })
	case *workerv1.WorkerEvent_Defer:
		answer("codeq:nack", func(ctx context.Context) { s.handleDefer(ctx, sess, e.Defer) })
	case *workerv1.WorkerEvent_Heartbeat:
		answer("codeq:heartbeat", func(ctx context.Context) { s.handleHeartbeat(ctx, sess, e.Heartbeat) })
	case *workerv1.WorkerEvent_Abandon:
		answer("codeq:abandon", func(ctx context.Context) { s.handleAbandon(ctx, sess, e.Abandon) })
	case *workerv1.WorkerEvent_Hello:
		// Re-Hello is a protocol error.
		_ = sess.sendError(errAlreadyAuthenticated)
		sess.taken.Leave()
	default:
		_ = sess.sendError(errUnknownEvent)
		sess.taken.Leave()
	}
}

// takeReady has the crew wait for the tasks of a Ready. One that comes after Drain gets
// no answer.
func (s *Server) takeReady(ctx, wait context.Context, sess *streamSession, readys *crew.Crew, req *workerv1.Ready) {
	defer sess.taken.Leave()
	if !sess.held.Enter() {
		return
	}
	if !sess.requireScope("codeq:claim") || !s.admitReady(sess) {
		sess.held.Leave()
		return
	}
	readys.Do(func() { s.handleReady(ctx, wait, sess, req); sess.held.Leave() })
}

func (s *Server) handleHello(stream workerv1.WorkerStream_StreamServer, call *drain.Call) (*streamSession, error) {
	first, err := handshake.First(stream.Recv, call)
	if err != nil {
		return nil, err
	}
	hello, ok := first.Event.(*workerv1.WorkerEvent_Hello)
	if !ok {
		return nil, status.Errorf(codes.FailedPrecondition, "first event must be Hello")
	}
	who, claims, err := s.identify(stream.Context(), hello.Hello)
	if err != nil {
		return nil, err
	}

	sess := newStreamSession(stream.Context(), stream)
	sess.workerID = who.workerID
	sess.tenantID = who.tenantID
	sess.claims = claims
	sess.grant = commandgrant.FromEventTypes(claims.EventTypes)
	sess.release = func(claimed []*domain.Task) { s.Scheduler.ReleaseClaims(sess.ctx, claimed) }

	if err := sess.send(&workerv1.ServerEvent{
		Event: &workerv1.ServerEvent_HelloAck{
			HelloAck: &workerv1.HelloAck{WorkerId: who.workerID, TenantId: who.tenantID},
		},
	}); err != nil {
		sess.closeWriter()
		return nil, err
	}
	return sess, nil
}

// identify returns the worker that Hello opens the stream for, with the claims
// of its token. Its error is the status that ends the stream.
func (s *Server) identify(ctx context.Context, hello *workerv1.Hello) (holder, *auth.Claims, error) {
	if s.Validator == nil {
		return holder{}, nil, status.Errorf(codes.Internal, "no worker validator configured")
	}
	claims, err := s.authenticate(ctx, hello.GetToken())
	if err != nil {
		return holder{}, nil, tokenRefused(err)
	}
	workerID := strings.TrimSpace(hello.GetWorkerId())
	if workerID == "" {
		workerID = claims.Subject
	}
	// A lease belongs to a worker inside a tenant (ADR 0018 rule 2), so a
	// session acts for a worker that has a name.
	if strings.TrimSpace(workerID) == "" {
		return holder{}, nil, status.Error(codes.Unauthenticated, "a worker token must name its subject, or Hello its worker_id")
	}
	tenantID, err := authclaims.ResolveTenantID(claims)
	if err != nil {
		return holder{}, nil, status.Error(codes.PermissionDenied, "invalid tenant claims")
	}
	return holder{tenantID: tenantID, workerID: workerID}, claims, nil
}

// tokenRefused returns the status of a stream whose token is not accepted.
func tokenRefused(err error) error {
	switch {
	case errors.Is(err, authclaims.ErrStreamNotAllowed):
		metrics.BindingScopeDeniedTotal.WithLabelValues(authclaims.ErrStreamNotAllowed.Error(), streamRoute).Inc()
		return status.Error(codes.PermissionDenied, authclaims.ErrStreamNotAllowed.Error())
	case errors.Is(err, authclaims.ErrTopicControllerNotAllowed):
		return status.Error(codes.PermissionDenied, authclaims.ErrTopicControllerNotAllowed.Error())
	default:
		return authstatus.Stream(err)
	}
}

// admitReady opens one more Ready, unless the stream holds as many as it may.
// The refused one is answered and dropped.
func (s *Server) admitReady(sess *streamSession) bool {
	if err := s.Limits.Ready(sess.openReadys.Load()); err != nil {
		metrics.RateLimitHitsTotal.WithLabelValues(ratelimit.Claim.Scope, "open_ready").Inc()
		_ = sess.sendError(domain.AsError(err))
		return false
	}
	sess.openReadys.Add(1)
	return true
}

// handleReady answers one Ready. It holds the Ready until there is a task or
// wait ends, and answers a claim that failed with an error event, so an open
// stream always gets its reply.
func (s *Server) handleReady(ctx, wait context.Context, sess *streamSession, req *workerv1.Ready) {
	answer := s.answerReady(ctx, wait, sess, req)
	// Before the answer: a worker that has it may send its next Ready at once.
	sess.openReadys.Add(-1)
	if answer != nil {
		_ = sess.send(answer)
	}
}

// answerReady claims for one Ready and returns what the worker is told, or nil
// when nobody waits for an answer any more.
func (s *Server) answerReady(ctx, wait context.Context, sess *streamSession, req *workerv1.Ready) *workerv1.ServerEvent {
	commands, ok := s.resolveCommands(sess, req.Commands)
	if !ok {
		return errorEvent(domain.ErrEventTypeNotAllowed)
	}
	if err := s.Limits.ClaimBatch(int(req.Count)); err != nil {
		return errorEvent(domain.AsError(err))
	}
	// A Ready over the rate of the tenant is held and not refused: a worker built
	// with v0.6 does not repeat one that was refused, and its slot gets no more
	// tasks.
	if s.RateLimits.Wait(wait, ratelimit.Claim, sess.tenantID) != nil {
		return nil
	}
	lease := int(req.LeaseSeconds)
	if lease <= 0 {
		lease = s.DefaultLease
	}
	// count=0 / count=1 → legacy single-task path. count > 1 → batch.
	count := int(req.Count)
	if count <= 1 {
		return s.answerReadyOne(ctx, wait, sess, commands, lease)
	}
	return s.answerReadyBatch(ctx, wait, sess, commands, lease, count)
}

// claimEnded answers a Ready that got no task. A claim that failed is an error
// event. One that ended because the worker closed the stream, or its side of
// it, has nobody waiting for an answer.
func (s *Server) claimEnded(ctx context.Context, sess *streamSession, err error) *workerv1.ServerEvent {
	if err == nil {
		return nil
	}
	refusal := s.refusal(ctx, sess, err) // logs a failure of the server
	if ctx.Err() != nil {
		return nil
	}
	return errorEvent(refusal)
}

// answerReadyOne waits for one task and returns it as a TaskAssignment.
func (s *Server) answerReadyOne(ctx, wait context.Context, sess *streamSession, commands []domain.Command, lease int) *workerv1.ServerEvent {
	task, err := s.Scheduler.AwaitTask(ctx, wait, sess.workerID, commands, lease, sess.tenantID)
	if err != nil || task == nil {
		return s.claimEnded(ctx, sess, err)
	}
	return &workerv1.ServerEvent{
		Event: &workerv1.ServerEvent_Task{Task: &workerv1.TaskAssignment{Task: taskToProto(task)}},
	}
}

// answerReadyBatch claims up to `count` tasks and returns them as one
// TaskBatch. Phase 7 swap: instead of N serial ClaimTask calls (each
// committing its own Pebble batch), we issue a single ClaimManyTasks
// which the Pebble backend services with one pop loop + one batch
// commit.
//
// It waits for the first task, not for the batch to fill: once a claim
// returns something we send TaskBatch immediately, because ClaimMany
// already drained the channels in one shot.
func (s *Server) answerReadyBatch(ctx, wait context.Context, sess *streamSession, commands []domain.Command, lease, count int) *workerv1.ServerEvent {
	got, err := s.Scheduler.AwaitManyTasks(ctx, wait, sess.workerID, commands, lease, count, sess.tenantID)
	if err != nil || len(got) == 0 {
		return s.claimEnded(ctx, sess, err)
	}
	tasks := make([]*workerv1.Task, len(got))
	for i, t := range got {
		tasks[i] = taskToProto(t)
	}
	return &workerv1.ServerEvent{Event: &workerv1.ServerEvent_TaskBatch{
		TaskBatch: &workerv1.TaskBatch{Tasks: tasks},
	}}
}

// handleResultBatch is the batched submit path. All N results go through one
// ResultsService.BatchSubmit, which finishes the tasks of a shard in one
// commit, instead of paying a Send and a commit for each as handleResult does.
// Acks come back as a single ResultAckBatch matching the input order so the
// client can correlate without extra bookkeeping.
func (s *Server) handleResultBatch(ctx context.Context, sess *streamSession, req *workerv1.ResultBatch) {
	if req == nil || len(req.Results) == 0 {
		return
	}
	_ = sess.send(&workerv1.ServerEvent{Event: &workerv1.ServerEvent_ResultAckBatch{
		ResultAckBatch: &workerv1.ResultAckBatch{Acks: s.batchAcks(ctx, sess, req.Results)},
	}})
}

// batchAcks stores the results of one message and returns the ack of each, in
// their order.
func (s *Server) batchAcks(ctx context.Context, sess *streamSession, results []*workerv1.Result) []*workerv1.ResultAck {
	acks := make([]*workerv1.ResultAck, len(results))
	if err := s.batchOverLimit(results); err != nil {
		for i, r := range results {
			acks[i] = s.resultAck(ctx, sess, r.GetTaskId(), err)
		}
		return acks
	}

	// First pass: validate per-result, parse JSON; rejects produce a
	// ResultAck in-place without touching the service. Valid results
	// get batched for one BatchSubmit call.
	items := make([]domain.BatchSubmitItem, 0, len(results))
	itemIdx := make([]int, 0, len(results)) // results index for each item
	for i, r := range results {
		submission, err := submissionOf(sess, r)
		if err != nil {
			acks[i] = s.resultAck(ctx, sess, r.GetTaskId(), err)
			continue
		}
		items = append(items, domain.BatchSubmitItem{TaskID: r.TaskId, SubmitResultRequest: submission})
		itemIdx = append(itemIdx, i)
	}
	if len(items) == 0 {
		return acks
	}
	for k, answer := range s.submitBatch(ctx, items) {
		acks[itemIdx[k]] = s.resultAck(ctx, sess, items[k].TaskID, answer.Err)
	}
	return acks
}

// submitBatch stores items and returns the answer to each. The service answers
// for every item. Without its answers the batch has one: the error, never a
// success nobody confirmed.
func (s *Server) submitBatch(ctx context.Context, items []domain.BatchSubmitItem) []domain.BatchSubmitResponse {
	answers, err := s.Results.BatchSubmit(ctx, items)
	if len(answers) == len(items) {
		return answers
	}
	answers = make([]domain.BatchSubmitResponse, len(items))
	for k := range answers {
		answers[k].Err = errors.Join(err, errMissingAnswers)
	}
	return answers
}

// batchOverLimit refuses a batch with too many results or with too much
// payload. The payloads of a batch count together, as they do in the body of
// an HTTP batch.
func (s *Server) batchOverLimit(results []*workerv1.Result) error {
	if err := s.Limits.ResultBatch(len(results)); err != nil {
		return err
	}
	var size int64
	for _, r := range results {
		size += resultBytes(r)
	}
	return s.Limits.Body(size)
}

// resultBytes is the payload of one result.
func resultBytes(r *workerv1.Result) int64 {
	return int64(len(r.GetResultJson()) + len(r.GetError()))
}

func (s *Server) handleResult(ctx context.Context, sess *streamSession, req *workerv1.Result) {
	err := s.Limits.Body(resultBytes(req))
	var submission domain.SubmitResultRequest
	if err == nil {
		submission, err = submissionOf(sess, req)
	}
	if err == nil {
		_, err = s.Results.Submit(ctx, req.TaskId, submission)
	}
	_ = sess.send(&workerv1.ServerEvent{Event: &workerv1.ServerEvent_ResultAck{
		ResultAck: s.resultAck(ctx, sess, req.TaskId, err),
	}})
}

// resultJSON decodes the result of a worker and leaves its numbers as they were
// written. A float64 would change the last digits of a whole number above 2^53.
var resultJSON = sonic.Config{UseNumber: true}.Froze()

// submissionOf is the request the results service gets for one result: the
// worker and the tenant always come from the session.
func submissionOf(sess *streamSession, req *workerv1.Result) (domain.SubmitResultRequest, error) {
	if req == nil {
		return domain.SubmitResultRequest{}, errNilResult
	}
	out := domain.SubmitResultRequest{
		Status:   domain.TaskStatus(req.Status),
		WorkerID: sess.workerID,
		TenantID: sess.tenantID,
		Error:    req.Error,
	}
	if !out.Status.Finished() {
		return out, errInvalidStatus
	}
	if len(req.ResultJson) > 0 && resultJSON.Unmarshal(req.ResultJson, &out.Result) != nil {
		return out, errInvalidResultJSON
	}
	return out, nil
}

// resultAck answers one result, alone or in a batch: err nil means stored. A
// result is stored exactly when its task is finished, so only a refusal was
// read from the store and waits for the leadership to be confirmed. The
// refusals of a batch share the round, and a stored result is never taken
// back.
func (s *Server) resultAck(ctx context.Context, sess *streamSession, taskID string, err error) *workerv1.ResultAck {
	if err == nil {
		return &workerv1.ResultAck{TaskId: taskID, Ok: true}
	}
	err = s.confirmed(ctx, err)
	e := s.refusal(ctx, sess, err)
	return &workerv1.ResultAck{TaskId: taskID, Code: e.Code, ErrorMessage: e.Error()}
}

// refusal returns what the worker is told about a failed request. Acks carry
// its text with the code in front, for the clients that predate their code
// field.
func (s *Server) refusal(ctx context.Context, sess *streamSession, err error) *domain.Error {
	return apierror.Stream(ctx, s.Logger, err, "route", streamRoute, "tenantId", sess.tenantID)
}

func (s *Server) handleNack(ctx context.Context, sess *streamSession, req *workerv1.Nack) {
	returned, err := s.Scheduler.NackTask(ctx, req.TaskId, sess.workerID, sess.tenantID, nackOf(req))
	if err = s.confirmed(ctx, err); err != nil {
		e := s.refusal(ctx, sess, err)
		_ = sess.send(&workerv1.ServerEvent{Event: &workerv1.ServerEvent_NackAck{
			NackAck: &workerv1.NackAck{TaskId: req.TaskId, Code: e.Code, ErrorMessage: e.Error()},
		}})
		return
	}
	_ = sess.send(&workerv1.ServerEvent{Event: &workerv1.ServerEvent_NackAck{
		NackAck: &workerv1.NackAck{TaskId: req.TaskId, Ok: true, AppliedDelaySeconds: safeint.Int32(returned.DelaySeconds), Dlq: returned.DeadLettered},
	}})
}

func nackOf(req *workerv1.Nack) coretask.Nack {
	return coretask.Nack{
		DelaySeconds: int(req.DelaySeconds),
		Backoff:      req.Backoff,
		NotRetryable: req.Retryable != nil && !*req.Retryable,
		Reason:       req.Reason,
	}
}

func (s *Server) handleHeartbeat(ctx context.Context, sess *streamSession, req *workerv1.Heartbeat) {
	extended, err := s.Scheduler.Heartbeat(ctx, req.TaskId, sess.workerID, sess.tenantID, int(req.ExtendSeconds))
	if err = s.confirmed(ctx, err); err != nil {
		e := s.refusal(ctx, sess, err)
		_ = sess.send(&workerv1.ServerEvent{Event: &workerv1.ServerEvent_HeartbeatAck{
			HeartbeatAck: &workerv1.HeartbeatAck{TaskId: req.TaskId, Code: e.Code, ErrorMessage: e.Error()},
		}})
		return
	}
	_ = sess.send(&workerv1.ServerEvent{Event: &workerv1.ServerEvent_HeartbeatAck{
		HeartbeatAck: &workerv1.HeartbeatAck{TaskId: req.TaskId, Ok: true, CancelRequested: extended.CancelRequested},
	}})
}

func (s *Server) handleAbandon(ctx context.Context, sess *streamSession, req *workerv1.Abandon) {
	_, err := s.Scheduler.Abandon(ctx, req.TaskId, sess.workerID, sess.tenantID)
	if err = s.confirmed(ctx, err); err != nil {
		e := s.refusal(ctx, sess, err)
		_ = sess.send(&workerv1.ServerEvent{Event: &workerv1.ServerEvent_AbandonAck{
			AbandonAck: &workerv1.AbandonAck{TaskId: req.TaskId, Code: e.Code, ErrorMessage: e.Error()},
		}})
		return
	}
	_ = sess.send(&workerv1.ServerEvent{Event: &workerv1.ServerEvent_AbandonAck{
		AbandonAck: &workerv1.AbandonAck{TaskId: req.TaskId, Ok: true},
	}})
}

// authenticate returns the claims a session runs under. Like the worker routes,
// it accepts a token of the worker validator, and one of the producer validator
// that is a worker by what it carries (authclaims.IsWorker).
func (s *Server) authenticate(ctx context.Context, token string) (*auth.Claims, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, errors.New("missing token")
	}

	claims, err := auth.ValidateContext(ctx, s.Validator, token)
	if err == nil {
		if refused := authclaims.RefusedOnStream(claims); refused != nil {
			return nil, refused
		}
		err = validateWorkerClaims(claims)
	}
	if err == nil {
		return claims, nil
	}
	if s.ProducerValidator == nil {
		return nil, err
	}
	return s.workerFromProducer(ctx, token, err)
}

// workerFromProducer decides on a token that the worker validator did not
// accept, for the reason workerErr.
func (s *Server) workerFromProducer(ctx context.Context, token string, workerErr error) (*auth.Claims, error) {
	claims, err := auth.ValidateContext(ctx, s.ProducerValidator, token)
	if err != nil {
		// Unavailability of either validator is Unavailable (ADR 0014).
		return nil, auth.PreferUnavailable(workerErr, err)
	}
	if refused := authclaims.RefusedOnStream(claims); refused != nil {
		return nil, refused
	}
	if authclaims.IsWorker(claims) {
		return claims, nil
	}
	return nil, workerErr
}

func validateWorkerClaims(claims *auth.Claims) error {
	if claims == nil {
		return errors.New("missing claims")
	}
	if commandgrant.None(claims.EventTypes) {
		return errors.New("missing eventTypes")
	}
	if len(claims.Scopes) == 0 {
		return errors.New("missing scope")
	}
	return nil
}

// resolveCommands returns the commands a Ready is for: the ones it requests or,
// when it requests none, the ones the grant of the session lists. It is empty
// when neither names a command, which the scheduler refuses. A wildcard session
// passes ordinary commands through and filters out every reserved cf- command
// it does not name (ADR-0032 §4.8); an explicit session is refused any command
// it does not name.
func (s *Server) resolveCommands(sess *streamSession, requested []string) ([]domain.Command, bool) {
	cmds := make([]domain.Command, 0, len(requested))
	for _, c := range requested {
		if c = strings.TrimSpace(c); c != "" {
			cmds = append(cmds, domain.Command(c))
		}
	}
	if cmds = sess.grant.ForClaim(cmds); len(cmds) == 0 {
		return nil, true
	}
	if sess.grant.Wildcard() {
		out := sess.grant.Filter(cmds)
		return out, len(out) > 0
	}
	if !sess.grant.AllowsAll(cmds) {
		return nil, false
	}
	return cmds, true
}

// send hands ev to the writer. An event that can no longer be sent, now or when
// the writer gets to it, gives back the tasks it assigns.
func (s *streamSession) send(ev *workerv1.ServerEvent) error {
	if errPtr := s.sendErr.Load(); errPtr != nil {
		s.undelivered(ev)
		return *errPtr
	}
	select {
	case s.sendCh <- ev:
		return nil
	case <-s.ctx.Done():
		s.undelivered(ev)
		return s.ctx.Err()
	}
}

// offer hands ev to the writer if it can take it now, and drops it otherwise.
func (s *streamSession) offer(ev *workerv1.ServerEvent) {
	select {
	case s.sendCh <- ev:
	default:
	}
}

// errorEvent reports a failure that belongs to no ack. The code matters: a worker
// takes any but the three that ServerError names in worker.proto for the answer
// to a Ready, and sends another one.
func errorEvent(e *domain.Error) *workerv1.ServerEvent {
	return &workerv1.ServerEvent{Event: &workerv1.ServerEvent_Error{
		Error: &workerv1.ServerError{Code: e.Code, Message: e.Message},
	}}
}

func (s *streamSession) sendError(e *domain.Error) error { return s.send(errorEvent(e)) }

func (s *streamSession) requireScope(scope string) bool {
	if s.claims != nil && s.claims.HasScope(scope) {
		return true
	}
	_ = s.sendError(domain.ErrForbidden.Withf("the token lacks the scope %s", scope))
	return false
}

func taskToProto(t *domain.Task) *workerv1.Task {
	if t == nil {
		return nil
	}
	pt := &workerv1.Task{
		Id:          t.ID,
		Command:     string(t.Command),
		Payload:     []byte(t.Payload),
		Priority:    safeint.Int32(t.Priority),
		Webhook:     t.Webhook,
		MaxAttempts: safeint.Int32(t.MaxAttempts),
		Status:      string(t.Status),
		WorkerId:    t.WorkerID,
		LeaseUntil:  t.LeaseUntil,
		Attempts:    safeint.Int32(t.Attempts),
		TenantId:    t.TenantID,

		Deferrals:    safeint.Int32(t.Deferrals),
		MaxDeferrals: safeint.Int32(t.MaxDeferrals),

		Metadata:    t.Metadata,
		TraceParent: t.TraceParent,
		TraceState:  t.TraceState,

		ConcurrencyKey:   t.ConcurrencyKey,
		ConcurrencyLimit: safeint.Int32(t.ConcurrencyLimit),
	}
	if !t.CreatedAt.IsZero() {
		pt.CreatedAt = timestamppb.New(t.CreatedAt)
	}
	if !t.UpdatedAt.IsZero() {
		pt.UpdatedAt = timestamppb.New(t.UpdatedAt)
	}
	if t.ExpiresAt != nil {
		pt.ExpiresAt = timestamppb.New(*t.ExpiresAt)
	}
	if origin := t.DeadLetter; origin != nil {
		pt.DeadLetter = &workerv1.DeadLetter{
			SourceCommand: string(origin.SourceCommand),
			TaskId:        origin.TaskID,
			Attempts:      safeint.Int32(origin.Attempts),
			Error:         origin.Error,
			FailedAt:      timestamppb.New(origin.FailedAt),
		}
	}
	return pt
}

// streamRoute names this stream in logs and metrics, where the HTTP API has a
// route.
const streamRoute = "grpc_worker_stream"

// Messages of a worker the stream refuses with invalid_request.
var (
	errAlreadyAuthenticated = domain.ErrInvalidRequest.Withf("the stream is already authenticated: Hello is only its first message")
	errUnknownEvent         = domain.ErrInvalidRequest.Withf("unknown event")
	errNilResult            = domain.ErrInvalidRequest.Withf("empty result")
	errInvalidStatus        = domain.ErrInvalidRequest.Withf("invalid 'status' (use COMPLETED, FAILED or CANCELLED)")
	errInvalidResultJSON    = domain.ErrInvalidRequest.Withf("invalid 'result_json' (use one JSON object)")
)

// errMissingAnswers is a results service that did not answer for every item.
var errMissingAnswers = errors.New("the batch submit returned a mismatched result count")
