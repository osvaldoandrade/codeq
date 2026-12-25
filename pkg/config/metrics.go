package config

import (
	"cmp"
	"fmt"
)

// DefaultMaxSeries is metrics.maxSeries when it is not set.
const DefaultMaxSeries = 2000

const highestMaxSeries = 1_000_000

// MetricsConfig holds the settings of the metrics (docs/observability.md).
type MetricsConfig struct {
	// MaxSeries is how many commands have series of their own (default 2000).
	// Clients make up commands, and a series stays in the memory of the server
	// and of Prometheus. The commands that come later count together, under
	// "_other". Env METRICS_MAX_SERIES.
	MaxSeries int `yaml:"maxSeries"`
}

// OrDefaults returns the settings with the default in place of every one that is
// not set. The server uses it, so a Config built in code has them too.
func (m MetricsConfig) OrDefaults() MetricsConfig {
	m.MaxSeries = cmp.Or(m.MaxSeries, DefaultMaxSeries)
	return m
}

func applyMetricsEnv(env *environment, c *Config) {
	env.integer(&c.Metrics.MaxSeries, "METRICS_MAX_SERIES")
}

func applyMetricsDefaults(c *Config) { c.Metrics = c.Metrics.OrDefaults() }

func validateMetrics(c *Config) []error {
	if n := c.Metrics.OrDefaults().MaxSeries; n < 1 || n > highestMaxSeries {
		return []error{&ValueError{Key: "metrics.maxSeries", Problem: fmt.Sprintf("must be within [1, %d]", highestMaxSeries)}}
	}
	return nil
}
