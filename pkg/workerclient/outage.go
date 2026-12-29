package workerclient

import (
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/internal/remote"
)

// outage is a time in which the claims of a worker fail. The places of a worker
// mostly fail together, and again and again, so an outage is logged when it begins,
// once for every code, and when it is over.
type outage struct {
	log *slog.Logger
	// quiet is how long no claim may have failed for the outage to be over. Every
	// place has asked again in that time. If one good claim were enough, a server
	// that fails every other one would fill the log.
	quiet time.Duration

	mu    sync.Mutex
	count int
	codes []string
	began time.Time
	last  time.Time
	// over ends the outage unless a claim fails before that. It is nil while none has
	// worked.
	over *time.Timer
	// excused is a time until which it is no outage that no node leads.
	excused time.Time
}

// excuse sets excused, when the leader has said that it stops. The zero time is for the
// next leader.
func (o *outage) excuse(until time.Time) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.excused = until
}

// noLeader reports whether err is what a client gets from a node that does not lead, or
// from one that has gone.
func noLeader(err error) bool {
	var gone *remote.Failure
	return errors.Is(err, domain.ErrNotLeader) || errors.As(err, &gone)
}

// failed notes that a claim has failed, or that the server was not reached for one.
func (o *outage) failed(err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if noLeader(err) && time.Now().Before(o.excused) {
		return
	}
	o.stopTimer()
	o.last = time.Now()
	if o.count++; o.count == 1 {
		o.began = o.last
	}
	if code := domain.CodeOf(err); !slices.Contains(o.codes, code) {
		o.codes = append(o.codes, code)
		o.log.Warn("workerclient: no tasks can be claimed, the worker keeps trying", "code", code, "err", err)
	}
}

// worked notes that the server has answered a claim, or accepted a stream.
func (o *outage) worked() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.count > 0 && o.over == nil {
		o.over = time.AfterFunc(o.quiet-time.Since(o.last), o.end)
	}
}

func (o *outage) end() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.over == nil {
		return // a claim has failed in this moment
	}
	o.over = nil
	o.log.Info("workerclient: tasks can be claimed again", "failed", o.count, "lasted", o.last.Sub(o.began).Round(time.Millisecond))
	o.count, o.codes = 0, nil
}

func (o *outage) stopTimer() {
	if o.over != nil {
		o.over.Stop()
		o.over = nil
	}
}

// close lets nothing be logged any more.
func (o *outage) close() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.stopTimer()
}
