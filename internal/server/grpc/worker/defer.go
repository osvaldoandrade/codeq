package worker

import (
	"context"

	"github.com/osvaldoandrade/codeq/internal/safeint"
	"github.com/osvaldoandrade/codeq/pkg/api/workerpb"
)

// handleDefer gives back a task the worker did not run (ADR 0016).
func (s *Server) handleDefer(ctx context.Context, sess *streamSession, req *workerpb.Defer) {
	ack := &workerpb.DeferAck{TaskId: req.TaskId}
	returned, err := s.Scheduler.DeferTask(ctx, req.TaskId, sess.workerID, sess.tenantID, int(req.DelaySeconds), req.Reason)
	if err = s.confirmed(ctx, err); err != nil {
		e := s.refusal(ctx, sess, err)
		ack.Code, ack.ErrorMessage = e.Code, e.Error()
	} else {
		ack.Ok = true
		ack.Deferrals = safeint.Int32(returned.Deferrals())
		ack.AppliedDelaySeconds = safeint.Int32(returned.DelaySeconds)
		ack.Dlq = returned.DeadLettered
	}
	_ = sess.send(&workerpb.ServerEvent{Event: &workerpb.ServerEvent_DeferAck{DeferAck: ack}})
}
