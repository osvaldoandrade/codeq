package config

import (
	"cmp"
	"fmt"
	"math"
)

// Defaults of the limits group.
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
)

const (
	// MaxRaftBodyBytes bounds limits.maxBodyBytes in Raft mode: a follower
	// buffers at most this much of a request to send it to the leader, so a
	// larger limit would hold on the leader and not on the followers.
	MaxRaftBodyBytes = int64(16 << 20)

	minBodyBytes  = int64(1 << 10)
	maxBodyBytes  = int64(256 << 20)
	maxBatchItems = 10000
)

// LimitsConfig declares how large a request may be, how far ahead a task may
// be scheduled, how long a lease may last, how many items one batch may hold,
// how often a schedule may fire and how many tasks a tenant may have in progress
// (docs/limits.md). The server refuses a request over a limit and never cuts it
// down to the limit. Zero means the default.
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
}

// OrDefaults returns the limits with the default in place of every zero. The
// server uses it, so a Config built in code has the limits too.
func (l LimitsConfig) OrDefaults() LimitsConfig {
	return LimitsConfig{
		MaxBodyBytes:    cmp.Or(l.MaxBodyBytes, DefaultMaxBodyBytes),
		MaxDelaySeconds: cmp.Or(l.MaxDelaySeconds, DefaultMaxDelaySeconds),
		MaxLeaseSeconds: cmp.Or(l.MaxLeaseSeconds, DefaultMaxLeaseSeconds),
		MaxCreateBatch:  cmp.Or(l.MaxCreateBatch, DefaultMaxCreateBatch),
		MaxResultBatch:  cmp.Or(l.MaxResultBatch, DefaultMaxResultBatch),
		MaxClaimBatch:   cmp.Or(l.MaxClaimBatch, DefaultMaxClaimBatch),

		MinScheduleIntervalSeconds: cmp.Or(l.MinScheduleIntervalSeconds, DefaultMinScheduleIntervalSeconds),
		TenantMaxInFlight:          l.TenantMaxInFlight,
	}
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
	if c.Raft.Enabled && l.MaxBodyBytes > MaxRaftBodyBytes && l.MaxBodyBytes <= maxBodyBytes {
		errs = append(errs, &ValueError{Key: keyMaxBodyBytes, Problem: fmt.Sprintf("must be at most %d when raft is enabled: a follower forwards no larger request to the leader", MaxRaftBodyBytes)})
	}
	if l.MaxLeaseSeconds > 0 && c.DefaultLeaseSeconds > l.MaxLeaseSeconds {
		errs = append(errs, &ValueError{Key: "defaultLeaseSeconds", Problem: fmt.Sprintf("(%d) must be at most limits.maxLeaseSeconds (%d)", c.DefaultLeaseSeconds, l.MaxLeaseSeconds)})
	}
	return errs
}
