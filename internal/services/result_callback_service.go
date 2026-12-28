package services

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"
	urlpkg "net/url"
	"strconv"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/internal/observability/tracing"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	"github.com/osvaldoandrade/codeq/internal/webhookpolicy"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// ResultCallbackService calls the webhook of a task that has ended.
type ResultCallbackService interface {
	// Send delivers rec in the background. The request carries the trace
	// context task was created in, whoever ended the task: a worker, a batch
	// of results or the server itself.
	Send(ctx context.Context, task domain.Task, rec domain.ResultRecord)
}

type resultCallbackService struct {
	logger      *slog.Logger
	secret      string
	maxAttempts int
	baseDelay   time.Duration
	maxDelay    time.Duration

	limiter ratelimit.Limiter
	bucket  ratelimit.Bucket

	client *http.Client
}

// NewResultCallbackService returns the service of a cluster that does not store its
// callbacks yet (ADR 0026). Without a limit it makes five attempts, and not as many
// as fit into a day: what waits here is lost when the node stops.
func NewResultCallbackService(logger *slog.Logger, secret string, maxAttempts int, baseDelaySeconds int, maxDelaySeconds int, limiter ratelimit.Limiter, bucket ratelimit.Bucket, client *http.Client) ResultCallbackService {
	if maxAttempts <= 0 {
		maxAttempts = 5
	}
	if baseDelaySeconds <= 0 {
		baseDelaySeconds = 2
	}
	if maxDelaySeconds <= 0 {
		maxDelaySeconds = 60
	}
	if client == nil {
		client = http.DefaultClient
	}
	return &resultCallbackService{
		logger:      logger,
		secret:      secret,
		maxAttempts: maxAttempts,
		baseDelay:   time.Duration(baseDelaySeconds) * time.Second,
		maxDelay:    time.Duration(maxDelaySeconds) * time.Second,
		limiter:     limiter,
		bucket:      bucket,
		client:      client,
	}
}

func (s *resultCallbackService) Send(ctx context.Context, task domain.Task, rec domain.ResultRecord) {
	if strings.TrimSpace(task.Webhook) == "" {
		return
	}
	payload := map[string]any{
		"taskId":      task.ID,
		"eventType":   string(task.Command),
		"status":      rec.Status,
		"result":      rec.Result,
		"error":       rec.Error,
		"artifacts":   rec.Artifacts,
		"completedAt": rec.CompletedAt,
	}

	b, _ := sonic.Marshal(payload)
	go s.sendWithRetry(inTraceOf(context.WithoutCancel(ctx), &task), task.Command, task.Webhook, b)
}

// inTraceOf returns ctx in the trace that task was created in. A span of that
// trace that is active already stays the parent of what follows, as the span of
// a submitted result does. A task without a trace context leaves ctx as it is.
func inTraceOf(ctx context.Context, task *domain.Task) context.Context {
	created := tracing.ContextWithRemoteParent(ctx, task.TraceParent, task.TraceState)
	if trace.SpanContextFromContext(created).TraceID() == trace.SpanContextFromContext(ctx).TraceID() {
		return ctx
	}
	return created
}

func (s *resultCallbackService) sendWithRetry(ctx context.Context, cmd domain.Command, url string, body []byte) {
	host := ""
	if u, err := urlpkg.Parse(url); err == nil {
		host = u.Host
	}

	for attempt := 1; attempt <= s.maxAttempts; attempt++ {
		ctxAttempt, span := otel.Tracer("codeq/result_callback").Start(ctx, "codeq.webhook.task_result",
			trace.WithAttributes(
				attribute.String("codeq.command", string(cmd)),
				attribute.String("codeq.webhook.kind", "task_result"),
				attribute.String("codeq.webhook.host", host),
				attribute.Int("codeq.webhook.attempt", attempt),
			),
		)

		if s.limiter != nil && s.bucket.Enabled() {
			for {
				dec, err := s.limiter.Allow(ctxAttempt, "webhook", url, s.bucket)
				if err != nil {
					// Fail open.
					break
				}
				if dec.Allowed {
					break
				}
				metrics.RateLimitHitsTotal.WithLabelValues("webhook", "task_result").Inc()
				// Every callback to this URL waits for the same token, so none
				// looks for it more often than once a second.
				if sleepOrDone(ctxAttempt, max(dec.RetryAfter, time.Second)) != nil {
					span.End()
					return
				}
			}
		}

		req, _ := http.NewRequestWithContext(ctxAttempt, http.MethodPost, url, bytes.NewBuffer(body))
		req.Header.Set("Content-Type", "application/json")
		s.addSignature(req, body)
		tracing.InjectHeaders(ctxAttempt, req.Header)
		resp, err := s.client.Do(req)
		if err == nil && resp != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
			_ = resp.Body.Close()
			metrics.WebhookDeliveriesTotal.WithLabelValues("task_result", metrics.Command(cmd), "success").Inc()
			span.End()
			return
		}
		if resp != nil {
			_ = resp.Body.Close()
			span.SetStatus(codes.Error, resp.Status)
		}
		if err != nil {
			// The text of err holds the URL, and that can hold credentials.
			span.SetStatus(codes.Error, webhookpolicy.Explain(err))
		}
		span.End()
		if webhookpolicy.IsDenied(err) {
			// The outbound policy refuses this destination, and would
			// refuse it again: the callback is dropped, not retried.
			metrics.WebhookDeliveriesTotal.WithLabelValues("task_result", metrics.Command(cmd), "failure").Inc()
			s.logger.Warn("result callback refused by the outbound policy", "host", host, "err", webhookpolicy.Explain(err))
			return
		}
		delay := s.backoffDelay(attempt)
		if sleepOrDone(ctxAttempt, delay) != nil {
			return
		}
	}
	metrics.WebhookDeliveriesTotal.WithLabelValues("task_result", metrics.Command(cmd), "failure").Inc()
	s.logger.Warn("result callback failed", "host", host)
}

func (s *resultCallbackService) backoffDelay(attempt int) time.Duration {
	d := s.baseDelay * time.Duration(1<<uint(attempt-1))
	if d > s.maxDelay {
		d = s.maxDelay
	}
	return d
}

func sleepOrDone(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (s *resultCallbackService) addSignature(req *http.Request, body []byte) {
	if strings.TrimSpace(s.secret) == "" {
		return
	}
	ts := time.Now().UTC().Unix()
	mac := hmac.New(sha256.New, []byte(s.secret))
	_, _ = mac.Write([]byte(strconv.FormatInt(ts, 10)))
	_, _ = mac.Write([]byte("."))
	_, _ = mac.Write(body)
	sig := hex.EncodeToString(mac.Sum(nil))
	req.Header.Set("X-CodeQ-Timestamp", strconv.FormatInt(ts, 10))
	req.Header.Set("X-CodeQ-Signature", sig)
}
