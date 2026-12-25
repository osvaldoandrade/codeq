package pebble

import (
	"context"
	"slices"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// dispatchLimits is what the policy of a queue and the settings of the server
// say about how many of its tasks workers may hold and how fast they get them
// (ADR 0021). A limit of zero restricts nothing.
type dispatchLimits struct {
	queue queueRef
	// maxInFlight caps the tasks of the queue in progress, the maxConsumers of
	// its topic.
	maxInFlight int
	// tenantMaxInFlight caps those of all queues of the tenant together.
	tenantMaxInFlight int
	// rate is how many tasks of the queue are delivered per second, and burst
	// how many at once after a quiet time.
	rate, burst float64
	// keys says how many tasks of one concurrency key may be in progress.
	keys keyPolicy
}

// restrict reports whether any limit applies to the queue.
func (l dispatchLimits) restrict() bool {
	return l.maxInFlight > 0 || l.tenantMaxInFlight > 0 || l.rate > 0
}

// SetDispatchLimits installs the switch of the dispatch limits. While enabled
// returns false every queue is dispatched as v0.6.0 did, without a limit: a
// cluster in the middle of an upgrade has nodes that do not know the limits,
// and which of them leads must not decide what is delivered. Without a switch
// the limits apply. Like AttachReplicator it must run before the store has a
// repository.
func (d *DB) SetDispatchLimits(enabled func() bool) { d.dispatchLimitsOn = enabled }

// limitsOf returns the limits of the queue that a command of a tenant names.
// The queue is the same however the command is spelled, so its topic is looked
// up under the one spelling a topic can have.
func (d *DB) limitsOf(ctx context.Context, cmd domain.Command, tenantID string) (dispatchLimits, error) {
	lim := dispatchLimits{queue: refOf(cmd, tenantID)}
	if d.dispatchLimitsOn != nil && !d.dispatchLimitsOn() {
		return lim, nil
	}
	policy, err := d.policyFor(ctx, lim.queue.cmd, tenantID)
	if err != nil {
		return dispatchLimits{}, err
	}
	lim.maxInFlight = policy.MaxConsumers
	lim.tenantMaxInFlight = d.Leases.inFlight.tenantMax
	lim.rate, lim.burst = policy.MaxDispatchPerSecond, policy.Burst()
	lim.keys = keyPolicy{known: true, perKey: policy.MaxInFlightPerKey, ordered: policy.Ordered}
	return lim, nil
}

// dispatchStats describes how this node delivers the tasks of a queue over the
// shards it leads, which count in one InFlight. It is nil when this node leads
// none of them. ready is how many tasks wait for a worker.
func dispatchStats(ctx context.Context, shards []*TaskRepository, cmd domain.Command, tenantID string, ready int64) (*domain.DispatchStats, error) {
	leads := slices.IndexFunc(shards, func(r *TaskRepository) bool { return r.leases.counting() })
	if leads < 0 {
		return nil, nil
	}
	r := shards[leads]
	lim, err := r.db.limitsOf(ctx, cmd, tenantID)
	if err != nil {
		return nil, err
	}
	used := r.leases.inFlight.usage(lim.queue)
	stats := &domain.DispatchStats{
		InFlight:             used.places,
		MaxInFlight:          lim.maxInFlight,
		TenantMaxInFlight:    lim.tenantMaxInFlight,
		MaxDispatchPerSecond: lim.rate,
		Throttled:            lim.rate > 0 && used.outOfTokens && ready > 0,
	}
	if lim.tenantMaxInFlight > 0 {
		stats.TenantInFlight = &used.tenantPlaces
	}
	for _, shard := range shards[leads:] {
		stats.Parked += shard.parkedIn(lim.queue)
		stats.Held += shard.leases.heldIn(lim.queue)
	}
	return stats, nil
}
