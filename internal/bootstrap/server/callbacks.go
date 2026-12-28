package server

import (
	"context"
	"time"

	callbacksapp "github.com/osvaldoandrade/codeq/internal/application/callbacks"
	"github.com/osvaldoandrade/codeq/internal/core/callback"
	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// callbackOutbox answers whether the cluster keeps the callbacks it owes in the
// outbox (ADR 0026). A member that does not know the outbox would lead a shard and
// deliver nothing of what lies there, and no cluster version rules that out yet.
var callbackOutbox = func(*clusterversion.Gate) error {
	return domain.ErrFeatureUnavailable.Withf("this cluster does not store callbacks")
}

// startCallbacks starts what delivers the callbacks in the outboxes, and what
// reports how many there are. On each shard the node that leads it does both. It
// does so whatever the cluster version is: the version decides who writes an entry,
// and one that is there is owed. The service it returns is for the administrators.
func (rt *pebbleRuntime) startCallbacks() *callbacksapp.Service {
	opts := callbacksapp.Options{
		Policy: callback.Policy{
			MaxAttempts: rt.cfg.ResultWebhookMaxAttempts,
			Window:      time.Duration(rt.cfg.ResultWebhookWindowSeconds) * time.Second,
		},
		BaseDelay: time.Duration(rt.cfg.ResultWebhookBaseBackoffSeconds) * time.Second,
		MaxDelay:  time.Duration(rt.cfg.ResultWebhookMaxBackoffSeconds) * time.Second,
		Limiter:   rt.limiter,
		Bucket:    ratelimit.Bucket(rt.cfg.RateLimit.Webhook),
		Logger:    rt.logger,
	}
	sender := callbacksapp.NewHTTPSender(rt.webhook, rt.cfg.WebhookHmacSecret)
	slots := callbacksapp.NewSlots()
	couriers := make([]*callbacksapp.Courier, len(rt.dbs))
	counted := make([]callbacksapp.Counted, len(rt.dbs))
	outboxes := make(pebblestore.Outboxes, len(rt.dbs))
	for i, db := range rt.dbs {
		outboxes[i] = pebblestore.NewOutbox(db)
		couriers[i], counted[i] = callbacksapp.NewCourier(outboxes[i], sender, slots, opts), outboxes[i]
	}
	// The couriers share the slots, so all of them exist before one runs.
	for _, courier := range couriers {
		rt.background(courier.Start)
	}
	rt.background(func(ctx context.Context) (wait func()) {
		return callbacksapp.ReportBacklog(ctx, counted, rt.logger)
	})
	return callbacksapp.NewService(outboxes, func() error { return callbackOutbox(rt.gate) })
}
