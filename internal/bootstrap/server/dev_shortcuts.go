package server

import (
	"log/slog"

	"github.com/osvaldoandrade/codeq/pkg/config"
)

// warnDevelopmentShortcuts logs one warning for each development shortcut
// that is on. A shortcut widens access and is never on by default (ADR 0018
// rule 7); the warning puts it in the log of every start, where an operator
// who did not mean to ship it will see it.
func warnDevelopmentShortcuts(logger *slog.Logger, cfg *config.Config) {
	if cfg.DevAllowRoleHeader {
		logger.Warn("devAllowRoleHeader is on: a request whose token carries no role takes its role from the X-Role header, "+
			"so any producer token can act as an administrator of its tenant. Use it only in development",
			"event", "codeq_dev_shortcut_enabled", "setting", "devAllowRoleHeader")
	}
}
