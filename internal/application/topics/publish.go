package topics

import (
	"context"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/osvaldoandrade/codeq/internal/core/fanout"
	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/internal/observability/tracing"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Messages is the consumer-owned persistence boundary for what is published to
// topics.
type Messages interface {
	// Publish stores a task for every subscription of the topic that accepts m.
	// Its answer says what the message has become also when it fails: some of the
	// tasks can be stored then.
	Publish(ctx context.Context, m fanout.Message) (fanout.Published, error)
}

// WebhookPolicy decides whether the server may call the webhook of a message. It
// returns a typed error for a destination the operator's outbound policy refuses.
// internal/webhookpolicy implements it.
type WebhookPolicy interface {
	Check(rawURL string) error
}

// Publisher publishes messages to topics (ADR 0025).
type Publisher struct {
	messages  Messages
	webhooks  WebhookPolicy
	limits    limits.Limits
	available func() error
	now       func() time.Time
}

// NewPublisher builds the service. available returns an error while some node of
// the cluster may not know what a subscription is. It is asked on every call,
// because the answer changes while a cluster is upgraded.
func NewPublisher(messages Messages, webhooks WebhookPolicy, declared limits.Limits, available func() error, now func() time.Time) *Publisher {
	return &Publisher{messages: messages, webhooks: webhooks, limits: declared, available: available, now: now}
}

// Available returns nil when the service can be used, and otherwise the error
// that every publish returns.
func (p *Publisher) Available() error { return p.available() }

// Publish gives a message to every subscription of its topic that accepts it.
// runAt and delaySeconds say when the workers can have it, as for a new task.
//
// The ID of the message is the one the publisher chose, or a new one when m has
// none. The answer has it also when the message could not be stored, or only for
// some of its recipients: the publisher repeats the message under this ID, and what
// is stored already is not stored again.
func (p *Publisher) Publish(ctx context.Context, m fanout.Message, runAt time.Time, delaySeconds int) (fanout.Published, error) {
	request := ctx
	ctx, span := otel.Tracer("codeq/topics").Start(ctx, "codeq.topic.publish",
		trace.WithAttributes(attribute.String("codeq.topic", m.Topic), attribute.String("codeq.tenant_id", m.TenantID)))
	defer span.End()

	var published fanout.Published
	err := p.prepare(&m, runAt, delaySeconds)
	if err == nil {
		m.TraceParent, m.TraceState = traceOf(ctx, request)
		span.SetAttributes(attribute.String("codeq.message_id", m.ID))
		published, err = p.messages.Publish(ctx, m)
		count(m.Topic, published, err)
		span.SetAttributes(attribute.Int("codeq.tasks", published.Stored))
	}
	if err != nil {
		span.SetStatus(codes.Error, domain.CodeOf(err))
	}
	return published, err
}

// prepare refuses a message that cannot be published to any topic, and completes
// the others.
func (p *Publisher) prepare(m *fanout.Message, runAt time.Time, delaySeconds int) error {
	if err := p.available(); err != nil {
		return err
	}
	if m.Named = m.ID != ""; m.Named && !fanout.ValidID(m.ID) {
		return fanout.ErrInvalidID
	}
	if err := p.checkWebhook(m.Webhook); err != nil {
		return err
	}
	if err := task.CheckRequested(m.MaxDeferrals, m.Metadata); err != nil {
		return err
	}
	if err := domain.ValidateConcurrency(m.ConcurrencyKey, m.ConcurrencyLimit); err != nil {
		return err
	}
	var err error
	if m.VisibleAt, err = p.limits.VisibleAt(delaySeconds, runAt, p.now); err != nil {
		return err
	}
	m.MaxAttempts = max(m.MaxAttempts, 0)
	if !m.Named {
		m.ID = uuid.NewString()
	}
	return nil
}

func (p *Publisher) checkWebhook(webhook string) error {
	if err := task.CheckWebhook(webhook); err != nil || webhook == "" {
		return err
	}
	return p.webhooks.Check(webhook)
}

// count updates the metrics with what became of a message. A repeat of one that was
// stored before is not counted again.
func count(topic string, published fanout.Published, err error) {
	if err == nil && (!published.Repeated || published.Stored > 0) {
		metrics.TopicPublishedTotal.WithLabelValues(metrics.Topic(topic)).Inc()
	}
	if published.Stored > 0 {
		metrics.TopicFanoutTasksTotal.WithLabelValues(metrics.Topic(topic)).Add(float64(published.Stored))
	}
}

// traceOf returns the trace context that the tasks of a message keep: that of the
// request, so what happens to them later shows up below it, or the one of the
// publish when the request came without.
func traceOf(publish, request context.Context) (parent, state string) {
	if parent, state = tracing.TraceContextStrings(request); parent == "" {
		parent, state = tracing.TraceContextStrings(publish)
	}
	return parent, state
}
