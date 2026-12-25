package server

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/pkg/domain"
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

// TestTheFirstStoreIsClosedLast: it holds the topics and the subscriptions. What
// another shard has begun, here the notice of a copied dead letter, may still
// ask for them.
func TestTheFirstStoreIsClosedLast(t *testing.T) {
	const tenant, worker = "tenant-a", "worker-a"
	ctx := context.Background()
	rt := newStoppable(t, 2)
	catalog, shard := rt.dbs[0], rt.dbs[1]
	topics := pebblestore.NewTopicStore(catalog)
	for name, ref := range map[string]string{"render": "render-dlq", "render-dlq": ""} {
		topic, err := queuetopic.New(tenant, name, queuetopic.Policy{PriorityTiers: []int{0}, MaxAttempts: 1, DeadLetterTopicRef: ref}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := topics.Upsert(ctx, topic); err != nil {
			t.Fatal(err)
		}
	}
	shard.SetTopicPolicyReader(topics)
	shard.SetPolicyEnforcement(func() bool { return true })
	repo, err := pebblestore.OpenTaskRepository(shard, time.UTC, topicTestBackoffPolicy, 1, 3)
	if err != nil {
		t.Fatal(err)
	}
	entered, release, health := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	repo.SetRoutedCallback(func(domain.Command, string) {
		close(entered)
		<-release
		health <- catalog.Health(ctx)
	})
	task, err := repo.Enqueue(ctx, "render", `{}`, 0, "", 1, "", "", "", time.Time{}, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if _, held, err := repo.Claim(ctx, worker, []domain.Command{"render"}, 60, 50, 1, tenant); err != nil || !held {
		t.Fatalf("claim: %v, %v", held, err)
	}
	if _, err := repo.Nack(ctx, task.ID, worker, tenant, coretask.Nack{}, coretask.Limits{}); err != nil {
		t.Fatal(err)
	}
	<-entered

	closed := make(chan struct{})
	go func() { rt.closeDBs("close"); close(closed) }()
	select {
	case <-closed:
		t.Fatal("the stores closed while a notice was on its way")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-health; err != nil {
		t.Errorf("the first store while another shard still works: %v", err)
	}
	<-closed
	_ = rt.limiter.Close()
}
