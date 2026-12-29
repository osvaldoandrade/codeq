// Package limits owns the limits a codeQ installation declares: how large a
// request may be, how far ahead a task may be scheduled, how long a lease may
// last, how many items one batch may hold, how often a schedule may fire, and the
// quotas: how much a tenant may keep on the server (docs/limits.md).
//
// A request over a limit is refused, never cut down to the limit: a client
// that asked for a lease of a day and silently got half of it would lose its
// task without a sign. Every refusal names the value, the limit and the
// setting that holds it.
package limits

import (
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Limits are the declared limits. The server fills every field from its
// configuration; a field of zero limits nothing. The fields have the names of
// the settings.
type Limits struct {
	// MaxBodyBytes bounds the payload one request carries: the body of a
	// create, a batch create, a result and a batch of results, and on the
	// streams the payloads of one message, those of a batch counted together.
	MaxBodyBytes int64
	// MaxDelaySeconds bounds how far ahead a task may become claimable, by
	// delaySeconds or by runAt.
	MaxDelaySeconds int
	// MaxLeaseSeconds bounds how far ahead a lease may end, when a claim
	// grants it and each time a heartbeat extends it.
	MaxLeaseSeconds int
	// MaxCreateBatch, MaxResultBatch and MaxClaimBatch bound the items of one
	// batch create, one batch of results and one batch claim.
	MaxCreateBatch int
	MaxResultBatch int
	MaxClaimBatch  int
	// MinScheduleIntervalSeconds bounds how often a schedule may fire: no two of
	// its slots are closer together when it is stored.
	MinScheduleIntervalSeconds int
	// TenantMaxInFlight bounds how many tasks the workers of one tenant hold at
	// once. It is the one limit that refuses no request: a claim over it waits
	// (docs/dispatch-limits.md), and the store that dispatches the tasks
	// applies it.
	TenantMaxInFlight int
	// MaxReadyPerStream bounds the Ready requests one worker stream holds open.
	MaxReadyPerStream int64

	// The quotas bound what a tenant keeps on the server: the tasks that wait
	// in one queue, its schedules, its topics, and the subscriptions of a topic.
	MaxQueuedPerQueue        int64
	MaxSchedulesPerTenant    int64
	MaxTopicsPerTenant       int64
	MaxSubscriptionsPerTopic int64
}

// Body refuses a request that carries size bytes.
func (l Limits) Body(size int64) error {
	if l.MaxBodyBytes <= 0 || size <= l.MaxBodyBytes {
		return nil
	}
	return BodyTooLarge(l.MaxBodyBytes)
}

// BodyTooLarge is the refusal of a body over a limit of bytes, for a caller
// that knows only that the body is over it.
func BodyTooLarge(limit int64) error {
	return domain.ErrPayloadTooLarge.Withf("the request body is over the limit of %d bytes", limit)
}

// Delay refuses a task that would become claimable more than MaxDelaySeconds
// after now. A zero runAt means that the task sets none.
func (l Limits) Delay(delaySeconds int, runAt, now time.Time) error {
	if l.MaxDelaySeconds <= 0 {
		return nil
	}
	if delaySeconds > l.MaxDelaySeconds {
		return domain.ErrInvalidRequest.Withf("'delaySeconds' is %d, over the limit of %d (limits.maxDelaySeconds)", delaySeconds, l.MaxDelaySeconds)
	}
	if runAt.After(now.Add(time.Duration(l.MaxDelaySeconds) * time.Second)) {
		return domain.ErrInvalidRequest.Withf("'runAt' is more than %d seconds ahead (limits.maxDelaySeconds)", l.MaxDelaySeconds)
	}
	return nil
}

// VisibleAt returns when a new task becomes claimable: runAt wins over
// delaySeconds, and the zero time means at once. Both are held to the limit of
// Delay, also when runAt wins.
func (l Limits) VisibleAt(delaySeconds int, runAt time.Time, clock func() time.Time) (time.Time, error) {
	if runAt.IsZero() && delaySeconds <= 0 {
		return time.Time{}, nil
	}
	now := clock()
	if err := l.Delay(delaySeconds, runAt, now); err != nil {
		return time.Time{}, err
	}
	if !runAt.IsZero() {
		return runAt, nil
	}
	return now.Add(time.Duration(delaySeconds) * time.Second), nil
}

// ClaimLease refuses a claim that asks for a lease longer than
// MaxLeaseSeconds.
func (l Limits) ClaimLease(leaseSeconds int) error {
	return l.lease("leaseSeconds", leaseSeconds)
}

// ExtendLease refuses a heartbeat that would move the end of the lease more
// than MaxLeaseSeconds ahead.
func (l Limits) ExtendLease(extendSeconds int) error {
	return l.lease("extendSeconds", extendSeconds)
}

func (l Limits) lease(field string, seconds int) error {
	if l.MaxLeaseSeconds <= 0 || seconds <= l.MaxLeaseSeconds {
		return nil
	}
	return domain.ErrInvalidRequest.Withf("'%s' is %d, over the limit of %d (limits.maxLeaseSeconds)", field, seconds, l.MaxLeaseSeconds)
}

// CreateBatch refuses a batch create of n tasks.
func (l Limits) CreateBatch(n int) error {
	if l.MaxCreateBatch <= 0 || n <= l.MaxCreateBatch {
		return nil
	}
	return domain.ErrInvalidRequest.Withf("the batch holds %d tasks, over the limit of %d (limits.maxCreateBatch)", n, l.MaxCreateBatch)
}

// ResultBatch refuses a batch of n results.
func (l Limits) ResultBatch(n int) error {
	if l.MaxResultBatch <= 0 || n <= l.MaxResultBatch {
		return nil
	}
	return domain.ErrInvalidRequest.Withf("the batch holds %d results, over the limit of %d (limits.maxResultBatch)", n, l.MaxResultBatch)
}

// ClaimBatch refuses a claim that asks for n tasks at once.
func (l Limits) ClaimBatch(n int) error {
	if l.MaxClaimBatch <= 0 || n <= l.MaxClaimBatch {
		return nil
	}
	return domain.ErrInvalidRequest.Withf("'count' is %d, over the limit of %d (limits.maxClaimBatch)", n, l.MaxClaimBatch)
}

// ScheduleInterval refuses a schedule whose closest two slots are only interval
// apart.
func (l Limits) ScheduleInterval(interval time.Duration) error {
	if l.MinScheduleIntervalSeconds <= 0 || interval >= time.Duration(l.MinScheduleIntervalSeconds)*time.Second {
		return nil
	}
	return domain.ErrInvalidRequest.Withf("the closest two slots are %d seconds apart, under the limit of %d (limits.minScheduleIntervalSeconds)", int(interval.Seconds()), l.MinScheduleIntervalSeconds)
}

// Ready refuses one more Ready on a worker stream that holds open of them.
func (l Limits) Ready(open int64) error {
	if l.MaxReadyPerStream <= 0 || open < l.MaxReadyPerStream {
		return nil
	}
	return domain.ErrRateLimited.Withf("the stream holds %d open 'Ready' requests, the limit (limits.maxReadyPerStream)", open)
}

// Task refuses a new task for a queue in which waiting tasks wait already. It
// is for new tasks only. A task that is on the server goes back to its queue
// after a nack, a defer, an expired lease or a requeue, however full that is.
func (l Limits) Task(waiting int64) error {
	if l.MaxQueuedPerQueue <= 0 || waiting < l.MaxQueuedPerQueue {
		return nil
	}
	return domain.ErrQueueFull.Withf("%d tasks wait in this queue, which may hold %d (limits.maxQueuedPerQueue)", waiting, l.MaxQueuedPerQueue)
}

// Schedule refuses a new schedule for a tenant that has n of them.
func (l Limits) Schedule(n int64) error {
	return quota("the tenant", "schedules", n, l.MaxSchedulesPerTenant, "limits.maxSchedulesPerTenant")
}

// Topic refuses a new topic for a tenant that has n of them.
func (l Limits) Topic(n int64) error {
	return quota("the tenant", "topics", n, l.MaxTopicsPerTenant, "limits.maxTopicsPerTenant")
}

// Subscription refuses a new subscription of a topic that has n of them.
func (l Limits) Subscription(n int64) error {
	return quota("the topic", "subscriptions", n, l.MaxSubscriptionsPerTopic, "limits.maxSubscriptionsPerTopic")
}

func quota(owner, things string, n, limit int64, setting string) error {
	if limit <= 0 || n < limit {
		return nil
	}
	return domain.ErrQuotaExceeded.Withf("%s has %d %s and may have %d (%s)", owner, n, things, limit, setting)
}
