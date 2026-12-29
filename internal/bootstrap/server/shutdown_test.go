package server

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net"
	"testing"
	"time"

	hraft "github.com/hashicorp/raft"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	schedulesapp "github.com/osvaldoandrade/codeq/internal/application/schedules"
	topicsapp "github.com/osvaldoandrade/codeq/internal/application/topics"
	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/core/fanout"
	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	raftpkg "github.com/osvaldoandrade/codeq/internal/raft"
	"github.com/osvaldoandrade/codeq/internal/ratelimit"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/producer"
	"github.com/osvaldoandrade/codeq/internal/server/grpc/worker"
	"github.com/osvaldoandrade/codeq/internal/services"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/testutil/hold"
	"github.com/osvaldoandrade/codeq/internal/testutil/pki"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	producerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/producer/v1"
	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/config"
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

// heldTopics holds whoever asks for a topic, and answers only while the store of
// the topics is open.
type heldTopics struct {
	*pebblestore.TopicStore
	catalog *pebblestore.DB
	gate    hold.Gate
}

func (h *heldTopics) Get(ctx context.Context, tenant, name string) (queuetopic.Topic, error) {
	h.gate.Wait()
	if err := h.catalog.Health(ctx); err != nil {
		return queuetopic.Topic{}, err
	}
	return h.TopicStore.Get(ctx, tenant, name)
}

// TestTheFirstStoreIsClosedLast: it holds the topics. What another shard has
// begun, here giving back a task that did not reach its worker, may still ask for
// them: the task has no delivery left, and its topic can name a dead-letter topic.
func TestTheFirstStoreIsClosedLast(t *testing.T) {
	const tenant, worker = "tenant-a", "worker-a"
	ctx, limits := context.Background(), coretask.Limits{MaxAttempts: 1, MaxDeferrals: 1}
	rt := newStoppable(t, 2)
	shard, topics := rt.dbs[1], &heldTopics{TopicStore: pebblestore.NewTopicStore(rt.dbs[0]), catalog: rt.dbs[0]}
	shard.SetTopicPolicyReader(topics)
	shard.SetPolicyEnforcement(func() bool { return true })
	repo, err := pebblestore.OpenTaskRepository(shard, time.UTC, topicTestBackoffPolicy, 1, 3)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Enqueue(ctx, "render", `{}`, 0, "", 1, "", "", "", time.Time{}, tenant); err != nil {
		t.Fatal(err)
	}
	claim := func() *domain.Task {
		t.Helper()
		task, held, err := repo.Claim(ctx, worker, []domain.Command{"render"}, 60, 50, 1, tenant)
		if err != nil || !held {
			t.Fatalf("claim: %v, %v", held, err)
		}
		return task
	}
	if _, err := repo.Release(ctx, claim(), limits); err != nil {
		t.Fatal(err)
	}
	last := claim()
	topics.gate.Close()
	released := make(chan error, 1)
	go func() {
		returned, err := repo.Release(ctx, last, limits)
		if err == nil && !returned.DeadLettered {
			err = errors.New("the task waits for another delivery")
		}
		released <- err
	}()
	wait.Until(t, wait.DefaultTimeout, "the question for the topic", func() bool { return topics.gate.Waiting() == 1 })

	closed := make(chan struct{})
	go func() {
		defer close(closed)
		if err := rt.closeDBs("close"); err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-closed:
		t.Fatal("the stores closed while a task was given back")
	case <-time.After(100 * time.Millisecond):
	}
	topics.gate.Open()
	if err := <-released; err != nil {
		t.Errorf("a task that was given back while the stores close: %v", err)
	}
	<-closed
	_ = rt.limiter.Close()
}

// heldNetwork is the network of a Raft group with a member that does not answer: the
// group cannot close before the gate opens.
type heldNetwork struct {
	net.Listener
	gate *hold.Gate
}

func (heldNetwork) Dial(addr hraft.ServerAddress, within time.Duration) (net.Conn, error) {
	return net.DialTimeout("tcp", string(addr), within)
}

func (n heldNetwork) Close() error {
	n.gate.Wait()
	return n.Listener.Close()
}

// TestTheGroupsCloseAtTheSameTime: each of them can take ten seconds, and a node with
// many shards has to be gone before it is killed.
func TestTheGroupsCloseAtTheSameTime(t *testing.T) {
	const groups = 3
	rt := &pebbleRuntime{logger: slog.New(slog.DiscardHandler)}
	var gate hold.Gate
	for range groups {
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		group, err := raftpkg.Open(context.Background(), raftpkg.Config{
			Path: t.TempDir(), SelfID: "n1", BindAddr: lis.Addr().String(), Bootstrap: true, StreamLayer: heldNetwork{lis, &gate},
		})
		if err != nil {
			t.Fatal(err)
		}
		rt.raftNodes = append(rt.raftNodes, group)
	}
	gate.Close()
	defer gate.Open()
	closed := make(chan struct{})
	go func() { rt.closeRaft("close"); close(closed) }()
	wait.Until(t, wait.DefaultTimeout, "all groups closing", func() bool { return gate.Waiting() == groups })
	select {
	case <-closed:
		t.Fatal("the groups are closed while they still have to")
	default:
	}
	gate.Open()
	<-closed
}

// stopWhileHeld stops the server while the gate holds something in the middle of
// its work, and fails the test when the server does not wait for that or closes
// a store meanwhile.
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
	for i, db := range rt.dbs {
		if err := db.Health(context.Background()); err != nil {
			t.Errorf("store %d in the middle of work: %v", i, err)
		}
	}
	gate.Open()
	<-stopped
}

// heldWrite is a leader that holds a write before it takes it into its store.
type heldWrite struct {
	failingRaft
	gate *hold.Gate
}

func (h *heldWrite) Replicate(repr []byte) error {
	h.gate.Wait()
	return h.failingRaft.Replicate(repr)
}

// holdWrites holds the next write to the first store.
func holdWrites(rt *pebbleRuntime, gate *hold.Gate) {
	first := rt.dbs[0]
	first.AttachReplicator(&heldWrite{failingRaft{store: first.Raw(), takes: 10}, gate})
}

// heldReload holds the loop that follows the certificates once it has a new one.
type heldReload struct {
	slog.Handler
	gate *hold.Gate
}

func (heldReload) Enabled(context.Context, slog.Level) bool { return true }

func (h heldReload) Handle(_ context.Context, line slog.Record) error {
	line.Attrs(func(a slog.Attr) bool {
		if a.Equal(slog.String("event", "codeq_certificate_reloaded")) {
			h.gate.Wait()
		}
		return true
	})
	return nil
}

// TestShutdownWaitsForALoopInTheMiddleOfItsWork: a loop that is told to stop
// finishes what it has begun, and may read its store for that.
func TestShutdownWaitsForALoopInTheMiddleOfItsWork(t *testing.T) {
	for name, start := range map[string]func(*testing.T, *pebbleRuntime, *hold.Gate){
		// The slot gets its task and is not recorded yet.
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
			holdWrites(rt, gate)
			rt.startSchedules(nil)
		},
		"sweep of worker subscriptions": func(t *testing.T, rt *pebbleRuntime, gate *hold.Gate) {
			t.Helper()
			if err := rt.dbs[0].Set([]byte("codeq/sub/s1"), []byte(`{"id":"s1"}`)); err != nil {
				t.Fatal(err)
			}
			rt.gate.Raise(clusterversion.WorkerSubSweep.Since())
			holdWrites(rt, gate)
			rt.sweepWorkerSubscriptions()
		},
		// The new certificate is in use, and the loop has the other ones to read.
		"certificates": func(t *testing.T, rt *pebbleRuntime, gate *hold.Gate) {
			t.Helper()
			ca, dir := pki.NewCA(t, "codeq"), t.TempDir()
			files := pki.Write(t, dir, ca.Issue(t, "first"), ca)
			rt.cfg.TLS.HTTP = config.TLSListenerConfig{CertFile: files.Cert, KeyFile: files.Key}
			security, err := openTLS(rt.cfg, slog.New(heldReload{slog.DiscardHandler, gate}))
			if err != nil {
				t.Fatal(err)
			}
			pki.Write(t, dir, ca.Issue(t, "second"), ca)
			rt.background(security.follow)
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

// heldWork holds what a stream asks for, a claim or a create, before it reads
// the store.
type heldWork struct {
	services.SchedulerService
	gate *hold.Gate
}

func (h heldWork) AwaitTask(ctx, wait context.Context, workerID string, commands []domain.Command, leaseSeconds int, tenantID string) (*domain.Task, error) {
	h.gate.Wait()
	return h.SchedulerService.AwaitTask(ctx, wait, workerID, commands, leaseSeconds, tenantID)
}

func (h heldWork) CreateTask(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, maxAttempts int, idempotencyKey, deduplicationKey, taskID string, runAt time.Time, delaySeconds int, tenantID string) (*domain.Task, error) {
	h.gate.Wait()
	return h.SchedulerService.CreateTask(ctx, cmd, payload, priority, webhook, maxAttempts, idempotencyKey, deduplicationKey, taskID, runAt, delaySeconds, tenantID)
}

func (h heldWork) CreateTasks(creates []coretask.Create) []coretask.Created {
	h.gate.Wait()
	return h.SchedulerService.CreateTasks(creates)
}

// heldMessages holds a publish in the same way.
type heldMessages struct {
	producer.MessagePublisher
	gate *hold.Gate
}

func (h heldMessages) Publish(ctx context.Context, m fanout.Message, runAt time.Time, delaySeconds int) (fanout.Published, error) {
	h.gate.Wait()
	return h.MessagePublisher.Publish(ctx, m, runAt, delaySeconds)
}

// untilItIsCut opens a stream, sends requests and returns when the server has ended it.
func untilItIsCut[C, S any](t *testing.T, open func(context.Context, ...grpc.CallOption) (grpc.BidiStreamingClient[C, S], error), requests ...*C) {
	t.Helper()
	stream, err := open(t.Context())
	for _, request := range requests {
		if err == nil {
			err = stream.Send(request)
		}
	}
	if err != nil {
		t.Error(err)
		return
	}
	for err == nil {
		_, err = stream.Recv()
	}
}

// TestShutdownWaitsForTheWorkOfAStream: a client stays connected, so a shutdown
// cuts its stream when the time is up. What the stream has in progress still
// uses the stores.
func TestShutdownWaitsForTheWorkOfAStream(t *testing.T) {
	const addr, token = "127.0.0.1:0", "dev-token"
	type stream = *grpcServerHandle
	for name, tc := range map[string]struct {
		serve func(*pebbleRuntime, *Application, heldWork) (worker, producer stream, err error)
		// use sends a stream one request and returns when it is cut.
		use func(*testing.T, *grpc.ClientConn)
	}{
		"claim": {
			serve: func(rt *pebbleRuntime, app *Application, held heldWork) (stream, stream, error) {
				rt.cfg.WorkerStreamAddr = addr
				srv, err := startWorkerStreamServer(rt.cfg, held, nil, nil, app.WorkerValidator, nil, worker.NewSessions(), nil, app.Readiness, nil, nil, rt.logger)
				return srv, nil, err
			},
			use: func(t *testing.T, conn *grpc.ClientConn) {
				t.Helper()
				untilItIsCut(t, workerv1.NewWorkerStreamClient(conn).Stream,
					&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: token}}},
					&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{Commands: []string{"render"}}}})
			},
		},
		"create": {
			serve: func(rt *pebbleRuntime, app *Application, held heldWork) (stream, stream, error) {
				rt.cfg.ProducerStreamAddr = addr
				srv, err := startProducerStreamServer(rt.cfg, held, nil, nil, nil, app.ProducerValidator, nil, app.Readiness, nil, nil, rt.logger)
				return nil, srv, err
			},
			use: func(t *testing.T, conn *grpc.ClientConn) {
				t.Helper()
				untilItIsCut(t, producerv1.NewProducerStreamClient(conn).Stream,
					&producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Hello{Hello: &producerv1.Hello{Token: token}}},
					&producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Create{Create: &producerv1.CreateTask{Seq: 1, Command: "render", Payload: []byte(`{}`)}}})
			},
		},
		"publish": {
			serve: func(rt *pebbleRuntime, app *Application, held heldWork) (stream, stream, error) {
				rt.cfg.ProducerStreamAddr = addr
				messages := topicsapp.NewPublisher(pebblestore.NewPublisher(pebblestore.NewTopicStore(rt.dbs[0]), rt.taskShards...),
					nil, limits.Limits{}, func() error { return nil }, time.Now)
				srv, err := startProducerStreamServer(rt.cfg, held, heldMessages{messages, held.gate}, nil, nil, app.ProducerValidator, nil, app.Readiness, nil, nil, rt.logger)
				return nil, srv, err
			},
			use: func(t *testing.T, conn *grpc.ClientConn) {
				t.Helper()
				untilItIsCut(t, producerv1.NewProducerStreamClient(conn).Stream,
					&producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Hello{Hello: &producerv1.Hello{Token: token}}},
					&producerv1.ProducerEvent{Event: &producerv1.ProducerEvent_Publish{Publish: &producerv1.Publish{Seq: 1, Topic: "orders", Payload: []byte(`{}`)}}})
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rt := newRoutable(t)
			app := &Application{}
			if err := installValidators(app, rt.cfg); err != nil {
				t.Fatal(err)
			}
			var gate hold.Gate
			gate.Close()
			held := heldWork{services.NewSchedulerService(rt.taskRepo, nil, rt.loc, time.Now, 60, 50, 5, topicTestBackoffPolicy, 1, 3), &gate}
			workers, producers, err := tc.serve(rt, app, held)
			if err != nil {
				t.Fatal(err)
			}
			srv := cmp.Or(workers, producers)
			conn, err := grpc.NewClient(srv.lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			left := make(chan struct{})
			go func() { defer close(left); tc.use(t, conn) }()

			over, cancel := context.WithCancel(context.Background())
			cancel()
			stopWhileHeld(t, rt, &gate, func() { _ = rt.shutdown(over, workers, producers) })
			<-left
		})
	}
}
