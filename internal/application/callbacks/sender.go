package callbacks

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/internal/observability/tracing"
	"github.com/osvaldoandrade/codeq/internal/webhookpolicy"
)

const (
	// kind is how metrics and spans name the callbacks of tasks.
	kind = "task_result"

	// The headers of a callback. The ID is the same on every attempt to deliver an
	// event.
	eventIDHeader   = "X-CodeQ-Event-Id"
	attemptHeader   = "X-CodeQ-Delivery-Attempt"
	timestampHeader = "X-CodeQ-Timestamp"
	signatureHeader = "X-CodeQ-Signature"

	// maxRedirects is how many redirects an attempt follows.
	maxRedirects = 10
	// maxIgnored is how much of an answer is read, for the sake of the
	// connection. Only the status counts.
	maxIgnored = 64 << 10
)

// The outcomes of an attempt.
const (
	attemptDelivered  = "delivered"
	attemptRejected   = "rejected"
	attemptUnanswered = "unanswered"
	attemptRefused    = "refused"
)

// HTTPSender posts callbacks.
type HTTPSender struct {
	client *http.Client
	secret string
}

// NewHTTPSender returns a sender that uses client, which holds every request and
// every connection to the outbound policy. With a secret it signs the callbacks. Every
// character of the secret counts, and one of nothing but spaces is none.
func NewHTTPSender(client *http.Client, secret string) *HTTPSender {
	own := *client
	own.CheckRedirect = followRedirect
	return &HTTPSender{client: &own, secret: secret}
}

// followRedirect lets a request go where the receiver wants it, if it arrives there
// as it was. After most redirects it would be a GET without a body, whose answer
// says nothing about the event. The header Referer would tell the next server the
// URL of the webhook, which can hold credentials.
func followRedirect(next *http.Request, before []*http.Request) error {
	if next.Method != http.MethodPost || len(before) > maxRedirects {
		return http.ErrUseLastResponse
	}
	next.Header.Del("Referer")
	return nil
}

// Send makes one attempt.
func (s *HTTPSender) Send(ctx context.Context, owed callback.Owed) *callback.Failure {
	ctx = tracing.ContextWithRemoteParent(ctx, owed.TraceParent, owed.TraceState)
	ctx, span := otel.Tracer("codeq/callbacks").Start(ctx, "codeq.webhook."+kind, trace.WithAttributes(
		attribute.String("codeq.command", string(owed.Command)),
		attribute.String("codeq.webhook.kind", kind),
		attribute.String("codeq.webhook.host", hostOf(owed.Webhook)),
		attribute.Int("codeq.webhook.attempt", owed.Attempts+1),
	))
	defer span.End()
	failure := s.post(ctx, owed)
	if failure != nil {
		span.SetStatus(codes.Error, failure.Reason)
	}
	return failure
}

func (s *HTTPSender) post(ctx context.Context, owed callback.Owed) *callback.Failure {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, owed.Webhook, bytes.NewReader(owed.Body))
	if err != nil {
		return &callback.Failure{Reason: "the webhook is not a URL", Final: true}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(eventIDHeader, owed.ID)
	req.Header.Set(attemptHeader, strconv.Itoa(owed.Attempts+1))
	if strings.TrimSpace(s.secret) != "" {
		timestamp, signature := callback.Sign(s.secret, time.Now(), owed.Body)
		req.Header.Set(timestampHeader, timestamp)
		req.Header.Set(signatureHeader, signature)
	}
	tracing.InjectHeaders(ctx, req.Header)
	resp, err := s.client.Do(req)
	if err != nil {
		return &callback.Failure{Reason: webhookpolicy.Explain(err), Final: webhookpolicy.IsDenied(err)}
	}
	_, _ = io.CopyN(io.Discard, resp.Body, maxIgnored)
	_ = resp.Body.Close()
	switch code := resp.StatusCode; {
	case code >= http.StatusOK && code < http.StatusMultipleChoices:
		return nil
	case code >= http.StatusMultipleChoices && code < http.StatusBadRequest:
		return &callback.Failure{Reason: "answered " + strconv.Itoa(code) + ", a redirect that is not followed", Answered: true}
	default:
		return &callback.Failure{Reason: "answered " + strconv.Itoa(code), Answered: true}
	}
}

// hostOf returns the part of a webhook that may be told.
func hostOf(webhook string) string {
	u, err := url.Parse(webhook)
	if err != nil {
		return ""
	}
	return u.Host
}
