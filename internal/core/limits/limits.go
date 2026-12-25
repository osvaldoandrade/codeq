// Package limits owns the limits a codeQ installation declares: how large a
// request may be, how far ahead a task may be scheduled, how long a lease may
// last, how many items one batch may hold and how often a schedule may fire
// (docs/limits.md).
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
// configuration; a field of zero limits nothing.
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
