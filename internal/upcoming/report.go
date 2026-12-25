package upcoming

import (
	"log/slog"
	"maps"
	"sync"
	"time"

	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
)

// logInterval is how often one kind is logged for one tenant. The counter
// counts every refusal.
const logInterval = time.Minute

// logged limits the log lines of the whole process: a tenant that goes over
// one limit on HTTP and on a stream gets one line.
var logged = limiter{now: time.Now, last: map[limiterKey]time.Time{}}

func init() {
	// The counter exists from the start, so that zero means "none so far"
	// and not "not measured".
	for _, kind := range []string{KindBody, KindBatch, KindDelay, KindLease, KindCommand} {
		metrics.UpcomingRefusalTotal.WithLabelValues(kind)
	}
}

// Report counts each refusal and logs it, at most once a minute for one kind
// and tenant. It ignores the zero Refusal. route is the template of the HTTP
// route or the name of the stream. The line never holds a payload or a token.
func Report(logger *slog.Logger, route, tenantID string, refusals ...Refusal) {
	for _, r := range refusals {
		if r.Kind == "" {
			continue
		}
		metrics.UpcomingRefusalTotal.WithLabelValues(r.Kind).Inc()
		if !logged.allow(limiterKey{kind: r.Kind, tenantID: tenantID}) {
			continue
		}
		if logger == nil {
			logger = slog.Default()
		}
		logger.Warn("v0.6.0 will refuse this request, see UPGRADING.md",
			"event", "codeq_upcoming_refusal",
			"kind", r.Kind,
			"route", route,
			"tenantId", tenantID,
			"value", r.Value,
			"limit", r.Limit)
	}
}

type limiterKey struct{ kind, tenantID string }

// limiter lets each key through once in every logInterval.
type limiter struct {
	now func() time.Time

	mu    sync.Mutex
	last  map[limiterKey]time.Time
	swept time.Time
}

func (l *limiter) allow(key limiterKey) bool {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if last, ok := l.last[key]; ok && now.Sub(last) < logInterval {
		return false
	}
	// An entry older than the interval decides nothing. Dropping those once
	// an interval keeps only the tenants logged lately.
	if now.Sub(l.swept) >= logInterval {
		maps.DeleteFunc(l.last, func(_ limiterKey, at time.Time) bool { return now.Sub(at) >= logInterval })
		l.swept = now
	}
	l.last[key] = now
	return true
}
