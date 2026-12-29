package workerclient

import (
	"context"
	"fmt"
	"time"

	"google.golang.org/grpc"

	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/internal/remote"
)

// The worker stream has these messages. Every answer but that to a Ready is an ack.
type (
	stream   = remote.Stream[workerv1.WorkerEvent, workerv1.ServerEvent, key, ack]
	link     = remote.Link[workerv1.WorkerEvent, workerv1.ServerEvent, key, ack]
	message  = remote.Message[workerv1.WorkerEvent, workerv1.ServerEvent, key, ack]
	protocol = remote.Protocol[workerv1.WorkerEvent, workerv1.ServerEvent, key, ack]
)

// key says what an answer is about: a task, and which of the messages about it.
type key struct {
	of     about
	taskID string
}

type about int

const (
	aboutSettling about = iota
	aboutLease
	aboutProgress
)

// ack is what every ack of the worker stream has.
type ack interface {
	GetTaskId() string
	GetOk() bool
	GetRefusal() *workerv1.Refusal
}

const (
	// maxInBatch and maxBatchBytes bound the results that go out in one message. Both are
	// under the limits that a server has unless its operator lowers them.
	maxInBatch    = 64
	maxBatchBytes = 128 << 10
)

func openStream(ctx context.Context, conn *grpc.ClientConn) (grpc.BidiStreamingClient[workerv1.WorkerEvent, workerv1.ServerEvent], error) {
	return workerv1.NewWorkerStreamClient(conn).Stream(ctx)
}

func greeting(first *workerv1.ServerEvent) (most int64, err error) {
	switch e := first.Event.(type) {
	case *workerv1.ServerEvent_HelloAck:
		return e.HelloAck.MaxMessageBytes, nil
	case *workerv1.ServerEvent_Error:
		return 0, &remote.Elsewhere{Leader: e.Error.LeaderAddr, Err: remote.WhyNot(false, e.Error.Refusal)}
	default:
		return 0, &remote.Failure{Err: fmt.Errorf("the answer to the Hello is a %T", first.Event)}
	}
}

// acknowledged hands the acks in an event to the messages that they answer. It reports
// false when the event is about something else.
func (t *overStream) acknowledged(l *link, event *workerv1.ServerEvent) bool {
	var of about
	var one ack
	switch e := event.Event.(type) {
	case *workerv1.ServerEvent_ResultAckBatch:
		t.Lock()
		defer t.Unlock()
		now := time.Now()
		for _, a := range e.ResultAckBatch.GetAcks() {
			l.Heard(now, key{aboutSettling, a.GetTaskId()}, a)
		}
		return true
	case *workerv1.ServerEvent_ResultAck:
		of, one = aboutSettling, e.ResultAck
	case *workerv1.ServerEvent_NackAck:
		of, one = aboutSettling, e.NackAck
	case *workerv1.ServerEvent_DeferAck:
		of, one = aboutSettling, e.DeferAck
	case *workerv1.ServerEvent_HeartbeatAck:
		of, one = aboutLease, e.HeartbeatAck
	case *workerv1.ServerEvent_ProgressAck:
		of, one = aboutProgress, e.ProgressAck
	default:
		return false
	}
	l.Answered(key{of, one.GetTaskId()}, one)
	return true
}

// together returns what goes out for the messages, after events, with several results in
// one of them. The server then stores these in one go. alone says that it does not take
// them so.
func together(messages []*message, alone bool, events []*workerv1.WorkerEvent) []*workerv1.WorkerEvent {
	results := 0
	for _, m := range messages {
		if m.Body.GetResult() == nil || alone {
			events = append(events, m.Body)
			continue
		}
		results++
	}
	for at := 0; results > 0; {
		// The next message has the results from at on, as many as it takes.
		n, size, end := 0, 0, at
		for ; end < len(messages) && n < maxInBatch; end++ {
			result := messages[end].Body.GetResult()
			if result == nil {
				continue
			}
			bytes := len(result.ResultJson) + len(result.Error)
			if n > 0 && size+bytes > maxBatchBytes {
				break
			}
			n, size = n+1, size+bytes
		}
		events = append(events, joined(messages[at:end], n))
		at, results = end, results-n
	}
	return events
}

// several is a message with several results, in one piece.
type several struct {
	event workerv1.WorkerEvent
	is    workerv1.WorkerEvent_ResultBatch
	batch workerv1.ResultBatch
}

// joined returns what goes out for the n results among these messages: the one itself, or
// a message with all of them.
func joined(messages []*message, n int) *workerv1.WorkerEvent {
	if n == 1 {
		for _, m := range messages {
			if m.Body.GetResult() != nil {
				return m.Body
			}
		}
	}
	out := &several{}
	out.batch.Results = make([]*workerv1.Result, 0, n)
	for _, m := range messages {
		if result := m.Body.GetResult(); result != nil {
			out.batch.Results, m.InBatch = append(out.batch.Results, result), true
		}
	}
	out.is.ResultBatch, out.event.Event = &out.batch, &out.is
	return &out.event
}

// final reports whether the error of opening a stream says that no other try helps.
func final(err error) bool { return refusedForGood(err) && !isSourceError(err) }
