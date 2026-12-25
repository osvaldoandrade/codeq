package schedules

import (
	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// While a cluster is upgraded from v0.6, a node of that release may lead. It
// drops the fields it does not know when it writes a schedule, and it can
// neither fire the day 7 of a cron rule nor serve a name longer than its limit.
// So nothing that needs v0.7 is stored until every node runs it.

// olderNameLength is the longest schedule name a node of v0.6 serves.
const olderNameLength = 63

// newerPart names the first part of a schedule that a node of v0.6 does not
// know, or returns "".
func newerPart(name string, spec schedule.Spec) string {
	switch {
	case spec.JitterSeconds != 0:
		return "jitterSeconds"
	case spec.CatchUp != nil:
		return "catchUp"
	case spec.Overlap != "":
		return "overlap"
	case len(name) > olderNameLength:
		return "a name of more than 63 characters"
	case sundayAsZero(spec.Cron) != spec.Cron:
		return "the day of the week 7"
	default:
		return ""
	}
}

// RunAvailable returns nil while schedules can be run by hand, and otherwise the
// error of every Run. The node that gets the request asks before it sends it to
// the leader: a leader of v0.6 does not have the route.
func (s *Service) RunAvailable() error { return s.requireUpgraded("a manual run") }

// requireUpgraded is the answer to a request that uses part, something of
// schedules a node of v0.6 does not know: nil once no such node is left in the
// cluster. An empty part needs nothing.
func (s *Service) requireUpgraded(part string) error {
	if part == "" {
		return nil
	}
	if err := s.upgraded(); err != nil {
		return domain.ErrFeatureUnavailable.Withf("%s is not available yet: %s", part, err)
	}
	return nil
}
