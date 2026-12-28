package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	auditapp "github.com/osvaldoandrade/codeq/internal/application/audit"
	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/readiness"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/drain"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// Each part of a stop has some time left, however short the grace period is.
func TestTheTimesOfAStop(t *testing.T) {
	began := time.Now()
	for seconds, want := range map[int][4]time.Duration{
		config.DefaultGracePeriodSeconds: {15 * time.Second, 17 * time.Second, 21 * time.Second, 25 * time.Second},
		600:                              {585 * time.Second, 587 * time.Second, 591 * time.Second, 595 * time.Second},
		6:                                {3 * time.Second, 3400 * time.Millisecond, 4200 * time.Millisecond, 5 * time.Second},
	} {
		grace := time.Duration(seconds) * time.Second
		until := deadlinesOf(began, grace)
		for i, at := range []time.Time{until.workers, until.producers, until.handover, until.requests} {
			if got := at.Sub(began); got != want[i] {
				t.Errorf("part %d of a stop in %s ends after %s, want %s", i, grace, got, want[i])
			}
		}
		if until.end.Sub(began) != grace {
			t.Errorf("a stop in %s ends after %s", grace, until.end.Sub(began))
		}
	}
}

// The clients on the streams hear how long they have. The producers leave after the workers,
// and get some time also when the workers have used up theirs.
func TestTheTimesOfTheStreams(t *testing.T) {
	for name, tc := range map[string]struct {
		since              time.Duration // since when the node stops
		workers, producers int32
	}{
		"the node has just been told to stop": {0, 15, 5},
		"the workers had their time":          {15 * time.Second, 0, 2},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				workers, producers := &grpcServerHandle{notice: drain.NewNotice()}, &grpcServerHandle{notice: drain.NewNotice()}
				s := &stopping{
					nodeDrain: &nodeDrain{workers: workers, producers: producers}, ctx: t.Context(),
					until: deadlinesOf(time.Now().Add(-tc.since), 30*time.Second), logger: slog.New(slog.DiscardHandler),
				}
				s.endStreams()
				for server, want := range map[*grpcServerHandle]int32{workers: tc.workers, producers: tc.producers} {
					call, leave := server.notice.Join()
					leave()
					<-call.Given()
					if got := call.GraceSeconds(); got != want {
						t.Errorf("a client hears that it has %d seconds, want %d", got, want)
					}
				}
			})
		})
	}
}

// newLeaving is a runtime with what a stop needs, and without stores.
func newLeaving(t *testing.T, grace time.Duration) *pebbleRuntime {
	t.Helper()
	rt := &pebbleRuntime{logger: slog.New(slog.DiscardHandler), cfg: &config.Config{}}
	rt.cfg.Shutdown.GracePeriodSeconds = int(grace.Seconds())
	rt.bgCtx, rt.bgCancel = context.WithCancel(t.Context())
	rt.claims, rt.endClaims = context.WithCancel(t.Context())
	rt.passedOn, rt.endPassedOn = context.WithCancel(t.Context())
	rt.callbacks, rt.endCallbacks = context.WithCancel(t.Context())
	return rt
}

// Whatever hangs, the process ends: when the grace period is over, and two seconds after
// a second signal. It says that it has not closed its stores then.
func TestAStopThatHangs(t *testing.T) {
	const grace = 30 * time.Second
	for name, tc := range map[string]struct {
		loop, receiver, stores bool          // what hangs
		broken                 bool          // the node cannot go on
		signal                 time.Duration // when the second one comes, 0 is never
		took                   time.Duration
	}{
		"nothing": {},
		// It gets half of the time that is left until the handover has to end.
		"a loop": {loop: true, took: 10500 * time.Millisecond},
		// The stores do not close before the loop has ended that waits for the receiver.
		"the receiver of a callback":                    {receiver: true, took: 10500 * time.Millisecond},
		"the receiver of a callback, and somebody asks": {receiver: true, signal: 3 * time.Second, took: 3 * time.Second},
		"the same on a node that cannot go on":          {receiver: true, broken: true, signal: 3 * time.Second, took: 3 * time.Second},
		"the stores":                                    {stores: true, took: grace},
		"the stores, and somebody asks":                 {stores: true, signal: 3 * time.Second, took: 3*time.Second + hurryTime},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				over := make(chan struct{})
				defer close(over)
				wait := func(hangs bool) {
					if hangs {
						<-over
					}
				}
				rt := newLeaving(t, grace)
				rt.background(func(context.Context) func() {
					return func() {
						wait(tc.loop)
						if tc.receiver {
							<-rt.callbacks.Done()
						}
					}
				})
				ctx, signal := context.WithCancel(t.Context())
				defer signal()
				if tc.signal > 0 {
					time.AfterFunc(tc.signal, signal)
				}
				node := &nodeDrain{
					rt: rt, ready: readiness.New(rt.logger), balancer: balancerTime,
					close: func(context.Context) error {
						if tc.receiver {
							rt.stopLoops()
						}
						wait(tc.stores)
						return nil
					},
				}
				stop := node.run
				if tc.broken {
					stop = (&Application{drain: node}).Shutdown
				}
				began := time.Now()
				err := stop(ctx, &http.Server{}, "a test")
				if took := time.Since(began); took != tc.took {
					t.Errorf("the stop took %s, want %s", took, tc.took)
				}
				var unfinished *UnfinishedStopError
				if errors.As(err, &unfinished) != tc.stores || tc.stores && (unfinished.After != tc.took || !strings.Contains(err.Error(), "within "+tc.took.String())) {
					t.Errorf("the stop ended with %v", err)
				}
				if rt.claims.Err() == nil || rt.passedOn.Err() == nil || rt.bgCtx.Err() == nil {
					t.Error("the node went on with its claims or its background work")
				}
			})
		})
	}
}

// Only the leader can write the record that an administrative action leaves, so a node
// waits for the ones under way before it gives its shards away. It has to stop all the same.
func TestAStopWaitsForAdministrativeActions(t *testing.T) {
	for name, tc := range map[string]struct {
		takes, signal, waits time.Duration
	}{
		"none":                          {},
		"a purge":                       {takes: 2 * time.Second, waits: 2 * time.Second},
		"a node that is added":          {takes: 10 * time.Minute, waits: actionTime},
		"a node, and somebody is hasty": {takes: 10 * time.Minute, signal: time.Second, waits: time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				trail := auditapp.NewTrail(nil, func() bool { return false }, time.Now, slog.New(slog.DiscardHandler))
				if tc.takes > 0 {
					action := trail.Open(audit.Subject{Action: audit.QueuePurge})
					time.AfterFunc(tc.takes, func() { trail.Finish(context.Background(), action, audit.Answer{}) })
				}
				ctx, signal := context.WithCancel(t.Context())
				defer signal()
				if tc.signal > 0 {
					time.AfterFunc(tc.signal, signal)
				}
				began := time.Now()
				s := &stopping{nodeDrain: &nodeDrain{trail: trail}, ctx: ctx, until: deadlinesOf(began, 30*time.Second), logger: slog.New(slog.DiscardHandler)}
				s.awaitActions()
				if waited := time.Since(began); waited != tc.waits {
					t.Errorf("the node waited for %s, want %s", waited, tc.waits)
				}
			})
		})
	}
}
