package pebble

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// keyRace lets producers, workers and an administrator loose on one queue with
// concurrency keys, which has one producer per key.
type keyRace struct {
	*changeFixture
	t       *testing.T
	cmd     domain.Command
	leader  *restlessLeader
	ordered bool
	limit   int // of tasks in progress per key
	keys    map[string]*keyWatch

	left  atomic.Int64 // tasks that have not ended
	ended sync.Map     // the ID of each task that has
	over  context.CancelFunc
}

// keyWatch is what the workers of one key know about its tasks.
type keyWatch struct {
	mu      sync.Mutex
	running int
	// open are the tasks that have not ended, in the order of their creation. The
	// ones that are created with a delay, or to be deleted, are not among them.
	open []string
}

func (w *keyWatch) created(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.open = append(w.open, id)
}

// started returns what is wrong with a claim that has given the task id away.
func (w *keyWatch) started(id string, limit int, ordered bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.running++
	if w.running > limit {
		return fmt.Errorf("%s starts while %d other tasks of its key are in progress", id, w.running-1)
	}
	if ordered && slices.Index(w.open, id) > 0 {
		return fmt.Errorf("%s starts before %s", id, w.open[0])
	}
	return nil
}

func (w *keyWatch) stopped(id string, forGood bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.running--
	if at := slices.Index(w.open, id); forGood && at >= 0 {
		w.open = slices.Delete(w.open, at, at+1)
	}
}

func newKeyRace(t *testing.T, cmd domain.Command, ordered bool, keys int) *keyRace {
	t.Helper()
	f := newChangeFixture(t)
	r := &keyRace{changeFixture: f, t: t, cmd: cmd, ordered: ordered, limit: 1, keys: make(map[string]*keyWatch, keys)}
	policy := orderedPolicy
	if !ordered {
		r.limit = 3
		policy = perKey(r.limit)
	}
	for i := range keys {
		r.keys[fmt.Sprint("k", i)] = &keyWatch{}
	}
	r.leader = newRestlessLeader(t, f.db)
	withPolicy(string(cmd), policy, f.db)

	// A second passes in five milliseconds, so that no delay takes long. The
	// alarms of the claims do not follow that, but sweep does.
	start := time.Now()
	f.serve(f.db, 20, func() time.Time { return start.Add(200 * time.Since(start)) })
	f.repo.claimFallback, f.repo.reconcile.interval = time.Hour, time.Hour
	return r
}

// inTrouble reports whether err is what a node says that cannot write now.
func inTrouble(err error) bool { return isNotLeader(err) || errors.Is(err, errRefused) }

// insist repeats an operation until the node can do it.
func (r *keyRace) insist(do func() error) error {
	for {
		if err := do(); !inTrouble(err) {
			return err
		}
	}
}

func (r *keyRace) end(id string) {
	if _, twice := r.ended.LoadOrStore(id, true); !twice && r.left.Add(-1) == 0 {
		r.over()
	}
}

// produce creates the tasks of one key, one after the other.
func (r *keyRace) produce(key string, tasks int) {
	for i := range tasks {
		id, visibleAt := fmt.Sprintf("%s-%03d", key, i), time.Time{}
		kind := rand.IntN(10)
		if kind == 0 {
			visibleAt = r.repo.now().Add(3 * time.Second)
		}
		if kind > 1 {
			r.keys[key].created(id)
		}
		ctx := coretask.WithConcurrency(context.Background(), key, 0)
		err := r.insist(func() error {
			_, err := r.repo.Enqueue(ctx, r.cmd, `{}`, 0, "", 1000, "", "", id, visibleAt, countTenant)
			return err
		})
		if err != nil {
			r.t.Errorf("create %s: %v", id, err)
		}
		if kind == 1 && r.insist(func() error { return r.repo.DeleteTask(context.Background(), id) }) == nil {
			r.end(id) // else a worker has it
		}
	}
}

// work claims tasks and ends their deliveries until every task has ended.
func (r *keyRace) work(ctx context.Context, batch int) {
	for ctx.Err() == nil {
		tasks, err := r.await(ctx, batch)
		if err != nil && ctx.Err() == nil && !inTrouble(err) {
			r.t.Errorf("claim: %v", err)
			return
		}
		for _, task := range tasks {
			r.handle(task)
		}
	}
}

// await is the loop of the claim service.
func (r *keyRace) await(ctx context.Context, batch int) ([]*domain.Task, error) {
	waiter := r.repo.ClaimWaiter([]domain.Command{r.cmd}, countTenant)
	defer waiter.Close()
	for {
		tasks, err := r.repo.ClaimMany(ctx, countWorker, []domain.Command{r.cmd}, 1_000_000, batch, 50, 1000, countTenant)
		if batch == 1 {
			var task *domain.Task
			if task, _, err = r.repo.Claim(ctx, countWorker, []domain.Command{r.cmd}, 1_000_000, 50, 1000, countTenant); task != nil {
				tasks = append(tasks, task)
			}
		}
		if err != nil || len(tasks) > 0 || !waiter.Wait(ctx) {
			return tasks, err
		}
	}
}

func (r *keyRace) handle(task *domain.Task) {
	watch := r.keys[task.ConcurrencyKey]
	if err := watch.started(task.ID, r.limit, r.ordered); err != nil {
		r.t.Error(err)
	}
	ends := []change{completeIt, completeIt, completeIt, completeIt, batchIt, nackIt, nackLater, deferIt, takeBackIt, sweepIt}
	end := ends[rand.IntN(len(ends))]
	forGood := end.name == completeIt.name || end.name == batchIt.name
	// The next one can start before the call returns.
	watch.stopped(task.ID, forGood)
	if end.name == sweepIt.name {
		r.expireLease(r.t, task)
	}
	if err := r.insist(func() error { return end.run(r.changeFixture, changed{id: task.ID, cmd: r.cmd}) }); err != nil {
		r.t.Errorf("%s of %s: %v", end.name, task.ID, err)
	}
	if forGood {
		r.end(task.ID)
	}
}

// sweep ends the leases that have run out and moves the delayed tasks that are
// due, again and again.
func (r *keyRace) sweep(ctx context.Context) {
	stall := &stallWatch{}
	for ctx.Err() == nil {
		time.Sleep(time.Millisecond)
		r.reaper.tickWhenReady(ctx, r.reaper.leaseSweep, "lease", stall)
		if err := moveIt.run(r.changeFixture, changed{cmd: r.cmd}); err != nil && !inTrouble(err) {
			r.t.Errorf("delayed move: %v", err)
		}
	}
}

// trouble makes writes fail for a moment and leads one term after the other.
func (r *keyRace) trouble(ctx context.Context) {
	for ctx.Err() == nil {
		time.Sleep(rand.N(8 * time.Millisecond))
		switch rand.IntN(3) {
		case 0:
			r.leader.refuses.Store(true)
			time.Sleep(rand.N(time.Millisecond))
			r.leader.refuses.Store(false)
		case 1:
			r.leader.follower.Store(true)
			r.leader.observe <- false
			time.Sleep(rand.N(time.Millisecond))
			r.leader.follower.Store(false)
			fallthrough
		default:
			r.leader.epoch.Add(1)
			r.leader.observe <- true
		}
	}
}

// Whatever happens at the same time, no key has more tasks in progress than its
// limit, an ordered one has them in the order of their creation, every task ends,
// and nothing is left of the keys. A wake-up that got lost would leave tasks
// behind, because the claims do not look again by themselves.
func TestKeysUnderConcurrentUse(t *testing.T) {
	t.Parallel()
	const keys, tasks, workers = 6, 40, 8
	for _, ordered := range []bool{false, true} {
		for _, calm := range []bool{false, true} {
			t.Run(fmt.Sprintf("ordered %v, calm %v", ordered, calm), func(t *testing.T) {
				t.Parallel()
				r := newKeyRace(t, "key-race", ordered, keys)
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				r.over = cancel
				r.left.Store(keys * tasks)
				var wg sync.WaitGroup
				for key := range r.keys {
					wg.Go(func() { r.produce(key, tasks) })
				}
				for i := range workers {
					wg.Go(func() { r.work(ctx, 1+i%4) })
				}
				wg.Go(func() { r.sweep(ctx) })
				if !calm {
					wg.Go(func() { r.trouble(ctx) })
				}
				wg.Wait()
				if left := r.left.Load(); left != 0 {
					t.Fatalf("%d tasks have not ended", left)
				}
				r.expectTaken(t, r.cmd, "")
				r.expectNoKeys(t)
			})
		}
	}
}
