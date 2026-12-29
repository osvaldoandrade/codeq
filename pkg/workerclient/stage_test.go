package workerclient

import (
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/osvaldoandrade/codeq/internal/testutil/scripted"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// stage has nodes with a worker stream whose part a test plays.
type stage struct {
	*scripted.Stage[workerv1.WorkerEvent, workerv1.ServerEvent]
	t *testing.T
	// leases has the length of the lease of each task, for the renewals that ask for none.
	leases sync.Map
}

type node struct {
	*scripted.Node[workerv1.WorkerEvent, workerv1.ServerEvent]
	t *testing.T
}

// side is the server's side of one stream. It acknowledges heartbeats by itself, and
// everything else is for the test.
type side struct {
	*scripted.Side[workerv1.WorkerEvent, workerv1.ServerEvent]
	t     *testing.T
	stage *stage

	// readys counts the Readys that results has read.
	readys int

	mu    sync.Mutex
	beats []string // the tasks of the heartbeats
	// most is how long a lease lasts at most from its renewal, when it is not zero.
	most time.Duration
	// deaf says that heartbeats get no answer, and cancelled for which tasks the answer
	// says that somebody has asked to cancel them.
	deaf      bool
	cancelled map[string]bool
	// refused is why the server renews no lease, if there is a reason.
	refused *domain.Error
}

// service is the worker stream of a node.
type service struct {
	workerv1.UnimplementedWorkerStreamServer
	serve func(workerv1.WorkerStream_StreamServer) error
}

func (s service) Stream(stream workerv1.WorkerStream_StreamServer) error { return s.serve(stream) }

func newStage(t *testing.T, count int) *stage {
	t.Helper()
	st := &stage{t: t, Stage: scripted.New(t, count, func(s *grpc.Server, serve func(workerv1.WorkerStream_StreamServer) error) {
		workerv1.RegisterWorkerStreamServer(s, service{serve: serve})
	})}
	st.Opened = func(opened *scripted.Side[workerv1.WorkerEvent, workerv1.ServerEvent]) {
		s := &side{Side: opened, t: t, stage: st, cancelled: map[string]bool{}}
		opened.As, opened.Take = s, s.beat
	}
	return st
}

func (st *stage) node(i int) *node { return &node{Node: st.Node(i), t: st.t} }

// first lets a worker in that knows both nodes of the stage. It returns its stream, the
// node to which it has come, and the other one.
func (st *stage) first() (s *side, at, other *node) {
	st.t.Helper()
	s = st.Next().As.(*side)
	s.welcome()
	if at, other = st.node(1), st.node(2); s.Node != at.Node {
		at, other = other, at
	}
	return s, at, other
}

// client returns a worker of all nodes.
func (st *stage) client(cfg Config) *worker {
	st.t.Helper()
	if cfg.Addr == "" {
		cfg.Addr = st.Addresses()
	}
	cfg.DialOptions = append(cfg.DialOptions, st.Dialer())
	return newWorker(st.t, cfg)
}

// run starts a worker of all nodes, and stops it at the end of the test.
func (st *stage) run(cfg Config, h Handler) *worker {
	st.t.Helper()
	w := st.client(cfg)
	w.start(st.t, h)
	return w
}

// beat acknowledges a heartbeat.
func (s *side) beat(event *workerv1.WorkerEvent) (isOne bool) {
	beat := event.GetHeartbeat()
	if beat == nil {
		return false
	}
	lease := time.Duration(beat.GetExtendSeconds()) * time.Second
	if first, lent := s.stage.leases.Load(beat.GetTaskId()); lent && lease == 0 {
		lease = first.(time.Duration)
	}
	s.mu.Lock()
	s.beats = append(s.beats, beat.GetTaskId())
	if s.most > 0 {
		lease = min(lease, s.most)
	}
	deaf, ack := s.deaf, &workerv1.HeartbeatAck{
		TaskId: beat.GetTaskId(), Ok: true, CancelRequested: s.cancelled[beat.GetTaskId()], LeaseUntil: leaseEnd(time.Now(), lease),
	}
	if s.refused != nil {
		ack.Ok, ack.LeaseUntil, ack.Refusal = false, nil, refusal(s.refused)
	}
	s.mu.Unlock()
	if !deaf {
		s.Send(&workerv1.ServerEvent{Event: &workerv1.ServerEvent_HeartbeatAck{HeartbeatAck: ack}})
	}
	return true
}

// hello returns the first message of the worker.
func (s *side) hello() *workerv1.Hello { return s.First.GetHello() }

// knock returns the next stream that a worker opens, which waits for its HelloAck.
func (n *node) knock() *side {
	n.t.Helper()
	return n.Next().As.(*side)
}

// each lets f have every stream that a worker opens, until the test is over.
func (n *node) each(f func(*side)) {
	n.Each(func(s *scripted.Side[workerv1.WorkerEvent, workerv1.ServerEvent]) { f(s.As.(*side)) })
}

// open returns the next stream that a worker opens, and lets the worker in.
func (n *node) open() *side {
	n.t.Helper()
	s := n.knock()
	s.welcome()
	return s
}

// welcome answers the Hello.
func (s *side) welcome() {
	s.Send(&workerv1.ServerEvent{Event: &workerv1.ServerEvent_HelloAck{HelloAck: &workerv1.HelloAck{
		WorkerId: s.hello().GetWorkerId(), TenantId: "t", MaxMessageBytes: 1 << 20,
	}}})
}

// end ends the stream with a status, in whose details is a refusal if there is a reason.
func (s *side) end(code codes.Code, reason *domain.Error) {
	if reason == nil {
		s.End(code)
		return
	}
	s.End(code, refusal(reason))
}

func refusal(why *domain.Error) *workerv1.Refusal {
	r := &workerv1.Refusal{Code: why.Code, Message: why.Message}
	if why.RetryAfter > 0 {
		r.RetryAfter = durationpb.New(why.RetryAfter)
	}
	return r
}

// ready waits for n Readys and nothing else, and returns the last one.
func (s *side) ready(n int) *workerv1.Ready {
	s.t.Helper()
	var last *workerv1.Ready
	for range n {
		event := s.Next()
		if last = event.GetReady(); last == nil {
			s.t.Fatalf("the worker sent %v, want a Ready", event)
		}
	}
	return last
}

// hand answers a Ready with tasks that have these IDs, and a lease of a minute.
func (s *side) hand(ids ...string) { s.lend(time.Minute, ids...) }

// lend answers a Ready with tasks that have these IDs and this lease.
func (s *side) lend(lease time.Duration, ids ...string) {
	now := time.Now()
	tasks := make([]*workerv1.Task, len(ids))
	for i, id := range ids {
		s.stage.leases.Store(id, lease)
		tasks[i] = &workerv1.Task{
			Id: id, Command: "WORK", Attempts: 1, ClaimedAt: timestamppb.New(now), LeaseUntil: leaseEnd(now, lease),
		}
	}
	if len(tasks) == 1 {
		s.Send(&workerv1.ServerEvent{Event: &workerv1.ServerEvent_Task{Task: &workerv1.TaskAssignment{Task: tasks[0]}}})
		return
	}
	s.Send(&workerv1.ServerEvent{Event: &workerv1.ServerEvent_TaskBatch{TaskBatch: &workerv1.TaskBatch{Tasks: tasks}}})
}

// leaseEnd returns the end of a lease as the server has it, which rounds it up to a second.
func leaseEnd(from time.Time, lease time.Duration) *timestamppb.Timestamp {
	return timestamppb.New(from.Add(lease + time.Second - 1).Truncate(time.Second))
}

// refuse answers a Ready with a refusal.
func (s *side) refuse(why *domain.Error) {
	s.Send(&workerv1.ServerEvent{Event: &workerv1.ServerEvent_ReadyRefused{ReadyRefused: &workerv1.ReadyRefused{Refusal: refusal(why)}}})
}

// answer acknowledges a message, or refuses what it asks for.
func (s *side) answer(event *workerv1.WorkerEvent, why *domain.Error) {
	s.t.Helper()
	ok := why == nil
	var r *workerv1.Refusal
	if !ok {
		r = refusal(why)
	}
	var out workerv1.ServerEvent
	switch e := event.Event.(type) {
	case *workerv1.WorkerEvent_Result:
		out.Event = &workerv1.ServerEvent_ResultAck{ResultAck: &workerv1.ResultAck{TaskId: e.Result.TaskId, Ok: ok, Refusal: r}}
	case *workerv1.WorkerEvent_ResultBatch:
		acks := &workerv1.ResultAckBatch{}
		for _, result := range e.ResultBatch.Results {
			acks.Acks = append(acks.Acks, &workerv1.ResultAck{TaskId: result.TaskId, Ok: ok, Refusal: r})
		}
		out.Event = &workerv1.ServerEvent_ResultAckBatch{ResultAckBatch: acks}
	case *workerv1.WorkerEvent_Nack:
		out.Event = &workerv1.ServerEvent_NackAck{NackAck: &workerv1.NackAck{TaskId: e.Nack.TaskId, Ok: ok, Refusal: r}}
	case *workerv1.WorkerEvent_Defer:
		out.Event = &workerv1.ServerEvent_DeferAck{DeferAck: &workerv1.DeferAck{TaskId: e.Defer.TaskId, Ok: ok, Refusal: r}}
	case *workerv1.WorkerEvent_Progress:
		out.Event = &workerv1.ServerEvent_ProgressAck{ProgressAck: &workerv1.ProgressAck{TaskId: e.Progress.TaskId, Ok: ok, Refusal: r}}
	default:
		s.t.Fatalf("%v has no ack", event)
	}
	s.Send(&out)
}

// subject returns the task that a message is about, and nothing for a Ready.
func subject(event *workerv1.WorkerEvent) (taskID string) {
	switch e := event.Event.(type) {
	case *workerv1.WorkerEvent_Result:
		return e.Result.TaskId
	case *workerv1.WorkerEvent_Nack:
		return e.Nack.TaskId
	case *workerv1.WorkerEvent_Defer:
		return e.Defer.TaskId
	case *workerv1.WorkerEvent_Progress:
		return e.Progress.TaskId
	}
	return ""
}

// told waits for a message about a task and returns it, with the number of Readys that
// came first.
func (s *side) told(taskID string) (event *workerv1.WorkerEvent, readys int) {
	s.t.Helper()
	for {
		event = s.Next()
		switch {
		case event.GetReady() != nil:
			readys++
		case subject(event) == taskID:
			return event, readys
		default:
			s.t.Fatalf("the worker sent %v, want something about %s", event, taskID)
		}
	}
}

// about is told, and acknowledges the message.
func (s *side) about(taskID string) (event *workerv1.WorkerEvent, readys int) {
	s.t.Helper()
	event, readys = s.told(taskID)
	s.answer(event, nil)
	return event, readys
}

// drain tells the worker that the node gives it no more tasks, and for how long it answers
// what the worker sends.
func (s *side) drain(leader string, grace time.Duration) {
	s.Send(&workerv1.ServerEvent{Event: &workerv1.ServerEvent_Drain{Drain: &workerv1.Drain{GraceSeconds: int32(grace / time.Second), LeaderAddr: leader}}})
}

// notLeader tells the worker that the node leads nothing, and ends the stream.
func (s *side) notLeader(leader string) {
	s.Send(&workerv1.ServerEvent{Event: &workerv1.ServerEvent_Error{Error: &workerv1.ServerError{LeaderAddr: leader, Refusal: refusal(domain.ErrNotLeader)}}})
	s.end(codes.Unavailable, domain.ErrNotLeader)
}

// endings waits until the worker has said what became of n tasks, acknowledges that, and
// returns it by the IDs of the tasks: the status of a result, or "nack" or "defer".
func (s *side) endings(n int) map[string]string {
	s.t.Helper()
	ended := map[string]string{}
	for len(ended) < n {
		event := s.Next()
		switch e := event.Event.(type) {
		case *workerv1.WorkerEvent_Ready:
			continue
		case *workerv1.WorkerEvent_Result:
			ended[e.Result.TaskId] = e.Result.Status
		case *workerv1.WorkerEvent_ResultBatch:
			for _, result := range e.ResultBatch.Results {
				ended[result.TaskId] = result.Status
			}
		case *workerv1.WorkerEvent_Nack:
			ended[e.Nack.TaskId] = "nack"
		case *workerv1.WorkerEvent_Defer:
			ended[e.Defer.TaskId] = "defer"
		}
		s.answer(event, nil)
	}
	return ended
}

// onStage runs a test with these nodes in virtual time.
func onStage(t *testing.T, nodes int, test func(*stage)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) { test(newStage(t, nodes)) })
}
