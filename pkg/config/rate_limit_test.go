package config

import (
	"slices"
	"testing"
)

// TestRateLimitsFromYAMLAndEnvironment: a variable overrides one number and
// leaves the other one of its bucket.
func TestRateLimitsFromYAMLAndEnvironment(t *testing.T) {
	path := writeConfig(t, `
rateLimit:
  producer: {requestsPerMinute: 1000, burstSize: 100}
  worker: {requestsPerMinute: 500, burstSize: -1}
`)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := (RateLimitConfig{Producer: RateLimitBucketConfig{1000, 100}, Worker: RateLimitBucketConfig{500, 0}}); cfg.RateLimit != want {
		t.Errorf("rate limits = %+v, want %+v", cfg.RateLimit, want)
	}

	t.Setenv("RATE_LIMIT_PRODUCER_REQUESTS_PER_MINUTE", "6000")
	t.Setenv("RATE_LIMIT_WORKER_BURST_SIZE", "50")
	t.Setenv("RATE_LIMIT_WEBHOOK_REQUESTS_PER_MINUTE", "7")
	t.Setenv("RATE_LIMIT_WEBHOOK_BURST_SIZE", "8")
	t.Setenv("RATE_LIMIT_ADMIN_REQUESTS_PER_MINUTE", "9")
	t.Setenv("RATE_LIMIT_ADMIN_BURST_SIZE", "10")
	if cfg, err = LoadConfig(path); err != nil {
		t.Fatal(err)
	}
	if want := (RateLimitConfig{
		Producer: RateLimitBucketConfig{6000, 100}, Worker: RateLimitBucketConfig{500, 50},
		Webhook: RateLimitBucketConfig{7, 8}, Admin: RateLimitBucketConfig{9, 10},
	}); cfg.RateLimit != want {
		t.Errorf("rate limits from the environment = %+v, want %+v", cfg.RateLimit, want)
	}
}

// TestIncompleteRateLimits: a bucket without one of its numbers bounds nothing,
// so it is named. One with both, and one with neither, is not.
func TestIncompleteRateLimits(t *testing.T) {
	limits := RateLimitConfig{
		Producer: RateLimitBucketConfig{RequestsPerMinute: 600},
		Worker:   RateLimitBucketConfig{RequestsPerMinute: 600, BurstSize: 10},
		Webhook:  RateLimitBucketConfig{BurstSize: 10},
	}
	var named []string
	for _, limit := range limits.Incomplete() {
		named = append(named, limit.Key)
	}
	if want := []string{"rateLimit.producer", "rateLimit.webhook"}; !slices.Equal(named, want) {
		t.Errorf("incomplete: %v, want %v", named, want)
	}
}
