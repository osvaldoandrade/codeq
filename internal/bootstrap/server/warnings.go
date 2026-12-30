package server

import (
	"log/slog"

	"github.com/osvaldoandrade/codeq/pkg/config"
)

// warnAboutSettings logs one warning for each rate limit that limits nothing
// because one of its numbers is missing. It runs first, so an operator reads it
// even when a later step of the start fails.
func warnAboutSettings(logger *slog.Logger, cfg *config.Config) {
	for _, limit := range cfg.RateLimit.Incomplete() {
		logger.Warn(limit.Error(), "event", "codeq_rate_limit_incomplete", "setting", limit.Key)
	}
}
