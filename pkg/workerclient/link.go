package workerclient

import (
	"context"
	"fmt"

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
func acknowledged(l *link, event *workerv1.ServerEvent) bool {
	answered := func(of about, a ack) { l.Answered(key{of, a.GetTaskId()}, a) }
	switch e := event.Event.(type) {
	case *workerv1.ServerEvent_ResultAck:
		answered(aboutSettling, e.ResultAck)
	case *workerv1.ServerEvent_ResultAckBatch:
		for _, a := range e.ResultAckBatch.GetAcks() {
			answered(aboutSettling, a)
		}
	case *workerv1.ServerEvent_NackAck:
		answered(aboutSettling, e.NackAck)
	case *workerv1.ServerEvent_DeferAck:
		answered(aboutSettling, e.DeferAck)
	case *workerv1.ServerEvent_HeartbeatAck:
		answered(aboutLease, e.HeartbeatAck)
	case *workerv1.ServerEvent_ProgressAck:
		answered(aboutProgress, e.ProgressAck)
	default:
		return false
	}
	return true
}

// together returns what goes out for the messages, with several results in one of them. The
// server then stores these in one go. alone says that it does not take them so.
func together(messages []*message, alone bool) []*workerv1.WorkerEvent {
	var events []*workerv1.WorkerEvent
	var results []*message
	size := 0
	flush := func() {
		switch len(results) {
		case 0:
			return
		case 1:
			events = append(events, results[0].Body)
		default:
			batch := &workerv1.ResultBatch{Results: make([]*workerv1.Result, len(results))}
			for i, m := range results {
				batch.Results[i], m.InBatch = m.Body.GetResult(), true
			}
			events = append(events, &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_ResultBatch{ResultBatch: batch}})
		}
		results, size = nil, 0
	}
	for _, m := range messages {
		result := m.Body.GetResult()
		if result == nil || alone {
			events = append(events, m.Body)
			continue
		}
		bytes := len(result.ResultJson) + len(result.Error)
		if len(results) == maxInBatch || size+bytes > maxBatchBytes {
			flush()
		}
		results, size = append(results, m), size+bytes
	}
	flush()
	return events
}

// final reports whether the error of opening a stream says that no other try helps.
func final(err error) bool { return refusedForGood(err) && !isSourceError(err) }
