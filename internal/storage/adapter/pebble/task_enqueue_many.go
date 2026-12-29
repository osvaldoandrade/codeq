package pebble

import (
	"errors"
	"sync"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// maxCreateBytes is how many bytes of tasks one commit of a batch takes before the
// next one begins. From there on the sync is not what takes the time any more, and
// whatever else the shard has to write waits for the commit.
const maxCreateBytes = 1 << 20

// EnqueueMany creates the tasks of a batch. It is ShardedTaskRepository.EnqueueMany
// for a store with one shard.
func (r *TaskRepository) EnqueueMany(creates []coretask.Create) []coretask.Created {
	return (&ShardedTaskRepository{shards: []*TaskRepository{r}}).EnqueueMany(creates)
}

// EnqueueMany creates the tasks of a batch with one commit for each shard, so a batch
// takes about as long as a single create. What a create gets, and where its task
// stands in the queue, is what Enqueue would give it after the ones before it.
//
// The creates are decided one after another, in their order over all shards. So a
// queue that gets full in the middle takes the first ones. The commits of the shards run
// side by side and independently of each other: one that fails answers for its own tasks
// only.
func (s *ShardedTaskRepository) EnqueueMany(creates []coretask.Create) []coretask.Created {
	b := &createBatch{
		store: s, creates: creates, out: make([]coretask.Created, len(creates)),
		routes: make([]createRoute, len(creates)), arrivals: make([][]*arrival, len(s.shards)), size: make([]int, len(s.shards)),
		made: map[string]struct{}{}, replays: make([][]int, len(s.shards)),
	}
	for i := range creates {
		b.routes[i], b.out[i].Err = s.routeOf(&creates[i])
	}
	defer b.lock()()
	defer b.giveBack() // after a panic, which the server answers
	for i := range creates {
		if b.out[i].Err == nil {
			b.decide(i)
		}
	}
	b.commit()
	return b.out
}

// createRoute is what is known of a create before it is decided.
type createRoute struct {
	shard int
	id    string // of the task, if the create makes one
	keys  createKeys
	// lookup is the key in the store by which the create finds the task of an earlier
	// one, and by whose stripe it keeps other creates away. It is empty for a create
	// that brings neither a key nor an ID.
	lookup string
}

// createBatch is a batch of creates on its way.
//
// It holds the stripes of all its creates from the first lookup to the last commit. So
// what a create was decided on is still true when its task is written, as with a
// single create.
type createBatch struct {
	store   *ShardedTaskRepository
	creates []coretask.Create
	routes  []createRoute
	out     []coretask.Created

	// arrivals are the new tasks that the next commit of each shard writes, size is how
	// many bytes they have, and made has the lookups of their creates.
	arrivals [][]*arrival
	size     []int
	made     map[string]struct{}
	// replays are the items that get a task of the shard with an absolute deadline
	// which an earlier create has made. The next commit of the shard proves that these
	// tasks last.
	replays [][]int
}

// lock takes the stripes of the creates and returns what gives them back. Every batch
// takes them in the same order, shard by shard, and a single create takes only one. So
// nobody waits in a circle.
func (b *createBatch) lock() (unlock func()) {
	lookups := make([][]string, len(b.store.shards))
	for _, route := range b.routes {
		if route.lookup != "" {
			lookups[route.shard] = append(lookups[route.shard], route.lookup)
		}
	}
	held := make([]heldStripes, len(lookups))
	for i, names := range lookups {
		held[i] = b.store.shards[i].db.keyStripes.lockAll(names)
	}
	return func() {
		for _, stripes := range held {
			stripes.Unlock()
		}
	}
}

// decide finds the task that an earlier create has made for create i, or puts a new one
// among the arrivals.
func (b *createBatch) decide(i int) {
	c, route := &b.creates[i], &b.routes[i]
	if _, again := b.made[route.lookup]; again || b.size[route.shard] >= maxCreateBytes {
		// The create has to find what an earlier one of the batch has made.
		b.commit()
	}
	existing, a, err := b.store.shards[route.shard].decide(route.id, c, route.keys)
	if existing != nil || err != nil {
		b.out[i] = coretask.Created{Task: existing, Err: err}
		if err == nil && existing.ExpiresAt != nil {
			home := b.store.shardOf(existing.ID)
			b.replays[home] = append(b.replays[home], i)
		}
		return
	}
	a.item = i
	b.arrivals[route.shard] = append(b.arrivals[route.shard], &a)
	b.size[route.shard] += len(a.body)
	if route.lookup != "" {
		b.made[route.lookup] = struct{}{}
	}
}

// giveBack gives up the places of the arrivals that have not become tasks.
func (b *createBatch) giveBack() {
	for _, arrivals := range b.arrivals {
		for _, a := range arrivals {
			a.place.giveBack()
		}
	}
}

// commit writes the arrivals and ends the replays.
func (b *createBatch) commit() {
	b.write()
	b.giveBack()
	clear(b.arrivals)
	clear(b.size)
	clear(b.made)
	clear(b.replays)
}

// write does the work of each shard, that of the last one on this goroutine and of the
// others beside it. So a batch for one shard needs no other goroutine, and a panic in its
// commit comes to the server, which answers it as that of a single create.
func (b *createBatch) write() {
	var wg sync.WaitGroup
	defer wg.Wait() // before a panic goes on, too: the others still need the stripes and places
	var last func()
	for i, shard := range b.store.shards {
		arrivals, replays := b.arrivals[i], b.replays[i]
		if len(arrivals) == 0 && len(replays) == 0 {
			continue
		}
		if last != nil {
			wg.Go(last)
		}
		last = func() {
			committed := shard.createTogether(arrivals, b.out)
			b.answerReplays(shard, replays, committed)
		}
	}
	if last != nil {
		last()
	}
}

// createTogether writes new tasks in one commit and puts the outcome of each create into
// out. It reports whether it has committed anything.
//
// A task with an absolute deadline can keep the others back, when the deadline has just
// passed or the store holds as many such tasks as it may. Nothing is written then, and
// each half is tried by itself. So in the end it keeps back only itself.
func (r *TaskRepository) createTogether(arrivals []*arrival, out []coretask.Created) bool {
	if len(arrivals) == 0 {
		return false
	}
	err := r.commitArrivals(arrivals)
	if half := len(arrivals) / 2; half > 0 && refusedForOne(err) {
		first := r.createTogether(arrivals[:half], out)
		return r.createTogether(arrivals[half:], out) || first
	}
	for _, a := range arrivals {
		out[a.item] = r.settle(a, err)
	}
	return err == nil
}

// answerReplays gives the creates of items their tasks, which are in shard. proved says
// that the shard has committed something since the batch found them. Otherwise all of
// them share one fence.
func (b *createBatch) answerReplays(shard *TaskRepository, items []int, proved bool) {
	var err error
	if len(items) > 0 && !proved {
		err = shard.fence(b.creates[items[0]].Context)
	}
	for _, i := range items {
		found := b.out[i].Task.ID
		b.out[i] = coretask.Created{Err: err}
		if err == nil {
			b.out[i].Task, b.out[i].Err = shard.receipt(b.creates[i].Context, found)
		}
	}
}

// refusedForOne reports whether err refuses a commit because of a single task in it.
func refusedForOne(err error) bool {
	return errors.Is(err, domain.ErrTaskExpired) || errors.Is(err, domain.ErrAbsoluteExpiryCapacity) || errors.Is(err, domain.ErrTaskIDConflict)
}
