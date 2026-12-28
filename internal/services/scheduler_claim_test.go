package services

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/osvaldoandrade/codeq/internal/core/limits"
	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	awaitWorker = "worker-1"
	awaitLease  = 60
)

var (
	awaitCommands = []domain.Command{domain.CmdGenerateMaster}
	errClaimBroke = errors.New("claim broke")
)

// spyRepo is a Pebble repository that shows what the scheduler asks of it. It
// hides ClaimMany, as a backend without batched claims does.
type spyRepo struct {
	repository.TaskRepository
	claims  atomic.Int64 // attempts so far
	waiting atomic.Int64 // waits under way
	open    atomic.Int64 // waiters not closed yet
	// claim, when set, replaces the attempt.
	claim func(ctx context.Context) (*domain.Task, bool, error)
	// waitFor, when set, replaces the wait.
	waitFor func(ctx context.Context) bool
}

func (r *spyRepo) Claim(ctx context.Context, workerID string, commands []domain.Command, leaseSeconds int, inspectLimit int, maxAttemptsDefault int, tenantID string) (*domain.Task, bool, error) {
	r.claims.Add(1)
	if r.claim != nil {
		return r.claim(ctx)
	}
	return r.TaskRepository.Claim(ctx, workerID, commands, leaseSeconds, inspectLimit, maxAttemptsDefault, tenantID)
}

func (r *spyRepo) ClaimWaiter(commands []domain.Command, tenantID string) repository.ClaimWaiter {
	r.open.Add(1)
	return &spyWaiter{ClaimWaiter: r.TaskRepository.ClaimWaiter(commands, tenantID), repo: r}
}

type spyWaiter struct {
	repository.ClaimWaiter
	repo *spyRepo
}

func (w *spyWaiter) Wait(ctx context.Context) bool {
	w.repo.waiting.Add(1)
	defer w.repo.waiting.Add(-1)
	if w.repo.waitFor != nil {
		return w.repo.waitFor(ctx)
	}
	return w.ClaimWaiter.Wait(ctx)
}

func (w *spyWaiter) Close() {
	w.ClaimWaiter.Close()
	w.repo.open.Add(-1)
}

// batchSpyRepo is a spyRepo with batched claims.
type batchSpyRepo struct {
	*spyRepo
	claimMany func(max int) ([]*domain.Task, error)
}

func (r *batchSpyRepo) ClaimMany(_ context.Context, _ string, _ []domain.Command, _ int, max int, _ int, _ int, _ string) ([]*domain.Task, error) {
	r.claims.Add(1)
	return r.claimMany(max)
}

func newSpyService(t *testing.T, wrap func(*spyRepo) repository.TaskRepository, options ...SchedulerOption) (SchedulerService, *spyRepo) {
	t.Helper()
	spy := &spyRepo{TaskRepository: openPebbleStores(t).tasks}
	var repo repository.TaskRepository = spy
	if wrap != nil {
		repo = wrap(spy)
	}
	t.Cleanup(func() {
		if n := spy.open.Load(); n != 0 {
			t.Errorf("%d waiters were not closed", n)
		}
	})
	return NewSchedulerService(repo, nil, nil, time.UTC, time.Now, awaitLease, 50, 5, "fixed", 1, 5, options...), spy
}

func createAwaited(t *testing.T, svc SchedulerService) *domain.Task {
	t.Helper()
	task, err := svc.CreateTask(context.Background(), domain.CmdGenerateMaster, `{}`, 5, "", 3, "", "", "", time.Time{}, 0, "")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	return task
}

// A claim that waits looks for a task again when one arrives, and not before:
// the interval of the poll it replaces was 250 ms.
func TestClaimTaskWaitsWithoutPolling(t *testing.T) {
	t.Parallel()
	svc, spy := newSpyService(t, nil)
	type answer struct {
		task *domain.Task
		ok   bool
		err  error
	}
	got := make(chan answer, 1)
	go func() {
		task, ok, err := svc.ClaimTask(context.Background(), awaitWorker, awaitCommands, awaitLease, 20, "")
		got <- answer{task, ok, err}
	}()
	wait.Until(t, wait.DefaultTimeout, "the claim to wait", func() bool { return spy.waiting.Load() == 1 })
	before := spy.claims.Load()
	if wait.Poll(600*time.Millisecond, func() bool { return spy.claims.Load() != before }) {
		t.Fatal("an idle waiting claim looked for a task again")
	}
	want := createAwaited(t, svc)
	a := <-got
	if a.err != nil || !a.ok || a.task.ID != want.ID {
		t.Fatalf("claim = %+v, want %s", a, want.ID)
	}
	if n := spy.claims.Load() - before; n != 1 {
		t.Fatalf("%d attempts for one task", n)
	}
}

func TestClaimTaskReturnsNothingWhenTheWaitEnds(t *testing.T) {
	t.Parallel()
	svc, spy := newSpyService(t, nil)
	start := time.Now()
	task, ok, err := svc.ClaimTask(context.Background(), awaitWorker, awaitCommands, awaitLease, 1, "")
	if task != nil || ok || err != nil {
		t.Fatalf("claim = %v, %v, %v; want nothing", task, ok, err)
	}
	if took := time.Since(start); took < time.Second {
		t.Fatalf("waited %s of 1s", took)
	}
	if n := spy.claims.Load(); n != 2 {
		t.Fatalf("%d attempts during an idle wait, want one before the claim opened its waiter and one after", n)
	}
}

func TestClaimTaskEndsWithItsCaller(t *testing.T) {
	t.Parallel()
	svc, spy := newSpyService(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() {
		_, _, err := svc.ClaimTask(ctx, awaitWorker, awaitCommands, awaitLease, 20, "")
		ended <- err
	}()
	wait.Until(t, wait.DefaultTimeout, "the claim to wait", func() bool { return spy.waiting.Load() == 1 })
	cancel()
	if err := <-ended; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the caller's cancellation", err)
	}
}

// A node that stops hands out no more tasks: a claim that waits ends at once and
// empty, and a later one does not even look.
func TestClaimsEndWithTheNode(t *testing.T) {
	t.Parallel()
	end, stop := context.WithCancel(context.Background())
	defer stop()
	batches := func(spy *spyRepo) repository.TaskRepository {
		return &batchSpyRepo{spyRepo: spy, claimMany: func(int) ([]*domain.Task, error) { return nil, nil }}
	}
	svc, spy := newSpyService(t, batches, WithClaimsUntil(end))
	ctx := context.Background()
	claims := map[string]func() (int, error){
		"one": func() (int, error) {
			_, got, err := svc.ClaimTask(ctx, awaitWorker, awaitCommands, awaitLease, 0, "")
			if got {
				return 1, err
			}
			return 0, err
		},
		"one that waits": func() (int, error) {
			_, got, err := svc.ClaimTask(ctx, awaitWorker, awaitCommands, awaitLease, 30, "")
			if got {
				return 1, err
			}
			return 0, err
		},
		"many": func() (int, error) {
			tasks, err := svc.ClaimManyTasks(ctx, awaitWorker, awaitCommands, awaitLease, 0, 5, "")
			return len(tasks), err
		},
		"many that wait": func() (int, error) {
			tasks, err := svc.ClaimManyTasks(ctx, awaitWorker, awaitCommands, awaitLease, 30, 5, "")
			return len(tasks), err
		},
		"a Ready": func() (int, error) {
			task, err := svc.AwaitTask(ctx, ctx, awaitWorker, awaitCommands, awaitLease, "")
			if task != nil {
				return 1, err
			}
			return 0, err
		},
		"a Ready for many": func() (int, error) {
			tasks, err := svc.AwaitManyTasks(ctx, ctx, awaitWorker, awaitCommands, awaitLease, 5, "")
			return len(tasks), err
		},
	}
	waiting := []string{"one that waits", "many that wait", "a Ready", "a Ready for many"}
	ended := make(chan string, len(waiting))
	for _, name := range waiting {
		go func() {
			if tasks, err := claims[name](); tasks != 0 || err != nil {
				t.Errorf("%s, as it waited: %d tasks, %v; want none and no error", name, tasks, err)
			}
			ended <- name
		}()
	}
	wait.Until(t, wait.DefaultTimeout, "the claims to wait", func() bool { return spy.waiting.Load() == int64(len(waiting)) })
	stop()
	for range waiting {
		select {
		case <-ended:
		case <-time.After(wait.DefaultTimeout):
			t.Fatal("a claim goes on waiting")
		}
	}

	createAwaited(t, svc)
	looked := spy.claims.Load()
	for name, claim := range claims {
		if tasks, err := claim(); tasks != 0 || err != nil {
			t.Errorf("%s, after the end: %d tasks, %v; want none and no error", name, tasks, err)
		}
	}
	if now := spy.claims.Load(); now != looked {
		t.Errorf("the claims after the end have looked for a task %d times", now-looked)
	}
}

// waitSeconds is capped at 30, and it bounds the wait, not the claim: an
// attempt that is about to commit must not be cut off by the deadline.
func TestClaimTaskWaitIsCappedAndSeparateFromTheClaim(t *testing.T) {
	t.Parallel()
	svc, spy := newSpyService(t, nil)
	spy.claim = func(ctx context.Context) (*domain.Task, bool, error) {
		if _, bounded := ctx.Deadline(); bounded {
			t.Error("the claim runs under the deadline of the wait")
		}
		return nil, false, nil
	}
	var left time.Duration
	spy.waitFor = func(ctx context.Context) bool {
		deadline, _ := ctx.Deadline()
		left = time.Until(deadline)
		return false
	}
	if _, ok, err := svc.ClaimTask(context.Background(), awaitWorker, awaitCommands, awaitLease, 3600, ""); ok || err != nil {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if left > 30*time.Second || left < 25*time.Second {
		t.Fatalf("waits for %s, want 30s", left)
	}
}

func TestAwaitTask(t *testing.T) {
	t.Parallel()
	ended, end := context.WithCancel(context.Background())
	end()

	t.Run("looks once when the wait is over already", func(t *testing.T) {
		t.Parallel()
		svc, _ := newSpyService(t, nil)
		if task, err := svc.AwaitTask(context.Background(), ended, awaitWorker, awaitCommands, 0, ""); task != nil || err != nil {
			t.Fatalf("empty queue: %v, %v", task, err)
		}
		want := createAwaited(t, svc)
		task, err := svc.AwaitTask(context.Background(), ended, awaitWorker, awaitCommands, 0, "")
		if err != nil || task == nil || task.ID != want.ID {
			t.Fatalf("claimed %v, %v; want %s", task, err, want.ID)
		}
	})
	t.Run("waits for a task", func(t *testing.T) {
		t.Parallel()
		svc, spy := newSpyService(t, nil)
		got := make(chan *domain.Task, 1)
		go func() {
			task, err := svc.AwaitTask(context.Background(), context.Background(), awaitWorker, awaitCommands, 0, "")
			if err != nil {
				t.Error(err)
			}
			got <- task
		}()
		wait.Until(t, wait.DefaultTimeout, "the claim to wait", func() bool { return spy.waiting.Load() == 1 })
		want := createAwaited(t, svc)
		if task := <-got; task == nil || task.ID != want.ID {
			t.Fatalf("claimed %v, want %s", task, want.ID)
		}
	})
	t.Run("reports why it ended", func(t *testing.T) {
		t.Parallel()
		svc, spy := newSpyService(t, nil)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		// The caller goes away during the wait.
		spy.waitFor = func(context.Context) bool { cancel(); return false }
		if _, err := svc.AwaitTask(ctx, ctx, awaitWorker, awaitCommands, 0, ""); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want the caller's cancellation", err)
		}
		spy.claim = func(context.Context) (*domain.Task, bool, error) { return nil, false, errClaimBroke }
		if _, err := svc.AwaitTask(context.Background(), ended, awaitWorker, awaitCommands, 0, ""); !errors.Is(err, errClaimBroke) {
			t.Fatalf("err = %v, want %v", err, errClaimBroke)
		}
	})
	t.Run("a claim fails while it waits", func(t *testing.T) {
		t.Parallel()
		svc, spy := newSpyService(t, nil)
		spy.waitFor = func(context.Context) bool {
			spy.claim = func(context.Context) (*domain.Task, bool, error) { return nil, false, errClaimBroke }
			return true
		}
		if _, err := svc.AwaitTask(context.Background(), context.Background(), awaitWorker, awaitCommands, 0, ""); !errors.Is(err, errClaimBroke) {
			t.Fatalf("err = %v, want %v", err, errClaimBroke)
		}
	})
}

// shardedSpyRepo is a spyRepo with several shards.
type shardedSpyRepo struct {
	*spyRepo
	// elsewhere is the error that names the leader of every shard, once that is
	// another node.
	elsewhere atomic.Pointer[error]
}

func (r *shardedSpyRepo) LeaderElsewhere() error {
	if err := r.elsewhere.Load(); err != nil {
		return *err
	}
	return nil
}

// When another node has come to lead every shard, a claim over HTTP ends with the
// error that sends it there. A Ready stays with the node of its stream.
func TestOnlyAClaimOverHTTPFollowsTheLeader(t *testing.T) {
	t.Parallel()
	led := errors.New("another node leads every shard")
	ctx := context.Background()
	newSharded := func(t *testing.T) (SchedulerService, *shardedSpyRepo) {
		t.Helper()
		var repo *shardedSpyRepo
		svc, _ := newSpyService(t, func(spy *spyRepo) repository.TaskRepository {
			repo = &shardedSpyRepo{spyRepo: spy}
			return repo
		})
		return svc, repo
	}

	for name, claim := range map[string]func(svc SchedulerService, waitSeconds int) (string, error){
		"a claim": func(svc SchedulerService, waitSeconds int) (string, error) {
			task, _, err := svc.ClaimTask(ctx, awaitWorker, awaitCommands, 0, waitSeconds, "")
			return idsOf(task), err
		},
		"a batch claim": func(svc SchedulerService, waitSeconds int) (string, error) {
			tasks, err := svc.ClaimManyTasks(ctx, awaitWorker, awaitCommands, 0, waitSeconds, 5, "")
			return idsOf(tasks...), err
		},
	} {
		t.Run(name+" that does not wait", func(t *testing.T) {
			t.Parallel()
			svc, repo := newSharded(t)
			if got, err := claim(svc, 0); got != "" || err != nil {
				t.Fatalf("claimed %q, %v while the leaders are apart", got, err)
			}
			repo.elsewhere.Store(&led)
			if got, err := claim(svc, 0); got != "" || !errors.Is(err, led) {
				t.Fatalf("claimed %q, %v, want %v", got, err, led)
			}
		})
		t.Run(name+" that waits", func(t *testing.T) {
			t.Parallel()
			svc, repo := newSharded(t)
			repo.waitFor = func(context.Context) bool { repo.elsewhere.Store(&led); return true }
			if got, err := claim(svc, 20); got != "" || !errors.Is(err, led) {
				t.Fatalf("claimed %q, %v, want %v", got, err, led)
			}
		})
		t.Run(name+" that finds a task", func(t *testing.T) {
			t.Parallel()
			svc, repo := newSharded(t)
			repo.elsewhere.Store(&led)
			want := createAwaited(t, svc)
			if got, err := claim(svc, 20); err != nil || got != want.ID {
				t.Fatalf("claimed %q, %v, want %s", got, err, want.ID)
			}
		})
	}
	t.Run("a Ready", func(t *testing.T) {
		t.Parallel()
		svc, repo := newSharded(t)
		repo.elsewhere.Store(&led)
		repo.waitFor = func(context.Context) bool { return false }
		if task, err := svc.AwaitTask(ctx, ctx, awaitWorker, awaitCommands, 0, ""); task != nil || err != nil {
			t.Fatalf("Ready = %v, %v, want to wait", task, err)
		}
		if tasks, err := svc.AwaitManyTasks(ctx, ctx, awaitWorker, awaitCommands, 0, 5, ""); len(tasks) != 0 || err != nil {
			t.Fatalf("Ready for several = %v, %v, want to wait", tasks, err)
		}
	})
}

// A claim refused for what it asks neither looks for a task nor waits for one,
// whichever way it came in.
func TestRefusedClaimNeitherLooksNorWaits(t *testing.T) {
	t.Parallel()
	declared := limits.Limits{MaxLeaseSeconds: awaitLease}
	svc, spy := newSpyService(t, nil, WithLimits(declared))
	createAwaited(t, svc) // a claim that is not refused takes it
	background := context.Background()
	waiting, cancel := context.WithTimeout(background, 20*time.Second)
	defer cancel()
	for name, tc := range map[string]struct {
		worker   string
		commands []domain.Command
		lease    int
		want     error
	}{
		"no worker":            {"", awaitCommands, awaitLease, errWorkerRequired},
		"lease over the limit": {awaitWorker, awaitCommands, awaitLease + 1, declared.ClaimLease(awaitLease + 1)},
		"no command":           {awaitWorker, nil, awaitLease, errClaimForNothing},
		"only blank commands":  {awaitWorker, []domain.Command{"", " ", "\t"}, awaitLease, errClaimForNothing},
	} {
		_, _, one := svc.ClaimTask(background, tc.worker, tc.commands, tc.lease, 20, "")
		_, many := svc.ClaimManyTasks(background, tc.worker, tc.commands, tc.lease, 20, 2, "")
		_, awaited := svc.AwaitTask(background, waiting, tc.worker, tc.commands, tc.lease, "")
		_, awaitedMany := svc.AwaitManyTasks(background, waiting, tc.worker, tc.commands, tc.lease, 2, "")
		for i, err := range []error{one, many, awaited, awaitedMany} {
			if !errors.Is(err, domain.ErrInvalidRequest) || err.Error() != tc.want.Error() {
				t.Errorf("%s, claim %d: %v, want %v", name, i, err, tc.want)
			}
		}
	}
	if n := spy.claims.Load(); n != 0 {
		t.Errorf("the refused claims looked for a task %d times", n)
	}
	if task, err := svc.AwaitTask(background, background, awaitWorker, awaitCommands, awaitLease, ""); err != nil || task == nil {
		t.Errorf("a claim at the limit: %v, %v; want the task", task, err)
	}
}

// idsOf returns the IDs of the tasks, without the nil that stands for none.
func idsOf(tasks ...*domain.Task) string {
	var ids []string
	for _, task := range tasks {
		if task != nil {
			ids = append(ids, task.ID)
		}
	}
	return strings.Join(ids, " ")
}

func TestClaimManyTasks(t *testing.T) {
	t.Parallel()
	background := context.Background()

	t.Run("takes what is there with one claim", func(t *testing.T) {
		t.Parallel()
		there := []*domain.Task{{ID: "a"}, {ID: "b"}, {ID: "c"}}
		svc, spy := newSpyService(t, func(spy *spyRepo) repository.TaskRepository {
			return &batchSpyRepo{spyRepo: spy, claimMany: func(max int) ([]*domain.Task, error) {
				return there[:min(max, len(there))], nil
			}}
		})
		for max, want := range map[int]string{0: "", 2: "a b", 5: "a b c"} {
			before := spy.claims.Load()
			tasks, err := svc.ClaimManyTasks(background, awaitWorker, awaitCommands, 0, 20, max, "")
			if err != nil || idsOf(tasks...) != want {
				t.Errorf("up to %d: claimed %q, %v; want %q", max, idsOf(tasks...), err, want)
			}
			if n := spy.claims.Load() - before; n != int64(min(max, 1)) {
				t.Errorf("up to %d: %d claims, want one for all of them", max, n)
			}
		}
	})
	t.Run("waits for the first task only", func(t *testing.T) {
		t.Parallel()
		svc, spy := newSpyService(t, nil)
		got := make(chan string, 1)
		go func() {
			tasks, err := svc.ClaimManyTasks(background, awaitWorker, awaitCommands, 0, 20, 5, "")
			if err != nil {
				t.Error(err)
			}
			got <- idsOf(tasks...)
		}()
		wait.Until(t, wait.DefaultTimeout, "the claim to wait", func() bool { return spy.waiting.Load() == 1 })
		if want := createAwaited(t, svc); <-got != want.ID {
			t.Fatalf("claimed something else than %s alone", want.ID)
		}
	})
	t.Run("returns nothing when the wait ends", func(t *testing.T) {
		t.Parallel()
		svc, spy := newSpyService(t, nil)
		spy.waitFor = func(context.Context) bool { return false }
		if tasks, err := svc.ClaimManyTasks(background, awaitWorker, awaitCommands, 0, 20, 5, ""); len(tasks) != 0 || err != nil {
			t.Fatalf("claimed %q, %v; want nothing", idsOf(tasks...), err)
		}
	})
	// One shard can fail after another gave tasks. The caller holds these, and is told why
	// there are not more.
	t.Run("returns the error with the tasks", func(t *testing.T) {
		t.Parallel()
		svc, _ := newSpyService(t, func(spy *spyRepo) repository.TaskRepository {
			return &batchSpyRepo{spyRepo: spy, claimMany: func(int) ([]*domain.Task, error) {
				return []*domain.Task{{ID: "leased"}}, errClaimBroke
			}}
		})
		tasks, err := svc.ClaimManyTasks(background, awaitWorker, awaitCommands, 0, 20, 5, "")
		if idsOf(tasks...) != "leased" || !errors.Is(err, errClaimBroke) {
			t.Fatalf("claimed %q, %v; want the task and %v", idsOf(tasks...), err, errClaimBroke)
		}
	})
}

func TestAwaitManyTasks(t *testing.T) {
	t.Parallel()
	background := context.Background()

	t.Run("waits for the first task only", func(t *testing.T) {
		t.Parallel()
		svc, spy := newSpyService(t, nil)
		got := make(chan []*domain.Task, 1)
		go func() {
			tasks, err := svc.AwaitManyTasks(background, background, awaitWorker, awaitCommands, 0, 5, "")
			if err != nil {
				t.Error(err)
			}
			got <- tasks
		}()
		wait.Until(t, wait.DefaultTimeout, "the claim to wait", func() bool { return spy.waiting.Load() == 1 })
		want := createAwaited(t, svc)
		if tasks := <-got; len(tasks) != 1 || tasks[0].ID != want.ID {
			t.Fatalf("claimed %v, want %s alone", tasks, want.ID)
		}
	})
	t.Run("takes up to max", func(t *testing.T) {
		t.Parallel()
		svc, _ := newSpyService(t, nil)
		for range 3 {
			createAwaited(t, svc)
		}
		if tasks, err := svc.AwaitManyTasks(background, background, awaitWorker, awaitCommands, 0, 2, ""); err != nil || len(tasks) != 2 {
			t.Fatalf("claimed %d, %v; want 2", len(tasks), err)
		}
		if tasks, err := svc.AwaitManyTasks(background, background, awaitWorker, awaitCommands, 0, 0, ""); err != nil || tasks != nil {
			t.Fatalf("a batch of none: %v, %v", tasks, err)
		}
	})
	t.Run("tasks win over the error that came with them", func(t *testing.T) {
		t.Parallel()
		svc, _ := newSpyService(t, func(spy *spyRepo) repository.TaskRepository {
			return &batchSpyRepo{spyRepo: spy, claimMany: func(int) ([]*domain.Task, error) {
				return []*domain.Task{{ID: "leased"}}, errClaimBroke
			}}
		})
		tasks, err := svc.AwaitManyTasks(background, background, awaitWorker, awaitCommands, 0, 2, "")
		if err != nil || len(tasks) != 1 || tasks[0].ID != "leased" {
			t.Fatalf("got %v, %v; the leased task must reach the worker", tasks, err)
		}
	})
	t.Run("an error without tasks is reported", func(t *testing.T) {
		t.Parallel()
		svc, _ := newSpyService(t, func(spy *spyRepo) repository.TaskRepository {
			return &batchSpyRepo{spyRepo: spy, claimMany: func(int) ([]*domain.Task, error) { return nil, errClaimBroke }}
		})
		if _, err := svc.AwaitManyTasks(background, background, awaitWorker, awaitCommands, 0, 2, ""); !errors.Is(err, errClaimBroke) {
			t.Fatalf("err = %v, want %v", err, errClaimBroke)
		}
	})
}

// Not parallel: it reads process-wide counters.
func TestClaimAttemptsAreCountedByOutcome(t *testing.T) {
	svc, spy := newSpyService(t, nil)
	attempts := func(outcome string) float64 {
		t.Helper()
		families, err := prometheus.DefaultGatherer.Gather()
		if err != nil {
			t.Fatal(err)
		}
		for _, family := range families {
			if family.GetName() != "codeq_claim_attempts_total" {
				continue
			}
			for _, m := range family.GetMetric() {
				if m.GetLabel()[0].GetValue() == outcome {
					return m.GetCounter().GetValue()
				}
			}
		}
		return 0
	}
	claim := func() { _, _, _ = svc.ClaimTask(context.Background(), awaitWorker, awaitCommands, awaitLease, 0, "") }
	steps := []struct {
		outcome string
		prepare func()
	}{
		{claimOutcomeEmpty, func() {}},
		{claimOutcomeClaimed, func() { createAwaited(t, svc) }},
		{claimOutcomeError, func() {
			spy.claim = func(context.Context) (*domain.Task, bool, error) { return nil, false, errClaimBroke }
		}},
	}
	for _, step := range steps {
		step.prepare()
		before := attempts(step.outcome)
		claim()
		if got := attempts(step.outcome) - before; got != 1 {
			t.Errorf("outcome %s advanced by %v, want 1", step.outcome, got)
		}
	}
}
