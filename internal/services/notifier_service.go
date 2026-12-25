package services

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"
	"net/url"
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
	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/internal/webhookpolicy"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// NotifierService tells subscribed workers that a queue has work. A
// subscription belongs to a tenant (ADR 0018): a task that became ready
// notifies only the subscriptions of its own tenant.
type NotifierService interface {
	// NotifyQueueReady notifies the subscriptions of tenantID for cmd.
	NotifyQueueReady(ctx context.Context, cmd domain.Command, tenantID string)
}

type notifierService struct {
	repo      repository.SubscriptionRepository
	logger    *slog.Logger
	secret    string
	minNotify int

	limiter ratelimit.Limiter
	bucket  ratelimit.Bucket

	client *http.Client

	isPaused func(cmd domain.Command, tenantID string) bool
}

// NotifierOption sets an optional collaborator of the notifier.
type NotifierOption func(*notifierService)

// WithPausedQueues keeps the notifier quiet about the queues that isPaused
// names. A worker that is called finds nothing there; the resume tells the
// subscriptions what has gathered meanwhile.
func WithPausedQueues(isPaused func(cmd domain.Command, tenantID string) bool) NotifierOption {
	return func(n *notifierService) { n.isPaused = isPaused }
}

// NewNotifierService builds the notifier over the subscription repository.
func NewNotifierService(repo repository.SubscriptionRepository, logger *slog.Logger, secret string, minNotify int, limiter ratelimit.Limiter, bucket ratelimit.Bucket, client *http.Client, opts ...NotifierOption) NotifierService {
	if minNotify <= 0 {
		minNotify = 5
	}
	if client == nil {
		client = http.DefaultClient
	}
	n := &notifierService{repo: repo, logger: logger, secret: secret, minNotify: minNotify, limiter: limiter, bucket: bucket, client: client}
	for _, opt := range opts {
		opt(n)
	}
	return n
}

// NotifyQueueReady calls back the subscriptions of tenantID for cmd.
// Subscriptions of another tenant are never read.
func (n *notifierService) NotifyQueueReady(ctx context.Context, cmd domain.Command, tenantID string) {
	// Fast-path: producers running with no subscriptions registered for
	// this command should pay zero cost here. Profile (Phase 6) showed
	// ListActive dominating the create hot path with 22% CPU + 27% allocs
	// even when no subs existed, because Pebble's iter open+scan+close
	// runs for every Enqueue. HasActive is an O(1) in-memory check for
	// the (command, tenant) pair that lets us bail before touching the
	// iterator.
	if !n.repo.HasActive(ctx, cmd, tenantID) {
		return
	}
	if n.isPaused != nil && n.isPaused(cmd, tenantID) {
		return
	}
	subs, err := n.repo.ListActive(ctx, cmd, tenantID, time.Now())
	if err != nil || len(subs) == 0 {
		return
	}
	fanout, groups, hashMode := byDeliveryMode(subs)

	// Batch throttle checks for all subscriptions (1 RTT instead of N RTTs)
	allowed, _ := n.repo.AllowNotifyBatch(ctx, throttleCandidates(fanout, groups, hashMode))

	for _, s := range fanout {
		n.dispatchAllowed(ctx, allowed, s, cmd)
	}
	for groupID, list := range groups {
		idx, err := n.repo.NextGroupIndex(ctx, cmd, tenantID, groupID, len(list))
		if err != nil {
			continue
		}
		n.dispatchAllowed(ctx, allowed, list[idx], cmd)
	}
	if len(hashMode) > 0 {
		idx := int(time.Now().UTC().Unix() / 60 % int64(len(hashMode)))
		n.dispatchAllowed(ctx, allowed, hashMode[idx], cmd)
	}
}

// byDeliveryMode splits the subscriptions by how they are delivered. A mode
// that is neither group nor hash is fanout.
func byDeliveryMode(subs []domain.Subscription) (fanout []domain.Subscription, groups map[string][]domain.Subscription, hashMode []domain.Subscription) {
	// Pre-allocate slices with capacity to avoid repeated allocations
	fanout = make([]domain.Subscription, 0, len(subs))
	groups = map[string][]domain.Subscription{}
	hashMode = make([]domain.Subscription, 0, len(subs))
	for _, s := range subs {
		switch s.DeliveryMode {
		case deliveryGroup:
			groups[s.GroupID] = append(groups[s.GroupID], s)
		case deliveryHash:
			hashMode = append(hashMode, s)
		default:
			fanout = append(fanout, s)
		}
	}
	return fanout, groups, hashMode
}

// throttleCandidates returns the subscriptions whose notification throttle
// is checked: every fanout subscription and the first member of each group
// and of the hash set.
func throttleCandidates(fanout []domain.Subscription, groups map[string][]domain.Subscription, hashMode []domain.Subscription) []domain.Subscription {
	candidates := make([]domain.Subscription, 0, len(fanout)+len(groups)+1)
	candidates = append(candidates, fanout...)
	for _, list := range groups {
		if len(list) > 0 {
			candidates = append(candidates, list[0])
		}
	}
	if len(hashMode) > 0 {
		candidates = append(candidates, hashMode[0])
	}
	return candidates
}

// dispatchAllowed sends the notification when the throttle allowed s.
func (n *notifierService) dispatchAllowed(ctx context.Context, allowed map[string]bool, s domain.Subscription, cmd domain.Command) {
	if allowed[s.ID] {
		n.dispatch(ctx, s, cmd)
	}
}

func (n *notifierService) dispatch(ctx context.Context, sub domain.Subscription, cmd domain.Command) {
	host := ""
	if u, err := url.Parse(sub.CallbackURL); err == nil {
		host = u.Host
	}
	ctx, span := otel.Tracer("codeq/notifier").Start(ctx, "codeq.webhook.queue_ready",
		trace.WithAttributes(
			attribute.String("codeq.command", string(cmd)),
			attribute.String("codeq.webhook.kind", "queue_ready"),
			attribute.String("codeq.webhook.host", host),
			attribute.String("codeq.subscription.id", sub.ID),
		),
	)
	defer span.End()

	if n.limiter != nil && n.bucket.Enabled() {
		dec, err := n.limiter.Allow(ctx, "webhook", sub.CallbackURL, n.bucket)
		if err == nil && !dec.Allowed {
			metrics.RateLimitHitsTotal.WithLabelValues("webhook", "queue_ready").Inc()
			return
		}
	}

	payload := map[string]any{
		"eventType":      string(cmd),
		"available":      true,
		"queueDepth":     0,
		"claimUrl":       "/v1/codeq/tasks/claim",
		"sentAt":         time.Now().UTC().Format(time.RFC3339),
		"notificationId": "ntf-" + sub.ID,
	}
	b, _ := sonic.Marshal(payload)

	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, sub.CallbackURL, bytes.NewBuffer(b))
	req.Header.Set("Content-Type", "application/json")
	n.addSignature(req, b)
	tracing.InjectHeaders(ctx, req.Header)
	resp, err := n.client.Do(req)
	if err != nil {
		// The text of err holds the URL, and that can hold credentials.
		why := webhookpolicy.Explain(err)
		span.SetStatus(codes.Error, why)
		metrics.WebhookDeliveriesTotal.WithLabelValues("queue_ready", metrics.Command(cmd), "failure").Inc()
		n.logger.Warn("notify failed", "subscription", sub.ID, "host", host, "err", why)
		return
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		metrics.WebhookDeliveriesTotal.WithLabelValues("queue_ready", metrics.Command(cmd), "success").Inc()
		return
	}
	span.SetStatus(codes.Error, resp.Status)
	metrics.WebhookDeliveriesTotal.WithLabelValues("queue_ready", metrics.Command(cmd), "failure").Inc()
}

func (n *notifierService) addSignature(req *http.Request, body []byte) {
	if strings.TrimSpace(n.secret) == "" {
		return
	}
	ts := time.Now().UTC().Unix()
	mac := hmac.New(sha256.New, []byte(n.secret))
	_, _ = mac.Write([]byte(strconv.FormatInt(ts, 10)))
	_, _ = mac.Write([]byte("."))
	_, _ = mac.Write(body)
	sig := hex.EncodeToString(mac.Sum(nil))
	req.Header.Set("X-CodeQ-Timestamp", strconv.FormatInt(ts, 10))
	req.Header.Set("X-CodeQ-Signature", sig)
}
