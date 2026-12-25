package ratelimit

import (
	"context"
	"log/slog"
	"math"
	"time"

	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Operation is a kind of request whose rate is limited.
type Operation struct {
	// Scope names the bucket that the request draws on, by its setting:
	// rateLimit.<Scope>.
	Scope string
	// Name tells the operations apart in the metric and in the answer.
	Name string
}

// The operations of the API. A cancel counts as a request of the producer, like
// the create: when the task still waits, the server looks for it in its queue,
// which can cost more than the create did. A publish counts once, however many
// subscriptions get the message.
var (
	CreateTask = Operation{Scope: "producer", Name: "create_task"}
	Publish    = Operation{Scope: "producer", Name: "publish"}
	CancelTask = Operation{Scope: "producer", Name: "cancel_task"}
	Claim      = Operation{Scope: "worker", Name: "claim"}
	Cleanup    = Operation{Scope: "admin", Name: "cleanup"}
)

// API limits how many requests a tenant sends to this node. HTTP and the gRPC
// streams share it, so all the tokens of a tenant draw on one bucket for each
// scope, whichever way they come. A nil API limits nothing.
type API struct {
	limiter Limiter
	buckets map[string]Bucket
	lines   lines
}

// NewAPI returns the limits of the three scopes. A bucket that is not enabled
// does not limit its scope.
func NewAPI(limiter Limiter, producer, worker, admin Bucket) *API {
	return &API{limiter: limiter, buckets: map[string]Bucket{
		CreateTask.Scope: producer,
		Claim.Scope:      worker,
		Cleanup.Scope:    admin,
	}}
}

// Refusal is the answer to a request over the rate of its tenant.
type Refusal struct {
	Operation Operation
	// RetryAfterSeconds is when the bucket has a token again, at least 1.
	RetryAfterSeconds int
}

// Err returns what the client is told: an error with the code rate_limited.
func (r *Refusal) Err() *domain.Error {
	err := domain.ErrRateLimited.Withf("the tenant sends more requests than it may (rateLimit.%s); try again in %d seconds", r.Operation.Scope, r.RetryAfterSeconds)
	err.RetryAfter = time.Duration(r.RetryAfterSeconds) * time.Second
	return err
}

// Take takes a token for one request of the tenant and returns nil, or refuses
// the request and counts it in codeq_rate_limit_hits_total.
func (a *API) Take(ctx context.Context, op Operation, tenantID string) *Refusal {
	missing, ok := a.try(ctx, op, tenantID)
	if ok {
		return nil
	}
	metrics.RateLimitHitsTotal.WithLabelValues(op.Scope, op.Name).Inc()
	return &Refusal{Operation: op, RetryAfterSeconds: max(int(math.Ceil(missing.Seconds())), 1)}
}

// Wait takes a token for one request of the tenant. Where Take refuses the
// request, Wait holds it until there is a token, and counts it once. When ctx
// ends meanwhile, Wait returns its error, and the request takes no token.
//
// The waiting requests of a tenant stand in line, and only the first one looks
// for a token. So a token wakes one of them and not all, and a request that does
// not wait has one competitor for it, however long the line is.
func (a *API) Wait(ctx context.Context, op Operation, tenantID string) error {
	if a == nil {
		return nil
	}
	key := bucketKey{scope: op.Scope, subject: tenantID}
	if !a.lines.isOpen(key) {
		if _, ok := a.try(ctx, op, tenantID); ok {
			return nil
		}
	}
	metrics.RateLimitHitsTotal.WithLabelValues(op.Scope, op.Name).Inc()
	leave, err := a.lines.enter(ctx, key)
	if err != nil {
		return err
	}
	defer leave()
	for ctx.Err() == nil {
		missing, ok := a.try(ctx, op, tenantID)
		if ok {
			return nil
		}
		sleep(ctx, max(missing, time.Millisecond))
	}
	return ctx.Err()
}

// try takes a token, or returns how long it takes until there is one.
func (a *API) try(ctx context.Context, op Operation, tenantID string) (missing time.Duration, ok bool) {
	if a == nil {
		return 0, true
	}
	bucket := a.buckets[op.Scope]
	if !bucket.Enabled() {
		return 0, true
	}
	decision, err := a.limiter.Allow(ctx, op.Scope, tenantID, bucket)
	if err != nil {
		// A limiter that fails must not stop the queue.
		slog.WarnContext(ctx, "rate limit check failed", "scope", op.Scope, "operation", op.Name, "err", err)
		return 0, true
	}
	return decision.RetryAfter, decision.Allowed
}

// sleep waits for d, or until ctx ends.
func sleep(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
}
