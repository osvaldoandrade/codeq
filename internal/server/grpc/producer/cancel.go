package producer

import (
	"context"
	"errors"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// This file is about the cancel of a task (ADR 0019). A stream asks what the route
// POST /v1/codeq/tasks/{id}/cancel asks, and in the same order, so that the same
// cancel gets the same answer on both.

// Trail records what administrators do.
type Trail interface {
	Open(subject audit.Subject) *audit.Entry
	Finish(ctx context.Context, entry *audit.Entry, answer audit.Answer)
}

func (s *Server) handleCancel(ctx context.Context, sess *streamSession, req *producerv1.CancelTask) {
	ctx = s.begin(ctx)
	_ = sess.send(&producerv1.ServerEvent{Event: &producerv1.ServerEvent_CancelAck{CancelAck: s.processCancel(ctx, sess, req)}})
}

// processCancel cancels a task and returns the ack. A cancel by a token that may
// cancel any task is in the audit trail, and a producer who withdraws a task of its
// own is not.
func (s *Server) processCancel(ctx context.Context, sess *streamSession, req *producerv1.CancelTask) *producerv1.CancelAck {
	if !sess.cancelsAny || s.Audit == nil {
		ack, _ := s.cancelAck(ctx, sess, req)
		return ack
	}
	entry := s.Audit.Open(audit.Subject{TenantID: sess.tenantID, Actor: sess.subject, Action: audit.TaskCancel, Target: req.TaskId})
	ack, answer := s.cancelAck(audit.NewContext(ctx, entry), sess, req)
	s.Audit.Finish(ctx, entry, answer)
	return ack
}

// cancelAck cancels a task and returns the ack, and what the audit trail makes of
// it. A cancel of a task that is cancelled already stores nothing, and neither does a
// refusal, so the node says either only when it is confirmed as the leader.
func (s *Server) cancelAck(ctx context.Context, sess *streamSession, req *producerv1.CancelTask) (*producerv1.CancelAck, audit.Answer) {
	ack := &producerv1.CancelAck{Seq: req.Seq, TaskId: req.TaskId}
	task, err := s.cancel(ctx, sess, req)
	if err = apierror.Confirmed(ctx, err); err != nil {
		why := apierror.Stream(ctx, s.Logger, err, "route", streamRoute, "tenantId", sess.tenantID)
		ack.Refusal = refusalOf(why)
		// Nobody reads the answer of a stream that ended while the cancel ran.
		return ack, audit.Answer{Code: why.Code, Cut: errors.Is(err, context.Canceled) && ctx.Err() != nil}
	}
	ack.Ok, ack.Status = true, string(task.Status)
	if task.CancelRequestedAt != nil {
		ack.CancelRequestedAt = timestamppb.New(*task.CancelRequestedAt)
	}
	return ack, audit.Answer{}
}

func (s *Server) cancel(ctx context.Context, sess *streamSession, req *producerv1.CancelTask) (*domain.Task, error) {
	if err := s.Scheduler.CancellationAvailable(); err != nil {
		return nil, err
	}
	if refusal := s.RateLimits.Take(ctx, ratelimit.CancelTask, sess.tenantID); refusal != nil {
		return nil, refusal.Err()
	}
	task, err := s.Scheduler.TaskToCancel(ctx, req.TaskId)
	if err != nil {
		return nil, err
	}
	if task.TenantID != sess.tenantID {
		return nil, domain.ErrTaskNotFound
	}
	if !sess.cancelsAny && !sess.grant.MayCreate(task.Command) {
		s.logReserved(sess, "reserved command cancel refused", "codeq_reserved_command_cancel_denied", task.Command)
		return nil, domain.ErrEventTypeNotAllowed
	}
	return s.Scheduler.CancelTask(ctx, coretask.Cancel{TaskID: task.ID, TenantID: task.TenantID, Command: task.Command, Reason: req.Reason})
}
