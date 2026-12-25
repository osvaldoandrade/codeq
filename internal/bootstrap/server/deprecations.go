package server

import (
	"log/slog"

	"github.com/osvaldoandrade/codeq/pkg/config"
)

// warnDeprecatedSettings logs one warning for each deprecated setting in use.
// It runs first, so an operator reads it even when a later step of the start
// fails.
func warnDeprecatedSettings(logger *slog.Logger, cfg *config.Config) {
	for _, d := range cfg.Deprecations() {
		logger.Warn(d.Setting+" is deprecated: "+d.Message, "event", "codeq_deprecated_setting", "setting", d.Setting)
	}
}
