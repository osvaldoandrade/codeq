package server

import (
	"log/slog"

	"github.com/osvaldoandrade/codeq/pkg/config"
)

// warnAboutSettings logs one warning for each setting that the configuration
// should lose, and for each rate limit that limits nothing because one of its
// numbers is missing. It runs first, so an operator reads it even when a later
// step of the start fails.
func warnAboutSettings(logger *slog.Logger, cfg *config.Config) {
	for _, d := range cfg.Deprecations() {
		logger.Warn(d.Message, "event", "codeq_deprecated_setting", "setting", d.Setting)
	}
	for _, limit := range cfg.RateLimit.Incomplete() {
		logger.Warn(limit.Error(), "event", "codeq_rate_limit_incomplete", "setting", limit.Key)
	}
}
