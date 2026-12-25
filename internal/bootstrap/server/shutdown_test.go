package server

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	schedulesapp "github.com/osvaldoandrade/codeq/internal/application/schedules"
	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/worker"
	"github.com/osvaldoandrade/codeq/internal/services"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/testutil/hold"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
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

// newRoutable is newStoppable with one shard and its repositories.
func newRoutable(t *testing.T) *pebbleRuntime {
	t.Helper()
	rt := newStoppable(t, 1)
	rt.cfg, rt.loc, rt.gate = newTopicPebbleConfig(t, ""), time.UTC, clusterversion.NewGate(clusterversion.ScheduleCatalog)
	if err := rt.routeRepositories(); err != nil {
		t.Fatal(err)
	}
	return rt
}

// TestShutdownWaitsForTheLoops: a walk through the finished tasks takes seconds,
// and reading a closed store is a panic. So the loops are told to stop, and
// every store is open until the last of them has.
func TestShutdownWaitsForTheLoops(t *testing.T) {
	for name, stop := range map[string]func(*pebbleRuntime){
		"shutdown":                func(rt *pebbleRuntime) { _ = rt.shutdown(context.Background(), nil, nil) },
		"a start that has failed": (*pebbleRuntime).closeAfterFailure,
	} {
		t.Run(name, func(t *testing.T) {
			rt := newStoppable(t, 2)
			waited := 0
			for range rt.dbs {
				rt.background(func(ctx context.Context) (wait func()) {
					return func() {
						waited++
						if ctx.Err() == nil {
							t.Error("the loop was not told to stop")
						}
						for i, db := range rt.dbs {
							if err := db.Health(context.Background()); err != nil {
								t.Errorf("store %d while a loop still runs: %v", i, err)
							}
						}
					}
				})
			}
			stop(rt)
			if waited != len(rt.dbs) {
				t.Errorf("waited for %d loops of %d", waited, len(rt.dbs))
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

// stopWhileHeld stops the server while the gate holds something in the middle of
// its work, and fails the test when the server does not wait for that.
func stopWhileHeld(t *testing.T, rt *pebbleRuntime, gate *hold.Gate, stop func()) {
	t.Helper()
	wait.Until(t, wait.DefaultTimeout, "work in progress", func() bool { return gate.Waiting() == 1 })
	stopped := make(chan struct{})
	go func() { stop(); close(stopped) }()
	<-rt.bgCtx.Done()
	select {
	case <-stopped:
		// The gate stays closed: a read of the closed store would end the whole
		// test run.
		t.Fatal("the server has stopped in the middle of work")
	case <-time.After(100 * time.Millisecond):
	}
	gate.Open()
	<-stopped
}

// heldNotifier holds whoever announces a task.
type heldNotifier struct{ gate *hold.Gate }

func (n heldNotifier) NotifyQueueReady(context.Context, domain.Command, string) { n.gate.Wait() }

// heldSubscriptions holds the cleanup in front of its read.
type heldSubscriptions struct {
	repository.SubscriptionRepository
	gate *hold.Gate
}

func (s heldSubscriptions) CleanupExpired(ctx context.Context, limit int, before time.Time) (int, error) {
	s.gate.Wait()
	return s.SubscriptionRepository.CleanupExpired(ctx, limit, before)
}

// TestShutdownWaitsForALoopInTheMiddleOfItsWork: a loop that is told to stop
// finishes what it has begun, and may read its store for that.
func TestShutdownWaitsForALoopInTheMiddleOfItsWork(t *testing.T) {
	for name, start := range map[string]func(*testing.T, *pebbleRuntime, *hold.Gate){
		// The slot has its task and is not recorded yet.
		"schedule runner": func(t *testing.T, rt *pebbleRuntime, gate *hold.Gate) {
			t.Helper()
			anHourAgo := time.Now().Add(-time.Hour)
			due, err := schedule.New("tenant-a", "nightly", schedule.Spec{Cron: "* * * * *", Command: "NIGHTLY"}, schedulesapp.ParseCron, anHourAgo)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := pebblestore.NewScheduleStore(rt.dbs[0]).Upsert(context.Background(), due); err != nil {
				t.Fatal(err)
			}
			rt.startSchedules(heldNotifier{gate}, nil)
		},
		"subscription cleanup": func(_ *testing.T, rt *pebbleRuntime, gate *hold.Gate) {
			rt.cfg.SubscriptionCleanupIntervalSeconds = 1
			rt.subRepo = heldSubscriptions{rt.subRepo, gate}
			rt.startSubscriptionCleanup()
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rt := newRoutable(t)
			var gate hold.Gate
			gate.Close()
			start(t, rt, &gate)
			stopWhileHeld(t, rt, &gate, func() { _ = rt.shutdown(context.Background(), nil, nil) })
		})
	}
}

// heldClaims holds a claim of the worker stream before it looks for a task.
type heldClaims struct {
	services.SchedulerService
	gate *hold.Gate
}

func (c heldClaims) AwaitTask(ctx, wait context.Context, workerID string, commands []domain.Command, leaseSeconds int, tenantID string) (*domain.Task, error) {
	c.gate.Wait()
	return c.SchedulerService.AwaitTask(ctx, wait, workerID, commands, leaseSeconds, tenantID)
}

// TestShutdownWaitsForTheWorkOfAStream: a worker stays connected, so a shutdown
// cuts its stream when the time is up. What the stream has in progress still
// uses the stores.
func TestShutdownWaitsForTheWorkOfAStream(t *testing.T) {
	rt := newRoutable(t)
	app := &Application{}
	if err := installValidators(app, rt.cfg); err != nil {
		t.Fatal(err)
	}
	var gate hold.Gate
	gate.Close()
	claims := heldClaims{services.NewSchedulerService(rt.taskRepo, nil, nil, rt.loc, time.Now, 60, 50, 5, topicTestBackoffPolicy, 1, 3), &gate}
	rt.cfg.WorkerStreamAddr = "127.0.0.1:0"
	stream, err := startWorkerStreamServer(rt.cfg, claims, nil, app.WorkerValidator, nil, worker.NewSessions(), rt.logger)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := workerclient.New(workerclient.Config{
		Addr: stream.lis.Addr().String(), Token: "dev-token", Commands: []string{"render"}, Concurrency: 1,
		DialOptions: []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Close()
	left := make(chan struct{})
	go func() {
		defer close(left)
		_ = worker.Run(context.Background(), func(context.Context, workerclient.Task) workerclient.Result { return workerclient.Completed(nil) })
	}()

	over, cancel := context.WithCancel(context.Background())
	cancel()
	stopWhileHeld(t, rt, &gate, func() { _ = rt.shutdown(over, stream, nil) })
	<-left
}
