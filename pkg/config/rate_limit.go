package config

// RateLimitConfig bounds how many requests come in a time (docs/limits.md).
// Producer, Worker and Admin hold for one tenant, whatever token it uses, over
// HTTP and on the streams together. Webhook holds for one URL.
type RateLimitConfig struct {
	// Producer bounds the creates. Env RATE_LIMIT_PRODUCER_REQUESTS_PER_MINUTE
	// and RATE_LIMIT_PRODUCER_BURST_SIZE.
	Producer RateLimitBucketConfig `yaml:"producer"`
	// Worker bounds the claims, and a Ready of a worker stream is one.
	// Env RATE_LIMIT_WORKER_REQUESTS_PER_MINUTE and
	// RATE_LIMIT_WORKER_BURST_SIZE.
	Worker RateLimitBucketConfig `yaml:"worker"`
	// Webhook bounds the deliveries of webhooks.
	// Env RATE_LIMIT_WEBHOOK_REQUESTS_PER_MINUTE and
	// RATE_LIMIT_WEBHOOK_BURST_SIZE.
	Webhook RateLimitBucketConfig `yaml:"webhook"`
	// Admin bounds the cleanups of expired tasks.
	// Env RATE_LIMIT_ADMIN_REQUESTS_PER_MINUTE and RATE_LIMIT_ADMIN_BURST_SIZE.
	Admin RateLimitBucketConfig `yaml:"admin"`
}

// RateLimitBucketConfig lets BurstSize requests come at once and
// RequestsPerMinute after that. It bounds nothing until both are set.
type RateLimitBucketConfig struct {
	RequestsPerMinute int `yaml:"requestsPerMinute"`
	BurstSize         int `yaml:"burstSize"`
}

// each calls do with every bucket and its key.
func (r *RateLimitConfig) each(do func(key string, bucket *RateLimitBucketConfig)) {
	do("rateLimit.producer", &r.Producer)
	do("rateLimit.worker", &r.Worker)
	do("rateLimit.webhook", &r.Webhook)
	do("rateLimit.admin", &r.Admin)
}

// Incomplete names the buckets with only one of their two numbers. That is no
// error, but such a bucket bounds nothing. The server logs a warning for each
// one when it starts, and codeq-server --validate prints it.
func (r RateLimitConfig) Incomplete() []*ValueError {
	var incomplete []*ValueError
	r.each(func(key string, bucket *RateLimitBucketConfig) {
		if (bucket.RequestsPerMinute > 0) != (bucket.BurstSize > 0) {
			incomplete = append(incomplete, &ValueError{Key: key, Problem: "limits nothing: it needs requestsPerMinute and burstSize, both above 0"})
		}
	})
	return incomplete
}

// applyRateLimitEnv reads the overrides of the rate limits.
func applyRateLimitEnv(env *environment, c *Config) {
	env.integer(&c.RateLimit.Producer.RequestsPerMinute, "RATE_LIMIT_PRODUCER_REQUESTS_PER_MINUTE")
	env.integer(&c.RateLimit.Producer.BurstSize, "RATE_LIMIT_PRODUCER_BURST_SIZE")
	env.integer(&c.RateLimit.Worker.RequestsPerMinute, "RATE_LIMIT_WORKER_REQUESTS_PER_MINUTE")
	env.integer(&c.RateLimit.Worker.BurstSize, "RATE_LIMIT_WORKER_BURST_SIZE")
	env.integer(&c.RateLimit.Webhook.RequestsPerMinute, "RATE_LIMIT_WEBHOOK_REQUESTS_PER_MINUTE")
	env.integer(&c.RateLimit.Webhook.BurstSize, "RATE_LIMIT_WEBHOOK_BURST_SIZE")
	env.integer(&c.RateLimit.Admin.RequestsPerMinute, "RATE_LIMIT_ADMIN_REQUESTS_PER_MINUTE")
	env.integer(&c.RateLimit.Admin.BurstSize, "RATE_LIMIT_ADMIN_BURST_SIZE")
}

// applyRateLimitDefaults turns a negative number into zero: the rate limits are
// off unless they are set.
func applyRateLimitDefaults(c *Config) {
	c.RateLimit.each(func(_ string, bucket *RateLimitBucketConfig) {
		bucket.RequestsPerMinute = max(bucket.RequestsPerMinute, 0)
		bucket.BurstSize = max(bucket.BurstSize, 0)
	})
}
