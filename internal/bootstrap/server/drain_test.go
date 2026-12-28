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

	"github.com/osvaldoandrade/codeq/internal/readiness"
	"github.com/osvaldoandrade/codeq/pkg/config"
)

// Each part of a stop has some time left, however short the grace period is.
func TestTheTimesOfAStop(t *testing.T) {
	began := time.Now()
	for seconds, want := range map[int][3]time.Duration{
		config.DefaultGracePeriodSeconds: {15 * time.Second, 20 * time.Second, 25 * time.Second},
		600:                              {585 * time.Second, 590 * time.Second, 595 * time.Second},
		6:                                {3 * time.Second, 4 * time.Second, 5 * time.Second},
	} {
		grace := time.Duration(seconds) * time.Second
		until := deadlinesOf(began, grace)
		for i, at := range []time.Time{until.streams, until.handover, until.requests} {
			if got := at.Sub(began); got != want[i] {
				t.Errorf("part %d of a stop in %s ends after %s, want %s", i, grace, got, want[i])
			}
		}
		if until.end.Sub(began) != grace {
			t.Errorf("a stop in %s ends after %s", grace, until.end.Sub(began))
		}
	}
}

// Whatever hangs, the process ends: when the grace period is over, and two seconds after
// a second signal. It says that it has not closed its stores then.
func TestAStopThatHangs(t *testing.T) {
	const grace = 30 * time.Second
	for name, tc := range map[string]struct {
		loop, stores bool          // what hangs
		signal       time.Duration // when the second one comes, 0 is never
		took         time.Duration
	}{
		"nothing": {},
		// It gets half of the time that is left until the handover has to end.
		"a loop":                        {loop: true, took: 10 * time.Second},
		"the stores":                    {stores: true, took: grace},
		"the stores, and somebody asks": {stores: true, signal: 3 * time.Second, took: 3*time.Second + hurryTime},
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
				rt := &pebbleRuntime{logger: slog.New(slog.DiscardHandler), cfg: &config.Config{}}
				rt.cfg.Shutdown.GracePeriodSeconds = int(grace.Seconds())
				rt.bgCtx, rt.bgCancel = context.WithCancel(t.Context())
				rt.claims, rt.endClaims = context.WithCancel(t.Context())
				rt.passedOn, rt.endPassedOn = context.WithCancel(t.Context())
				rt.background(func(context.Context) func() { return func() { wait(tc.loop) } })
				ctx, signal := context.WithCancel(t.Context())
				defer signal()
				if tc.signal > 0 {
					time.AfterFunc(tc.signal, signal)
				}
				node := &nodeDrain{
					rt: rt, ready: readiness.New(rt.logger), balancer: balancerTime,
					close: func(context.Context) error { wait(tc.stores); return nil },
				}
				began := time.Now()
				err := node.run(ctx, &http.Server{}, "a test")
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
