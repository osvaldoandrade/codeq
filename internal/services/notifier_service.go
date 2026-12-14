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
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

type NotifierService interface {
	NotifyQueueReady(ctx context.Context, cmd domain.Command)
}

type notifierService struct {
	repo      repository.SubscriptionRepository
	logger    *slog.Logger
	secret    string
	minNotify int

	limiter ratelimit.Limiter
	bucket  ratelimit.Bucket

	client *http.Client
}

func NewNotifierService(repo repository.SubscriptionRepository, logger *slog.Logger, secret string, minNotify int, limiter ratelimit.Limiter, bucket ratelimit.Bucket, client *http.Client) NotifierService {
	if minNotify <= 0 {
		minNotify = 5
	}
	if client == nil {
		client = http.DefaultClient
	}
	return &notifierService{repo: repo, logger: logger, secret: secret, minNotify: minNotify, limiter: limiter, bucket: bucket, client: client}
}

func (n *notifierService) NotifyQueueReady(ctx context.Context, cmd domain.Command) {
	// Fast-path: producers running with no subscriptions registered for
	// this command should pay zero cost here. Profile (Phase 6) showed
	// ListActive dominating the create hot path with 22% CPU + 27% allocs
	// even when no subs existed, because Pebble's iter open+scan+close
	// runs for every Enqueue. HasActive is an O(1) atomic counter check
	// (Pebble) or single ZCARD RTT (Redis) that lets us bail before
	// touching the iterator.
	if !n.repo.HasActive(ctx, cmd) {
		return
	}
	subs, err := n.repo.ListActive(ctx, cmd, time.Now())
	if err != nil || len(subs) == 0 {
		return
	}

	// Pre-allocate slices with capacity to avoid repeated allocations
	fanout := make([]domain.Subscription, 0, len(subs))
	groups := map[string][]domain.Subscription{}
	hashMode := make([]domain.Subscription, 0, len(subs))

	for _, s := range subs {
		switch s.DeliveryMode {
		case "fanout":
			fanout = append(fanout, s)
		case "group":
			groups[s.GroupID] = append(groups[s.GroupID], s)
		case "hash":
			hashMode = append(hashMode, s)
		default:
			fanout = append(fanout, s)
		}
	}

	// Batch throttle checks for all subscriptions (1 RTT instead of N RTTs)
	allSubs := make([]domain.Subscription, 0, len(subs))
	allSubs = append(allSubs, fanout...)
	for _, list := range groups {
		if len(list) > 0 {
			allSubs = append(allSubs, list[0])
		}
	}
	if len(hashMode) > 0 {
		allSubs = append(allSubs, hashMode[0])
	}

	allowed, _ := n.repo.AllowNotifyBatch(ctx, allSubs)

	for _, s := range fanout {
		if ok := allowed[s.ID]; ok {
			n.dispatch(ctx, s, cmd)
		}
	}

	for groupID, list := range groups {
		if len(list) == 0 {
			continue
		}
		idx, err := n.repo.NextGroupIndex(ctx, cmd, groupID, len(list))
		if err != nil {
			continue
		}
		s := list[idx]
		if ok := allowed[s.ID]; ok {
			n.dispatch(ctx, s, cmd)
		}
	}

	if len(hashMode) > 0 {
		idx := int(time.Now().UTC().Unix() / 60 % int64(len(hashMode)))
		s := hashMode[idx]
		if ok := allowed[s.ID]; ok {
			n.dispatch(ctx, s, cmd)
		}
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
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		metrics.WebhookDeliveriesTotal.WithLabelValues("queue_ready", string(cmd), "failure").Inc()
		n.logger.Warn("notify failed", "err", err)
		return
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		metrics.WebhookDeliveriesTotal.WithLabelValues("queue_ready", string(cmd), "success").Inc()
		return
	}
	span.SetStatus(codes.Error, resp.Status)
	metrics.WebhookDeliveriesTotal.WithLabelValues("queue_ready", string(cmd), "failure").Inc()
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
