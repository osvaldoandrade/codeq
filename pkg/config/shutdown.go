package config

import (
	"cmp"
	"fmt"
	"time"
)

const (
	// DefaultGracePeriodSeconds is how long a server may take to stop.
	DefaultGracePeriodSeconds = 30

	maxGracePeriodSeconds = 60 * 60
)

// ShutdownConfig sets how a server stops (docs/cluster-operations.md, "Stop a
// node").
type ShutdownConfig struct {
	// GracePeriodSeconds bounds all of it, from the first SIGTERM or SIGINT to the
	// end of the process (default 30). Within it the workers on the streams report
	// what they have in progress, another node takes the shards over, the requests in
	// flight end and the stores close. A last sync of the stores that the disk does
	// not answer takes two seconds more. Whatever sends the signal has to wait at
	// least five seconds longer before it kills the process. Zero means the default.
	// Env SHUTDOWN_GRACE_PERIOD_SECONDS.
	GracePeriodSeconds int `yaml:"gracePeriodSeconds"`
}

// OrDefaults returns the settings with the default in place of every zero. The
// server uses it, so a Config built in code has a grace period too.
func (s ShutdownConfig) OrDefaults() ShutdownConfig {
	return ShutdownConfig{GracePeriodSeconds: cmp.Or(s.GracePeriodSeconds, DefaultGracePeriodSeconds)}
}

// GracePeriod returns how long the server may take to stop.
func (s ShutdownConfig) GracePeriod() time.Duration {
	return time.Duration(s.OrDefaults().GracePeriodSeconds) * time.Second
}

func applyShutdownEnv(env *environment, c *Config) {
	env.integer(&c.Shutdown.GracePeriodSeconds, "SHUTDOWN_GRACE_PERIOD_SECONDS")
}

func applyShutdownDefaults(c *Config) { c.Shutdown = c.Shutdown.OrDefaults() }

func validateShutdown(c *Config) []error {
	if seconds := c.Shutdown.OrDefaults().GracePeriodSeconds; seconds < 1 || seconds > maxGracePeriodSeconds {
		return []error{&ValueError{Key: "shutdown.gracePeriodSeconds", Problem: fmt.Sprintf("must be within [1, %d]", maxGracePeriodSeconds)}}
	}
	return nil
}
