package config

import (
	"cmp"
	"fmt"
	"math"
)

// Defaults of the limits group. A quota has none: it is off until it is set.
const (
	DefaultMaxBodyBytes    = int64(1 << 20)
	DefaultMaxDelaySeconds = 30 * 24 * 60 * 60
	DefaultMaxLeaseSeconds = 12 * 60 * 60
	DefaultMaxCreateBatch  = 100
	DefaultMaxResultBatch  = 100
	DefaultMaxClaimBatch   = 10
	// DefaultMinScheduleIntervalSeconds allows every schedule: no rule fires
	// more often than once a second.
	DefaultMinScheduleIntervalSeconds = 1

	DefaultMaxReadyPerStream        = int64(1024)
	DefaultMaxSubscriptionsPerTopic = int64(16)
)

const (
	// MaxRaftBodyBytes bounds limits.maxBodyBytes in Raft mode: a follower
	// buffers at most this much of a request to send it to the leader, so a
	// larger limit would hold on the leader and not on the followers.
	MaxRaftBodyBytes = int64(16 << 20)

	minBodyBytes  = int64(1 << 10)
	maxBodyBytes  = int64(256 << 20)
	maxBatchItems = 10000
	maxQuota      = int64(1e12)
	// maxSubscriptions is the highest limits.maxSubscriptionsPerTopic. A
	// message is stored once for every subscription, and each copy names all of
	// them.
	maxSubscriptions = 100
)

// LimitsConfig declares how large a request may be, how far ahead a task may
// be scheduled, how long a lease may last, how many items one batch may hold,
// how often a schedule may fire, how many tasks a tenant may have in progress and
// how much it may keep on the server (docs/limits.md). The server refuses a
// request over a limit and never cuts it down to the limit.
//
// Zero means the default, except where a field says that it means no limit.
type LimitsConfig struct {
	// MaxBodyBytes bounds the body of a create, a batch create, a result and
	// a batch of results (default 1 MiB, at most 16 MiB in Raft mode). On the
	// streams it bounds the payloads of one message, those of a batch counted
	// together. Env LIMITS_MAX_BODY_BYTES.
	MaxBodyBytes int64 `yaml:"maxBodyBytes"`
	// MaxDelaySeconds bounds how far ahead delaySeconds and runAt may put a
	// task (default 30 days). Env LIMITS_MAX_DELAY_SECONDS.
	MaxDelaySeconds int `yaml:"maxDelaySeconds"`
	// MaxLeaseSeconds bounds leaseSeconds of a claim and extendSeconds of a
	// heartbeat, so a lease never ends further ahead than this (default 12
	// hours). defaultLeaseSeconds may not be larger.
	// Env LIMITS_MAX_LEASE_SECONDS.
	MaxLeaseSeconds int `yaml:"maxLeaseSeconds"`
	// MaxCreateBatch, MaxResultBatch and MaxClaimBatch bound the items of a
	// batch create (default 100), a batch of results (default 100) and a
	// batch claim (default 10), over HTTP and on the streams.
	// Env LIMITS_MAX_CREATE_BATCH, LIMITS_MAX_RESULT_BATCH and
	// LIMITS_MAX_CLAIM_BATCH.
	MaxCreateBatch int `yaml:"maxCreateBatch"`
	MaxResultBatch int `yaml:"maxResultBatch"`
	MaxClaimBatch  int `yaml:"maxClaimBatch"`
	// MinScheduleIntervalSeconds bounds how often a schedule may fire: no two of
	// its slots may be closer together when it is stored (default 1, which
	// allows every schedule). Env LIMITS_MIN_SCHEDULE_INTERVAL_SECONDS.
	MinScheduleIntervalSeconds int `yaml:"minScheduleIntervalSeconds"`
	// TenantMaxInFlight bounds how many tasks the workers of one tenant hold
	// at once, over all its queues (default 0: no bound). A claim over it
	// waits like one that finds its queue empty. Shards that different nodes
	// lead are counted apart. Env LIMITS_TENANT_MAX_IN_FLIGHT.
	TenantMaxInFlight int `yaml:"tenantMaxInFlight"`
	// MaxReadyPerStream bounds the Ready requests that one worker stream holds
	// open, each waiting for a task (default 1024). Zero means no limit, and
	// nil the default. Env LIMITS_MAX_READY_PER_STREAM.
	MaxReadyPerStream *int64 `yaml:"maxReadyPerStream"`

	// The quotas. Each one is off, which is zero, until it is set, except the
	// one for the subscriptions of a topic.
	//
	// MaxQueuedPerQueue bounds the tasks that wait in one queue, which is one
	// command of one tenant, ready and delayed tasks together. The nodes of a
	// cluster each count the shards they lead.
	// Env LIMITS_MAX_QUEUED_PER_QUEUE.
	MaxQueuedPerQueue int64 `yaml:"maxQueuedPerQueue"`
	// MaxSchedulesPerTenant and MaxTopicsPerTenant bound the schedules and the
	// topics that a tenant keeps. Env LIMITS_MAX_SCHEDULES_PER_TENANT and
	// LIMITS_MAX_TOPICS_PER_TENANT.
	MaxSchedulesPerTenant int64 `yaml:"maxSchedulesPerTenant"`
	MaxTopicsPerTenant    int64 `yaml:"maxTopicsPerTenant"`
	// MaxSubscriptionsPerTopic bounds the subscriptions of a topic (default 16,
	// at most 100). A message that is published to the topic is stored once for
	// each of them. Zero means the default.
	// Env LIMITS_MAX_SUBSCRIPTIONS_PER_TOPIC.
	MaxSubscriptionsPerTopic int64 `yaml:"maxSubscriptionsPerTopic"`
}

// OrDefaults returns the limits with the default in place of every one that is
// not set. The server uses it, so a Config built in code has the limits too.
func (l LimitsConfig) OrDefaults() LimitsConfig {
	readyPerStream := DefaultMaxReadyPerStream
	l.MaxBodyBytes = cmp.Or(l.MaxBodyBytes, DefaultMaxBodyBytes)
	l.MaxDelaySeconds = cmp.Or(l.MaxDelaySeconds, DefaultMaxDelaySeconds)
	l.MaxLeaseSeconds = cmp.Or(l.MaxLeaseSeconds, DefaultMaxLeaseSeconds)
	l.MaxCreateBatch = cmp.Or(l.MaxCreateBatch, DefaultMaxCreateBatch)
	l.MaxResultBatch = cmp.Or(l.MaxResultBatch, DefaultMaxResultBatch)
	l.MaxClaimBatch = cmp.Or(l.MaxClaimBatch, DefaultMaxClaimBatch)
	l.MinScheduleIntervalSeconds = cmp.Or(l.MinScheduleIntervalSeconds, DefaultMinScheduleIntervalSeconds)
	l.MaxReadyPerStream = cmp.Or(l.MaxReadyPerStream, &readyPerStream)
	l.MaxSubscriptionsPerTopic = cmp.Or(l.MaxSubscriptionsPerTopic, DefaultMaxSubscriptionsPerTopic)
	return l
}

// applyLimitsEnv reads the overrides of the limits.
func applyLimitsEnv(env *environment, c *Config) {
	env.integer64(&c.Limits.MaxBodyBytes, "LIMITS_MAX_BODY_BYTES")
	env.integer(&c.Limits.MaxDelaySeconds, "LIMITS_MAX_DELAY_SECONDS")
	env.integer(&c.Limits.MaxLeaseSeconds, "LIMITS_MAX_LEASE_SECONDS")
	env.integer(&c.Limits.MaxCreateBatch, "LIMITS_MAX_CREATE_BATCH")
	env.integer(&c.Limits.MaxResultBatch, "LIMITS_MAX_RESULT_BATCH")
	env.integer(&c.Limits.MaxClaimBatch, "LIMITS_MAX_CLAIM_BATCH")
	env.integer(&c.Limits.MinScheduleIntervalSeconds, "LIMITS_MIN_SCHEDULE_INTERVAL_SECONDS")
	env.integer(&c.Limits.TenantMaxInFlight, "LIMITS_TENANT_MAX_IN_FLIGHT")
	env.optionalInteger64(&c.Limits.MaxReadyPerStream, "LIMITS_MAX_READY_PER_STREAM")
	env.integer64(&c.Limits.MaxQueuedPerQueue, "LIMITS_MAX_QUEUED_PER_QUEUE")
	env.integer64(&c.Limits.MaxSchedulesPerTenant, "LIMITS_MAX_SCHEDULES_PER_TENANT")
	env.integer64(&c.Limits.MaxTopicsPerTenant, "LIMITS_MAX_TOPICS_PER_TENANT")
	env.integer64(&c.Limits.MaxSubscriptionsPerTopic, "LIMITS_MAX_SUBSCRIPTIONS_PER_TOPIC")
}

func applyLimitsDefaults(c *Config) { c.Limits = c.Limits.OrDefaults() }

const keyMaxBodyBytes = "limits.maxBodyBytes"

// validateLimits reports limits out of range.
func validateLimits(c *Config) []error {
	l := c.Limits.OrDefaults()
	var errs []error
	within := func(key string, value, low, high int64) {
		if value < low || value > high {
			errs = append(errs, &ValueError{Key: key, Problem: fmt.Sprintf("must be within [%d, %d]", low, high)})
		}
	}
	within(keyMaxBodyBytes, l.MaxBodyBytes, minBodyBytes, maxBodyBytes)
	within("limits.maxDelaySeconds", int64(l.MaxDelaySeconds), 1, math.MaxInt32)
	within("limits.maxLeaseSeconds", int64(l.MaxLeaseSeconds), 1, math.MaxInt32)
	within("limits.maxCreateBatch", int64(l.MaxCreateBatch), 1, maxBatchItems)
	within("limits.maxResultBatch", int64(l.MaxResultBatch), 1, maxBatchItems)
	within("limits.maxClaimBatch", int64(l.MaxClaimBatch), 1, maxBatchItems)
	within("limits.minScheduleIntervalSeconds", int64(l.MinScheduleIntervalSeconds), 1, math.MaxInt32)
	within("limits.tenantMaxInFlight", int64(l.TenantMaxInFlight), 0, math.MaxInt32)
	within("limits.maxReadyPerStream", *l.MaxReadyPerStream, 0, math.MaxInt32)
	within("limits.maxQueuedPerQueue", l.MaxQueuedPerQueue, 0, maxQuota)
	within("limits.maxSchedulesPerTenant", l.MaxSchedulesPerTenant, 0, maxQuota)
	within("limits.maxTopicsPerTenant", l.MaxTopicsPerTenant, 0, maxQuota)
	within("limits.maxSubscriptionsPerTopic", l.MaxSubscriptionsPerTopic, 1, maxSubscriptions)
	if c.Raft.Enabled && l.MaxBodyBytes > MaxRaftBodyBytes && l.MaxBodyBytes <= maxBodyBytes {
		errs = append(errs, &ValueError{Key: keyMaxBodyBytes, Problem: fmt.Sprintf("must be at most %d when raft is enabled: a follower forwards no larger request to the leader", MaxRaftBodyBytes)})
	}
	if l.MaxLeaseSeconds > 0 && c.DefaultLeaseSeconds > l.MaxLeaseSeconds {
		errs = append(errs, &ValueError{Key: "defaultLeaseSeconds", Problem: fmt.Sprintf("(%d) must be at most limits.maxLeaseSeconds (%d)", c.DefaultLeaseSeconds, l.MaxLeaseSeconds)})
	}
	return errs
}
