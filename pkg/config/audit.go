package config

import (
	"cmp"
	"fmt"
	"math"
)

// DefaultAuditRetentionSeconds is 90 days.
const DefaultAuditRetentionSeconds = 90 * 24 * 60 * 60

// AuditConfig sets how the audit trail of administrative actions is kept
// (docs/audit.md).
type AuditConfig struct {
	// RetentionSeconds is how long a record is kept (default 90 days). Older
	// ones are removed in the background, a few at a time. Zero means the
	// default: there is no setting that keeps the records for good.
	// Env AUDIT_RETENTION_SECONDS.
	RetentionSeconds int `yaml:"retentionSeconds"`
}

// OrDefaults returns the settings with the default in place of every zero. The
// server uses it, so a Config built in code has a retention too.
func (a AuditConfig) OrDefaults() AuditConfig {
	return AuditConfig{RetentionSeconds: cmp.Or(a.RetentionSeconds, DefaultAuditRetentionSeconds)}
}

func applyAuditEnv(env *environment, c *Config) {
	env.integer(&c.Audit.RetentionSeconds, "AUDIT_RETENTION_SECONDS")
}

func applyAuditDefaults(c *Config) { c.Audit = c.Audit.OrDefaults() }

func validateAudit(c *Config) []error {
	if seconds := c.Audit.OrDefaults().RetentionSeconds; seconds < 1 || seconds > math.MaxInt32 {
		return []error{&ValueError{Key: "audit.retentionSeconds", Problem: fmt.Sprintf("must be within [1, %d]", math.MaxInt32)}}
	}
	return nil
}
