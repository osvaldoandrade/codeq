package differential

import (
	"maps"
	"time"
)

// Profile is a way to set up both servers. The limits are there for the generator, which
// wants to send what is just allowed and what is not any more.
type Profile struct {
	Name                                  string
	createBatch, resultBatch, claimBatch  int
	bodyBytes, delaySeconds, leaseSeconds int
	// durable says that the servers sync every commit, which a topic with deadlines needs.
	durable bool
	// shards is how many parts a server cuts its store into. Zero is the same as one.
	shards int
	// streams says that producers and workers use the gRPC streams where they can. Among
	// several shards only producers do, see offerNothing.
	streams bool
	// slack is how far two servers may be apart in what they do by themselves.
	slack time.Duration
	env   map[string]string
}

const (
	backoffPolicy = "BACKOFF_POLICY"
	backoffBase   = "BACKOFF_BASE_SECONDS"
	fixed         = "fixed"
)

// Nothing may happen by itself while a sequence runs: a server does it a moment earlier
// than the other one. So every time that a server chooses lies further ahead than a pair of
// servers lives (generationTime). Jitter is off, because it is random.
var quiet = map[string]string{
	backoffPolicy:            "exponential",
	backoffBase:              "100",
	"BACKOFF_MAX_SECONDS":    "900",
	"WEBHOOKS_ALLOWED_HOSTS": "127.0.0.1,*.allowed.test",
	// A server refuses new tasks while the disk is fuller than this. Each looks at it in its
	// own moments, and the disk of the machine is not what this compares.
	"STORAGE_ADMISSION_MAX_USED_FRACTION": "1",
	"STORAGE_RESERVE_BYTES":               "0",
}

// The settings that the sequences run with. Those with time in them are below.
var (
	// ordinary is what a server does when nobody has changed a limit.
	ordinary = &Profile{
		Name:        "default",
		createBatch: 100, resultBatch: 100, claimBatch: 10,
		bodyBytes: 1 << 20, delaySeconds: 30 * 24 * 3600, leaseSeconds: 12 * 3600,
		env: quiet,
	}
	// tight has limits that a sequence of fifty steps reaches.
	tight = &Profile{
		Name:        "tight",
		createBatch: 3, resultBatch: 2, claimBatch: 2,
		bodyBytes: 2048, delaySeconds: 7200, leaseSeconds: 3600,
		env: with(quiet, map[string]string{
			"LIMITS_MAX_BODY_BYTES":                "2048",
			"LIMITS_MAX_DELAY_SECONDS":             "7200",
			"LIMITS_MAX_LEASE_SECONDS":             "3600",
			"LIMITS_MAX_CREATE_BATCH":              "3",
			"LIMITS_MAX_RESULT_BATCH":              "2",
			"LIMITS_MAX_CLAIM_BATCH":               "2",
			"LIMITS_MIN_SCHEDULE_INTERVAL_SECONDS": "86400",
			"LIMITS_TENANT_MAX_IN_FLIGHT":          "3",
			"LIMITS_MAX_QUEUED_PER_QUEUE":          "4",
			"LIMITS_MAX_SCHEDULES_PER_TENANT":      "2",
			"LIMITS_MAX_TOPICS_PER_TENANT":         "3",
			"LIMITS_MAX_SUBSCRIPTIONS_PER_TOPIC":   "2",
			"MAX_ATTEMPTS_DEFAULT":                 "2",
			"MAX_DEFERRALS_DEFAULT":                "1",
			"DEFAULT_LEASE_SECONDS":                "120",
			backoffPolicy:                          "linear",
		}),
	}
	// rated counts the requests of a tenant. What comes back with time is less than one in
	// the time that a pair of servers lives.
	rated = &Profile{
		Name:        "rated",
		createBatch: 100, resultBatch: 100, claimBatch: 10,
		bodyBytes: 1 << 20, delaySeconds: 30 * 24 * 3600, leaseSeconds: 12 * 3600,
		env: with(quiet, map[string]string{
			"RATE_LIMIT_PRODUCER_REQUESTS_PER_MINUTE": "1",
			"RATE_LIMIT_PRODUCER_BURST_SIZE":          "8",
			"RATE_LIMIT_WORKER_REQUESTS_PER_MINUTE":   "1",
			"RATE_LIMIT_WORKER_BURST_SIZE":            "6",
			"RATE_LIMIT_ADMIN_REQUESTS_PER_MINUTE":    "1",
			"RATE_LIMIT_ADMIN_BURST_SIZE":             "1",
			backoffPolicy:                             fixed,
		}),
	}
	// durable syncs every commit, which a topic with deadlines needs.
	durable = &Profile{
		Name:        "durable",
		createBatch: 100, resultBatch: 100, claimBatch: 10,
		bodyBytes: 1 << 20, delaySeconds: 30 * 24 * 3600, leaseSeconds: 12 * 3600,
		durable: true,
		env:     quiet,
	}
)

// halves and quarters cut the store into shards. The limits of quarters are those of a
// sequence that reaches them, and count over all shards.
var (
	halves = &Profile{
		Name:        "halves",
		createBatch: 100, resultBatch: 100, claimBatch: 10,
		bodyBytes: 1 << 20, delaySeconds: 30 * 24 * 3600, leaseSeconds: 12 * 3600,
		shards: 2, env: quiet,
	}
	quarters = &Profile{
		Name:        "quarters",
		createBatch: 8, resultBatch: 8, claimBatch: 6,
		bodyBytes: 1 << 20, delaySeconds: 30 * 24 * 3600, leaseSeconds: 12 * 3600,
		shards: 4,
		env: with(quiet, map[string]string{
			"LIMITS_MAX_CREATE_BATCH":     "8",
			"LIMITS_MAX_RESULT_BATCH":     "8",
			"LIMITS_MAX_CLAIM_BATCH":      "6",
			"LIMITS_TENANT_MAX_IN_FLIGHT": "7",
			"LIMITS_MAX_QUEUED_PER_QUEUE": "12",
			"MAX_ATTEMPTS_DEFAULT":        "2",
		}),
	}
)

// streamed has the settings of ordinary, in which no producer is ever told to try again
// later: a client would do that by itself.
var streamed = &Profile{
	Name:        "streamed",
	createBatch: 100, resultBatch: 100, claimBatch: 10,
	bodyBytes: 1 << 20, delaySeconds: 30 * 24 * 3600, leaseSeconds: 12 * 3600,
	streams: true, env: quiet,
}

// streamedHalves has producers on streams, whose batches are spread over two shards.
var streamedHalves = &Profile{
	Name:        "streamedhalves",
	createBatch: 100, resultBatch: 100, claimBatch: 10,
	bodyBytes: 1 << 20, delaySeconds: 30 * 24 * 3600, leaseSeconds: 12 * 3600,
	shards: 2, streams: true, env: quiet,
}

func with(env, more map[string]string) map[string]string {
	all := maps.Clone(env)
	maps.Copy(all, more)
	return all
}

// ProfileNamed returns the profile with a name, or nil.
func ProfileNamed(name string) *Profile {
	for _, p := range []*Profile{ordinary, tight, rated, durable, halves, quarters, streamed, streamedHalves, timed, expiring} {
		if p.Name == name {
			return p
		}
	}
	return nil
}

// timed is the profile of the sequences in which time passes. Whatever a server does by
// itself it does after a second or two.
var timed = &Profile{
	Name:        "timed",
	createBatch: 100, resultBatch: 100, claimBatch: 10,
	bodyBytes: 1 << 20, delaySeconds: 30 * 24 * 3600, leaseSeconds: 12 * 3600,
	slack: 3 * time.Second,
	env: with(quiet, map[string]string{
		backoffPolicy:                         fixed,
		backoffBase:                           "1",
		"DEFAULT_LEASE_SECONDS":               "2",
		"RESULT_WEBHOOK_MAX_ATTEMPTS":         "2",
		"RESULT_WEBHOOK_BASE_BACKOFF_SECONDS": "1",
		"RESULT_WEBHOOK_MAX_BACKOFF_SECONDS":  "1",
	}),
}

// expiring is the same for topics with deadlines. It is a profile of its own because a
// round with many steps would take too long on servers that wait for the disk.
var expiring = &Profile{
	Name:        "expiring",
	createBatch: 100, resultBatch: 100, claimBatch: 10,
	bodyBytes: 1 << 20, delaySeconds: 30 * 24 * 3600, leaseSeconds: 12 * 3600,
	durable: true, slack: timed.slack, env: timed.env,
}
