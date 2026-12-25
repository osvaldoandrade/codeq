package server

import (
	"context"
	"log/slog"
	"testing"

	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
)

// newStoppable is a runtime with the stores of some shards and nothing else. The
// stores close with it.
func newStoppable(t *testing.T, shards int) *pebbleRuntime {
	t.Helper()
	rt := &pebbleRuntime{logger: slog.New(slog.DiscardHandler), limiter: ratelimit.NewInMemoryLimiter()}
	rt.bgCtx, rt.bgCancel = context.WithCancel(context.Background())
	for range shards {
		db, err := pebblestore.Open(pebblestore.Options{Path: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		rt.dbs = append(rt.dbs, db)
	}
	return rt
}

// TestShutdownWaitsForTheReapers: a walk through the finished tasks takes
// seconds, and reading a closed store is a panic. So the reapers are told to
// stop, and every store is open until the last of them has.
func TestShutdownWaitsForTheReapers(t *testing.T) {
	for name, stop := range map[string]func(*pebbleRuntime){
		"shutdown":                func(rt *pebbleRuntime) { _ = rt.shutdown(context.Background(), nil, nil) },
		"a start that has failed": (*pebbleRuntime).closeAfterFailure,
	} {
		t.Run(name, func(t *testing.T) {
			rt := newStoppable(t, 2)
			waited := 0
			for range rt.dbs {
				rt.reapers = append(rt.reapers, func() {
					waited++
					if rt.bgCtx.Err() == nil {
						t.Error("the reaper was not told to stop")
					}
					for i, db := range rt.dbs {
						if err := db.Health(context.Background()); err != nil {
							t.Errorf("store %d while a reaper still runs: %v", i, err)
						}
					}
				})
			}
			stop(rt)
			if waited != len(rt.dbs) {
				t.Errorf("waited for %d reapers of %d", waited, len(rt.dbs))
			}
			for i, db := range rt.dbs {
				if db.Health(context.Background()) == nil {
					t.Errorf("store %d is still open", i)
				}
			}
		})
	}
}
