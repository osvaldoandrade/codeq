package config

import (
	"cmp"
	"fmt"
)

const (
	// DefaultMaxSeries is metrics.maxSeries when it is not set.
	DefaultMaxSeries = 2000
	// DefaultSampleIntervalSeconds is metrics.sampleIntervalSeconds when it is not
	// set.
	DefaultSampleIntervalSeconds = 15
)

// The highest values of the settings.
const (
	highestMaxSeries             = 1_000_000
	highestSampleIntervalSeconds = 3600
)

// MetricsConfig holds the settings of the metrics (docs/observability.md).
type MetricsConfig struct {
	// MaxSeries is how many commands have series of their own, and how many
	// topics (default 2000). Clients make up commands, and a series stays in the
	// memory of the server and of Prometheus. What comes later counts together,
	// under "_other". With TenantLabel it is also how many queues have gauges of
	// their own. Env METRICS_MAX_SERIES.
	MaxSeries int `yaml:"maxSeries"`
	// TenantLabel gives the gauges of the queues the label tenant (default false).
	// Whoever can read the metrics sees the tenants then. Env METRICS_TENANT_LABEL.
	TenantLabel bool `yaml:"tenantLabel"`
	// SampleIntervalSeconds is how often a node looks at the queues it leads for
	// their gauges (default 15). Env METRICS_SAMPLE_INTERVAL_SECONDS.
	SampleIntervalSeconds int `yaml:"sampleIntervalSeconds"`
}

// OrDefaults returns the settings with the default in place of every one that is
// not set. The server uses it, so a Config built in code has them too.
func (m MetricsConfig) OrDefaults() MetricsConfig {
	m.MaxSeries = cmp.Or(m.MaxSeries, DefaultMaxSeries)
	m.SampleIntervalSeconds = cmp.Or(m.SampleIntervalSeconds, DefaultSampleIntervalSeconds)
	return m
}

func applyMetricsEnv(env *environment, c *Config) {
	env.integer(&c.Metrics.MaxSeries, "METRICS_MAX_SERIES")
	env.boolean(&c.Metrics.TenantLabel, "METRICS_TENANT_LABEL")
	env.integer(&c.Metrics.SampleIntervalSeconds, "METRICS_SAMPLE_INTERVAL_SECONDS")
}

func applyMetricsDefaults(c *Config) { c.Metrics = c.Metrics.OrDefaults() }

func validateMetrics(c *Config) []error {
	settings := c.Metrics.OrDefaults()
	var problems []error
	for _, s := range []struct {
		key            string
		value, highest int
	}{
		{"metrics.maxSeries", settings.MaxSeries, highestMaxSeries},
		{"metrics.sampleIntervalSeconds", settings.SampleIntervalSeconds, highestSampleIntervalSeconds},
	} {
		if s.value < 1 || s.value > s.highest {
			problems = append(problems, &ValueError{Key: s.key, Problem: fmt.Sprintf("must be within [1, %d]", s.highest)})
		}
	}
	return problems
}
