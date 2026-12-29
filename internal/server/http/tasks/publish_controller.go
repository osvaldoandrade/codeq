package tasks

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/osvaldoandrade/codeq/internal/core/fanout"
	"github.com/osvaldoandrade/codeq/internal/leaderforward"
	"github.com/osvaldoandrade/codeq/internal/observability/tracing"
	"github.com/osvaldoandrade/codeq/internal/server/apierror"
	"github.com/osvaldoandrade/codeq/internal/server/middleware"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// topicParam is the name of the topic in the path.
const topicParam = "topicName"

// messagePublisher gives a message to the subscriptions of a topic. Its answer
// names the message also when it fails.
type messagePublisher interface {
	Publish(ctx context.Context, m fanout.Message, runAt time.Time, delaySeconds int) (fanout.Published, error)
}

type publishController struct{ svc messagePublisher }

// NewPublishController serves POST /topics/:topicName/publish: a producer
// publishes one message, which becomes a task for each subscription of the topic
// that accepts it (ADR 0025).
func NewPublishController(svc messagePublisher) *publishController {
	return &publishController{svc}
}

// What a create can say and a publish cannot.
var (
	errPublishCommand  = domain.ErrInvalidRequest.Withf("a publish takes no 'command': the subscriptions of the topic decide which queues get the message")
	errPublishKey      = domain.ErrInvalidRequest.Withf("a publish takes no 'taskId', no 'idempotencyKey' and no 'deduplicationKey': name the message with 'messageId' to repeat it safely")
	errPublishDeadline = domain.ErrInvalidRequest.Withf("a publish takes no 'expiresAt': a message has no deadline")
)

// messageReq is what a publisher says about a message. For the tasks that is what a
// create says, except for their queues, which are those of the subscriptions.
type messageReq struct {
	taskReq
	// MessageID is the ID the publisher chose for the message.
	MessageID string `json:"messageId"`
}

// publishReq is the body of a publish.
type publishReq struct {
	messageReq
	// These fields of a create have no meaning here. A publisher that sends one is
	// told so, or it would rely on something that does not happen.
	Command       string `json:"command"`
	TaskID        string `json:"taskId"`
	Idempotency   string `json:"idempotencyKey"`
	Deduplication string `json:"deduplicationKey"`
	ExpiresAt     string `json:"expiresAt"`
}

// Handle answers 202 with the tasks that the message has become. An error answer
// names the message as well, so the publisher can repeat it under the same ID.
func (h *publishController) Handle(c *gin.Context) {
	topic := c.Param(topicParam)
	// The name of a topic is reserved like a command: one that starts with cf-
	// needs a grant that names it.
	if name := domain.Command(topic); !middleware.ProducerCommandGrant(c).MayCreate(name) {
		middleware.DenyReservedCreate(c, name)
		return
	}
	var req publishReq
	if err := c.ShouldBindJSON(&req); err != nil {
		respondError(c, apierror.Body(err))
		return
	}
	message, runAt, err := req.message()
	if err != nil {
		respondError(c, err)
		return
	}
	message.TenantID, message.Topic = middleware.GetTenantID(c), topic
	ctx := tracing.ContextWithRemoteParent(c.Request.Context(), req.TraceParent, req.TraceState)
	published, err := h.svc.Publish(ctx, message, runAt, req.DelaySecs)
	leaderforward.NameMessage(c, published.MessageID)
	if err != nil {
		leaderforward.WriteError(c, err, leaderforward.MessageField(published.MessageID))
		return
	}
	c.JSON(http.StatusAccepted, published)
}

// message checks what only the HTTP form of a message can get wrong and returns it
// without its topic.
func (r publishReq) message() (m fanout.Message, runAt time.Time, err error) {
	switch {
	case r.Command != "":
		return m, runAt, errPublishCommand
	case r.TaskID != "" || r.Idempotency != "" || r.Deduplication != "":
		return m, runAt, errPublishKey
	case r.ExpiresAt != "":
		return m, runAt, errPublishDeadline
	case r.withoutPayload():
		return m, runAt, errPayloadRequired
	}
	payload, err := canonicalPayload(r.Payload)
	if err != nil {
		return m, runAt, err
	}
	if runAt, err = r.runAt(); err != nil {
		return m, runAt, err
	}
	return fanout.Message{
		ID:           r.MessageID,
		Payload:      payload,
		Priority:     r.Priority,
		Webhook:      r.Webhook,
		Metadata:     r.Metadata,
		MaxAttempts:  r.MaxAttempts,
		MaxDeferrals: r.MaxDeferrals,

		ConcurrencyKey:   r.ConcurrencyKey,
		ConcurrencyLimit: r.ConcurrencyLimit,
	}, runAt, nil
}
