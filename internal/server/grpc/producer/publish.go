package producer

import (
	"context"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/fanout"
	"github.com/osvaldoandrade/codeq/internal/observability/tracing"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	"github.com/osvaldoandrade/codeq/internal/safeint"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// MessagePublisher gives a message to the subscriptions of a topic (ADR 0025). Its
// answer names the message also when it fails.
type MessagePublisher interface {
	Publish(ctx context.Context, m fanout.Message, runAt time.Time, delaySeconds int) (fanout.Published, error)
}

func (s *Server) handlePublish(ctx context.Context, sess *streamSession, req *producerv1.Publish) {
	ack := s.publishAck(s.begin(ctx), sess, req)
	_ = sess.send(&producerv1.ServerEvent{Event: &producerv1.ServerEvent_PublishAck{PublishAck: ack}})
}

// publishAck publishes a message and returns the ack. It names the message also when
// the publish failed: some of its tasks can be stored, and the producer repeats it
// under this ID. What was decided from the store of this node goes out only when the
// node is confirmed as the leader.
func (s *Server) publishAck(ctx context.Context, sess *streamSession, req *producerv1.Publish) *producerv1.PublishAck {
	published, err := s.publish(ctx, sess, req)
	ack := &producerv1.PublishAck{Seq: req.Seq, MessageId: published.MessageID}
	if err = apierror.Confirmed(ctx, err); err != nil {
		ack.Refusal = refusalOf(apierror.Stream(ctx, s.Logger, err, "route", streamRoute, "tenantId", sess.tenantID, "messageId", published.MessageID))
		return ack
	}
	ack.Ok, ack.TaskCount = true, safeint.Int32(len(published.Tasks))
	return ack
}

// publish holds a message to what the stream holds a create to, and publishes it.
func (s *Server) publish(ctx context.Context, sess *streamSession, req *producerv1.Publish) (fanout.Published, error) {
	if refusal := s.RateLimits.Take(ctx, ratelimit.Publish, sess.tenantID); refusal != nil {
		return fanout.Published{}, refusal.Err()
	}
	// The name of a topic is reserved like a command.
	if name := domain.Command(req.Topic); !sess.grant.MayCreate(name) {
		return fanout.Published{}, s.refuseReserved(sess, name)
	}
	if err := s.Limits.Body(int64(len(req.Payload))); err != nil {
		return fanout.Published{}, err
	}
	if req.DelaySeconds < 0 {
		return fanout.Published{}, errInvalidDelay
	}
	runAt, err := startOf(req.RunAt)
	if err != nil {
		return fanout.Published{}, err
	}
	ctx = tracing.ContextWithRemoteParent(ctx, req.TraceParent, req.TraceState)
	return s.Messages.Publish(ctx, fanout.Message{
		ID:           req.MessageId,
		TenantID:     sess.tenantID,
		Topic:        req.Topic,
		Payload:      storedPayload(req.Payload),
		Priority:     int(req.Priority),
		Webhook:      req.Webhook,
		Metadata:     req.Metadata,
		MaxAttempts:  int(req.MaxAttempts),
		MaxDeferrals: int(req.MaxDeferrals),

		ConcurrencyKey:   req.ConcurrencyKey,
		ConcurrencyLimit: int(req.ConcurrencyLimit),
	}, runAt, int(req.DelaySeconds))
}
