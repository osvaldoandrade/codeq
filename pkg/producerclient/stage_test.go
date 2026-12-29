package producerclient

import (
	"context"
	"iter"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/osvaldoandrade/codeq/internal/testutil/scripted"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// These are the tools for the tests with nodes whose part the test plays.

type nodes = scripted.Stage[producerv1.ProducerEvent, producerv1.ServerEvent]

// stage is a client and its nodes.
type stage struct {
	*Client
	*nodes
	t *testing.T
}

type service struct {
	producerv1.UnimplementedProducerStreamServer
	serve func(producerv1.ProducerStream_StreamServer) error
}

func (s service) Stream(stream producerv1.ProducerStream_StreamServer) error { return s.serve(stream) }

// onStage runs a test with a client in virtual time. known is how many of the nodes the
// client is told about.
func onStage(t *testing.T, count, known int, test func(*stage)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		st := &stage{t: t, nodes: scripted.New(t, count, func(s *grpc.Server, serve func(producerv1.ProducerStream_StreamServer) error) {
			producerv1.RegisterProducerStreamServer(s, service{serve: serve})
		})}
		cfg := Config{Token: "secret", Insecure: true, DialOptions: []grpc.DialOption{st.Dialer()}}
		for i := range known {
			cfg.Addr += st.Node(i+1).Address + ","
		}
		c, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		st.Client = c
		test(st)
		if err := c.Close(); err != nil {
			t.Error(err)
		}
	})
}

// side is the server's side of one stream.
type side struct {
	*scripted.Side[producerv1.ProducerEvent, producerv1.ServerEvent]
}

// open returns the next stream that the client opens to any node, and lets the client in.
func (st *stage) open() side {
	st.t.Helper()
	return welcomed(st.Next())
}

// openAt does the same for the node with this number.
func (st *stage) openAt(i int) side {
	st.t.Helper()
	return welcomed(st.Node(i).Next())
}

// elsewhere does the same after the client has got a refusal on s, for which it goes to
// another node at once. A node that is only silent is left as well, but later.
func (st *stage) elsewhere(s side) side {
	st.t.Helper()
	began := time.Now()
	next := st.open()
	if took := time.Since(began); next.Node == s.Node || took > 100*time.Millisecond {
		st.t.Errorf("after %v the client has gone from %s to %s", took, s.Node.Address, next.Node.Address)
	}
	return next
}

// streams returns the streams that the client opens until its test is over.
func (st *stage) streams() iter.Seq[side] {
	return func(yield func(side) bool) {
		for {
			select {
			case s := <-st.Node(1).Came:
				if !yield(welcomed(s)) {
					return
				}
			case <-st.t.Context().Done():
				return
			}
		}
	}
}

func welcomed(s *scripted.Side[producerv1.ProducerEvent, producerv1.ServerEvent]) side {
	s.Send(&producerv1.ServerEvent{Event: &producerv1.ServerEvent_HelloAck{HelloAck: &producerv1.HelloAck{MaxMessageBytes: 4 << 20}}})
	return side{s}
}

// create returns the next message, which has to be a create.
func (s side) create() *producerv1.CreateTask {
	s.Node.T().Helper()
	event := s.Next()
	if event.GetCreate() == nil {
		s.Node.T().Fatalf("the client sent %v, want a create", event)
	}
	return event.GetCreate()
}

// batch returns the creates in the next message, which has to have several.
func (s side) batch() []*producerv1.CreateTask {
	s.Node.T().Helper()
	event := s.Next()
	if event.GetCreateBatch() == nil {
		s.Node.T().Fatalf("the client sent %v, want a batch", event)
	}
	return event.GetCreateBatch().GetTasks()
}

// answer returns the ack of a create: its task has the ID of the request, or "t-" and the
// key. A refusal has no task.
func answer(task *producerv1.CreateTask, why *domain.Error) *producerv1.CreateAck {
	switch {
	case why != nil:
		return &producerv1.CreateAck{Seq: task.GetSeq(), Refusal: refusalWith(why)}
	case task.GetTaskId() != "":
		return &producerv1.CreateAck{Seq: task.GetSeq(), Ok: true, TaskId: task.GetTaskId()}
	default:
		return &producerv1.CreateAck{Seq: task.GetSeq(), Ok: true, TaskId: "t-" + task.GetIdempotencyKey() + task.GetDeduplicationKey()}
	}
}

// answer acknowledges a create.
func (s side) answer(task *producerv1.CreateTask, why *domain.Error) {
	s.Send(&producerv1.ServerEvent{Event: &producerv1.ServerEvent_CreateAck{CreateAck: answer(task, why)}})
}

// answerAll acknowledges a batch. why has the refusals, by the positions of the creates.
func (s side) answerAll(tasks []*producerv1.CreateTask, why map[int]*domain.Error) {
	acks := make([]*producerv1.CreateAck, len(tasks))
	for i, task := range tasks {
		acks[i] = answer(task, why[i])
	}
	s.Send(&producerv1.ServerEvent{Event: &producerv1.ServerEvent_CreateAckBatch{CreateAckBatch: &producerv1.CreateAckBatch{Acks: acks}}})
}

// message returns the next message of the client, which has to be a publish.
func (s side) message() *producerv1.Publish {
	s.Node.T().Helper()
	event := s.Next()
	if event.GetPublish() == nil {
		s.Node.T().Fatalf("the client sent %v, want a publish", event)
	}
	return event.GetPublish()
}

// stored says that a message has become so many tasks, or why not. A refusal names the
// message as well.
func (s side) stored(m *producerv1.Publish, tasks int32, why *domain.Error) {
	ack := &producerv1.PublishAck{Seq: m.GetSeq(), MessageId: m.GetMessageId(), Ok: why == nil, TaskCount: tasks}
	if why != nil {
		ack.Refusal = refusalWith(why)
	}
	s.Send(&producerv1.ServerEvent{Event: &producerv1.ServerEvent_PublishAck{PublishAck: ack}})
}

// refuse answers a create or a publish.
func (s side) refuse(event *producerv1.ProducerEvent, why *domain.Error) {
	if m := event.GetPublish(); m != nil {
		s.stored(m, 0, why)
		return
	}
	s.answer(event.GetCreate(), why)
}

func refusalWith(why *domain.Error) *producerv1.Refusal {
	r := &producerv1.Refusal{Code: why.Code, Message: why.Message}
	if wait, passes := domain.RetryAfter(why); passes {
		r.RetryAfter = durationpb.New(wait)
	}
	return r
}

// notLeader sends the client away, as a node does that leads no shard.
func (s side) notLeader(leader string) {
	s.Send(&producerv1.ServerEvent{Event: &producerv1.ServerEvent_Error{Error: &producerv1.ServerError{LeaderAddr: leader, Refusal: refusalWith(domain.ErrNotLeader)}}})
	s.End(codes.Unavailable, refusalWith(domain.ErrNotLeader))
}

// produced is what a Produce in a goroutine of its own returns.
type produced struct {
	id   string
	err  error
	over chan struct{}
}

// produce calls Produce, and returns once the call has got as far as it can.
func (st *stage) produce(ctx context.Context, req CreateRequest) *produced {
	p := &produced{over: make(chan struct{})}
	req.Command = "WORK"
	go func() {
		defer close(p.over)
		p.id, p.err = st.Produce(ctx, req)
	}()
	synctest.Wait()
	return p
}

// wait returns what the call has returned.
func (p *produced) wait(t *testing.T) (id string, err error) {
	t.Helper()
	select {
	case <-p.over:
		return p.id, p.err
	case <-time.After(scripted.Within):
		t.Fatal("Produce does not return")
		return "", nil
	}
}
