package producerclient

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/timestamppb"

	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/internal/remote"
)

// The producer stream has these messages. The key of one is its number, and that of a
// batch is the number of its first create.
type (
	stream   = remote.Stream[producerv1.ProducerEvent, producerv1.ServerEvent, uint64, *producerv1.ServerEvent]
	link     = remote.Link[producerv1.ProducerEvent, producerv1.ServerEvent, uint64, *producerv1.ServerEvent]
	message  = remote.Message[producerv1.ProducerEvent, producerv1.ServerEvent, uint64, *producerv1.ServerEvent]
	protocol = remote.Protocol[producerv1.ProducerEvent, producerv1.ServerEvent, uint64, *producerv1.ServerEvent]
)

// silence is how long a node may take to accept the stream, and how long it may owe
// answers without giving any.
const silence = 15 * time.Second

// overStream is the transport of a client with a stream.
type overStream struct {
	*stream
	addresses *remote.Addresses
	log       *slog.Logger
	// numbered counts the creates, the cancels and the messages.
	numbered atomic.Uint64
}

// opener opens the producer stream of a node.
type opener = func(context.Context, *grpc.ClientConn) (grpc.BidiStreamingClient[producerv1.ProducerEvent, producerv1.ServerEvent], error)

func openStream(ctx context.Context, conn *grpc.ClientConn) (grpc.BidiStreamingClient[producerv1.ProducerEvent, producerv1.ServerEvent], error) {
	return producerv1.NewProducerStreamClient(conn).Stream(ctx)
}

func newOverStream(life context.Context, server *remote.Remote, open opener) *overStream {
	t := &overStream{addresses: server.Streams, log: server.Logger}
	t.stream = remote.NewStream(life, server, silence, protocol{
		Kind: "producer", Greeting: greeting, Event: t.event, Open: open,
		Hello: func(token string) *producerv1.ProducerEvent {
			return &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Hello{Hello: &producerv1.Hello{Token: token}}}
		},
		// A call ends with a refusal over a stream as it does over HTTP.
		Final: func(err error) bool {
			verdict, _ := remote.Judge(err)
			return verdict == remote.Refused
		},
		Failed: func(err error) { t.log.Debug("producerclient: no node takes the stream", "err", err) },
	})
	return t
}

func greeting(first *producerv1.ServerEvent) (most int64, err error) {
	switch e := first.Event.(type) {
	case *producerv1.ServerEvent_HelloAck:
		return e.HelloAck.MaxMessageBytes, nil
	case *producerv1.ServerEvent_Error:
		return 0, &remote.Elsewhere{Leader: e.Error.LeaderAddr, Err: remote.WhyNot(false, e.Error.Refusal)}
	default:
		return 0, &remote.Failure{Err: fmt.Errorf("the answer to the Hello is a %T", first.Event)}
	}
}

// event does what the server says on a link.
func (t *overStream) event(l *link, event *producerv1.ServerEvent) {
	switch e := event.Event.(type) {
	case *producerv1.ServerEvent_CreateAck:
		l.Answered(e.CreateAck.GetSeq(), event)
	case *producerv1.ServerEvent_CreateAckBatch:
		if acks := e.CreateAckBatch.GetAcks(); len(acks) > 0 {
			l.Answered(acks[0].GetSeq(), event)
		}
	case *producerv1.ServerEvent_CancelAck:
		l.Answered(e.CancelAck.GetSeq(), event)
	case *producerv1.ServerEvent_PublishAck:
		l.Answered(e.PublishAck.GetSeq(), event)
	case *producerv1.ServerEvent_Drain:
		t.MoveOn(l, e.Drain.GetLeaderAddr(), false)
	case *producerv1.ServerEvent_Error:
		t.failed(l, e.Error)
	default:
		// A later release can have events that this one does not know.
		t.log.Debug("producerclient: an unknown event of the server", "addr", l.Node)
	}
}

// failed takes note of a failure that is not the answer to a message.
func (t *overStream) failed(l *link, e *producerv1.ServerError) {
	err := remote.WhyNot(false, e.GetRefusal())
	if errors.Is(err, domain.ErrNotLeader) {
		t.MoveOn(l, e.GetLeaderAddr(), true)
		return
	}
	t.log.Warn("producerclient: the server reports a failure", "addr", l.Node, "err", err)
}

// moveOn leaves the node of a message for the next one, if there is another: it does not
// lead the shard of a task.
func (t *overStream) moveOn(m *message) {
	if t.addresses.Len() > 1 {
		t.MoveOn(m.On, "", false)
	}
}

func (t *overStream) nodes() *remote.Addresses { return t.addresses }

// closes says yes: a call at the stream ends with the life of the client.
func (t *overStream) closes() bool { return true }

// one and several are a try of a create on the stream, and one of more than that, each in
// one piece of memory.
type (
	one struct {
		message message
		event   producerv1.ProducerEvent
		is      producerv1.ProducerEvent_Create
		task    producerv1.CreateTask
	}
	several struct {
		message message
		event   producerv1.ProducerEvent
		is      producerv1.ProducerEvent_CreateBatch
		batch   producerv1.CreateTaskBatch
	}
)

func (t *overStream) create(ctx context.Context, creates []*create) error {
	var m *message
	if len(creates) == 1 {
		s := &one{}
		creates[0].task(&s.task)
		s.task.Seq = t.numbered.Add(1)
		s.is.Create, s.event.Event = &s.task, &s.is
		m, s.message.Key, s.message.Body = &s.message, s.task.Seq, &s.event
	} else {
		s, all := &several{}, make([]producerv1.CreateTask, len(creates))
		s.batch.Tasks = make([]*producerv1.CreateTask, len(creates))
		for i, r := range creates {
			s.batch.Tasks[i] = r.task(&all[i])
			all[i].Seq = t.numbered.Add(1)
		}
		s.is.CreateBatch, s.event.Event = &s.batch, &s.is
		m, s.message.Key, s.message.Body = &s.message, all[0].Seq, &s.event
	}
	// A create that has come this far has texts that are UTF-8: check has seen them.
	m.Again, m.Sound = true, true
	event, err := t.Call(ctx, m)
	for _, r := range creates {
		r.unclear = r.unclear || m.Unclear
	}
	if err != nil {
		return err
	}
	if err := note(creates, event, m.On.Node); err != nil {
		return err
	}
	if notHere(creates) {
		t.moveOn(m)
	}
	return nil
}

// note notes in each create what a node has answered to it, with one ack or with as many
// as there are creates.
func note(creates []*create, event *producerv1.ServerEvent, node string) error {
	one, acks := event.GetCreateAck(), event.GetCreateAckBatch().GetAcks()
	answers := len(acks)
	if one != nil {
		answers = 1
	}
	if answers != len(creates) {
		return wrongAnswer("%s has answered %d of %d creates", node, answers, len(creates))
	}
	if one != nil {
		creates[0].answered(one.GetTaskId(), remote.WhyNot(one.GetOk(), one.GetRefusal()))
		return nil
	}
	for i, ack := range acks {
		creates[i].answered(ack.GetTaskId(), remote.WhyNot(ack.GetOk(), ack.GetRefusal()))
	}
	return nil
}

func (t *overStream) cancel(ctx context.Context, taskID, reason string) (domain.TaskStatus, error) {
	ack, err := untilAnswered(ctx, t, (*producerv1.ServerEvent).GetCancelAck, func(seq uint64) *producerv1.ProducerEvent {
		return &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Cancel{Cancel: &producerv1.CancelTask{Seq: seq, TaskId: taskID, Reason: reason}}}
	})
	return domain.TaskStatus(ack.GetStatus()), err
}

func (t *overStream) publish(ctx context.Context, m *PublishRequest) (tasks int, err error) {
	ack, err := untilAnswered(ctx, t, (*producerv1.ServerEvent).GetPublishAck, func(seq uint64) *producerv1.ProducerEvent {
		return &producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Publish{Publish: messageOf(seq, m)}}
	})
	return int(ack.GetTaskCount()), err
}

// ack is what the answers to a cancel and to a publish have in common.
type ack interface {
	GetOk() bool
	GetRefusal() *producerv1.Refusal
}

// untilAnswered sends a message until the server has answered it for good, each time under
// another number, and returns the ack. of takes it out of its event.
func untilAnswered[A ack](ctx context.Context, t *overStream, of func(*producerv1.ServerEvent) A, body func(seq uint64) *producerv1.ProducerEvent) (A, error) {
	past, unclear := remote.NewTries(t.addresses), false
	for {
		seq := t.numbered.Add(1)
		m := &message{Key: seq, Again: true, Body: body(seq)}
		event, err := t.Call(ctx, m)
		answer := of(event)
		if err == nil {
			err = remote.WhyNot(answer.GetOk(), answer.GetRefusal())
		}
		if err == nil {
			return answer, nil
		}
		unclear = unclear || m.Unclear || remote.MayBeApplied(err)
		if errors.Is(err, domain.ErrLeaderUnavailable) {
			t.moveOn(m)
		}
		if err := past.Next(ctx, err); err != nil {
			var none A
			return none, remote.Marked(err, unclear)
		}
	}
}

func (t *overStream) close() { t.Close() }

// task makes t the task of a create on the stream, and returns it.
func (r *create) task(t *producerv1.CreateTask) *producerv1.CreateTask {
	t.Command = r.Command
	t.Payload = r.Payload
	t.Priority = wireInt32(r.Priority)
	t.Webhook = r.Webhook
	t.MaxAttempts = wireInt32(r.MaxAttempts)
	t.MaxDeferrals = wireInt32(r.MaxDeferrals)
	t.RunAt = timeOf(r.RunAt)
	t.DelaySeconds = wireInt32(r.DelaySeconds)
	t.ExpiresAt = timeOf(r.ExpiresAt)
	t.TaskId = r.TaskID
	t.IdempotencyKey = r.IdempotencyKey
	t.DeduplicationKey = r.DeduplicationKey
	t.ConcurrencyKey = r.ConcurrencyKey
	t.ConcurrencyLimit = wireInt32(r.ConcurrencyLimit)
	t.Metadata = r.Metadata
	t.TraceParent = r.TraceParent
	t.TraceState = r.TraceState
	return t
}

func messageOf(seq uint64, m *PublishRequest) *producerv1.Publish {
	return &producerv1.Publish{
		Seq:              seq,
		Topic:            m.Topic,
		Payload:          m.Payload,
		MessageId:        m.MessageID,
		Metadata:         m.Metadata,
		Priority:         wireInt32(m.Priority),
		Webhook:          m.Webhook,
		MaxAttempts:      wireInt32(m.MaxAttempts),
		MaxDeferrals:     wireInt32(m.MaxDeferrals),
		RunAt:            timeOf(m.RunAt),
		DelaySeconds:     wireInt32(m.DelaySeconds),
		ConcurrencyKey:   m.ConcurrencyKey,
		ConcurrencyLimit: wireInt32(m.ConcurrencyLimit),
		TraceParent:      m.TraceParent,
		TraceState:       m.TraceState,
	}
}

func timeOf(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}
