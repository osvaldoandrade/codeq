package services

import (
	"log/slog"
	"maps"
	"sync"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// This file holds one deprecated rule: a claim without commands under a grant
// that holds the wildcard is for the two commands below. v0.7.0 removes it. A
// claim that names no command is then for the ones that its grant lists, and
// invalid_request when it lists none.

// claimWithoutCommandsEvery is how often the log repeats that one tenant claims
// without commands.
const claimWithoutCommandsEvery = time.Hour

// WithLogger sets where the scheduler writes its warnings. Without it they go to
// slog.Default().
func WithLogger(logger *slog.Logger) SchedulerOption {
	return func(s *schedulerService) { s.withoutCommands.logger = logger }
}

// claimCommands returns the commands of a claim. Where a request has none, the
// transports put the ones that its grant lists, unless the grant holds the
// wildcard.
func (s *schedulerService) claimCommands(commands []domain.Command, workerID, tenantID string) []domain.Command {
	if len(commands) > 0 {
		return commands
	}
	s.withoutCommands.log(workerID, tenantID, s.now())
	return []domain.Command{domain.CmdGenerateMaster, domain.CmdGenerateCreative}
}

// claimNotice tells the operator which tenants claim without commands. The
// zero value writes to slog.Default().
type claimNotice struct {
	logger *slog.Logger

	mu    sync.Mutex
	last  map[string]time.Time
	swept time.Time
}

func (n *claimNotice) log(workerID, tenantID string, now time.Time) {
	if !n.due(tenantID, now) {
		return
	}
	logger := n.logger
	if logger == nil {
		logger = slog.Default()
	}
	logger.Warn("a claim without commands is for GENERATE_MASTER and GENERATE_CREATIVE only until v0.7.0; name the commands in the claim, see docs/security/scopes.md",
		"event", "codeq_deprecated_claim", "tenantId", tenantID, "workerId", workerID)
}

// due lets each tenant through once in every claimWithoutCommandsEvery.
func (n *claimNotice) due(tenantID string, now time.Time) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if last, seen := n.last[tenantID]; seen && now.Sub(last) < claimWithoutCommandsEvery {
		return false
	}
	// An entry older than the interval decides nothing. Dropping those once an
	// interval keeps only the tenants logged lately.
	if now.Sub(n.swept) >= claimWithoutCommandsEvery {
		maps.DeleteFunc(n.last, func(_ string, at time.Time) bool { return now.Sub(at) >= claimWithoutCommandsEvery })
		n.swept = now
	}
	if n.last == nil {
		n.last = map[string]time.Time{}
	}
	n.last[tenantID] = now
	return true
}
