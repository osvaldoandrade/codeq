package pebble

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/testutil/metric"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// A batch creates its tasks with one commit for each shard, and nobody but the clock
// may notice. This file holds a batch to what the same creates do one by one.

// enqueueEach creates tasks one after another, each in a commit of its own.
func enqueueEach(repo interface {
	Enqueue(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, maxAttempts int, idempotencyKey, deduplicationKey, taskID string, visibleAt time.Time, tenantID string) (*domain.Task, error)
}, creates []coretask.Create,
) []coretask.Created {
	out := make([]coretask.Created, len(creates))
	for i, c := range creates {
		out[i].Task, out[i].Err = repo.Enqueue(c.Context, c.Command, c.Payload, c.Priority, c.Webhook, c.MaxAttempts, c.IdempotencyKey, c.DeduplicationKey, c.TaskID, c.RunAt, c.TenantID)
	}
	return out
}

// ---------------- the property: a batch is its creates, one by one ----------------

// batchTopics is the catalog of the queues that the batches go to.
var batchTopics = expiryPolicyReader(func(_ context.Context, tenant, name string) (queuetopic.Topic, error) {
	topic := queuetopic.Topic{TenantID: tenant, TopicName: name, UpdatedAt: time.Unix(0, 0)}
	switch name {
	case "ordered":
		topic.Policy.Dispatch = queuetopic.Dispatch{Ordered: true}
	case "tiers":
		topic.Policy.PriorityTiers = []int{0, 3}
	case absoluteTestTopic:
		topic.Policy = queuetopic.Policy{AbsoluteExpiry: true, RetentionSeconds: 7200}
	default:
		return queuetopic.Topic{}, &queuetopic.NotFoundError{TopicID: tenant + "." + name}
	}
	return topic, nil
})

var batchQueues = []struct {
	cmd    domain.Command
	tenant string
}{{"plain", "tenant-a"}, {"Plain", "tenant-b"}, {"ordered", "tenant-a"}, {"ordered", "tenant-b"}, {"tiers", ""}, {absoluteTestTopic, "tenant-a"}}

// madeBy is the metadata that says which create has made a task.
const madeBy = "create"

// batchTwin is one of two nodes that get the same creates.
type batchTwin struct {
	*waitingWorld
	// name is that of its shards in the metrics, and refusedBefore what they counted
	// when it began: the metrics outlive it.
	name          string
	refusedBefore float64
	// made has the number of the create that made a task, by the ID of the task.
	made map[string]string
}

func newBatchTwin(t *testing.T, name string, shards int, replicated bool, quota int64, budget int) *batchTwin {
	t.Helper()
	w := &batchTwin{waitingWorld: newWaitingWorld(t, shards, replicated, quota), name: t.Name() + ", " + name, made: map[string]string{}}
	for _, shard := range w.shards {
		shard.db.SetTopicPolicyReader(batchTopics)
		if err := shard.db.SetAbsoluteExpiryCapacity(budget, w.name); err != nil {
			t.Fatal(err)
		}
	}
	w.refusedBefore = w.overBudget(t)
	return w
}

// overBudget returns how many creates are counted as refused by the budget for deadlines.
func (w *batchTwin) overBudget(t *testing.T) float64 {
	t.Helper()
	return metric.Process(t).Total("codeq_absolute_identity_refused_total", map[string]string{"shard": w.name}) - w.refusedBefore
}

// answers returns what a client learns from the outcomes, and remembers the tasks.
func (w *batchTwin) answers(t *testing.T, created []coretask.Created) []string {
	t.Helper()
	for _, c := range created {
		if c.Err == nil {
			w.made[c.Task.ID] = c.Task.Metadata[madeBy]
		}
	}
	names := w.names()
	out := make([]string, len(created))
	for i, c := range created {
		if c.Err != nil {
			refusal := domain.AsError(c.Err)
			out[i] = refusal.Code + ": " + refusal.Message
			continue
		}
		body, err := json.Marshal(c.Task)
		if err != nil {
			t.Fatal(err)
		}
		out[i] = names.Replace(string(body))
	}
	return out
}

// names calls each task whose ID the server has chosen after its create, because two
// nodes choose different ones.
func (w *batchTwin) names() *strings.Replacer {
	var pairs []string
	for id, number := range w.made {
		if len(id) == len("xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx") {
			pairs = append(pairs, id, "<"+number+">")
		}
	}
	return strings.NewReplacer(pairs...)
}

// facts returns everything that the shards hold together, without what two nodes may
// differ in: the IDs that the server has chosen, and the sequences.
func (w *batchTwin) facts(t *testing.T) []string {
	t.Helper()
	names, identities := w.names(), int64(0)
	var facts []string
	for _, shard := range w.shards {
		it, err := shard.db.Iter([]byte(namespace), prefixUpper([]byte(namespace)))
		if err != nil {
			t.Fatal(err)
		}
		for valid := it.First(); valid; valid = it.Next() {
			key, value := it.Key(), it.Value()
			switch note := readNote(value); {
			case string(key) == absoluteCountKey:
				n, err := strconv.ParseInt(string(value), 10, 64)
				if err != nil {
					t.Fatal(err)
				}
				identities += n
				continue
			case note.key != "":
				note.seq = 0
				value = fmt.Appendf(nil, "%+v", note)
			case bytes.HasPrefix(key, []byte(pAbsoluteRefs)):
				value = []byte(withoutSequence(t, shard.db, value))
			}
			facts = append(facts, names.Replace(withoutSequence(t, shard.db, key)+" = "+string(value)))
		}
		if err := errors.Join(it.Error(), it.Close()); err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(facts)
	return append(facts, fmt.Sprint("identities: ", identities))
}

// withoutSequence returns a key of the store without the sequence in it.
func withoutSequence(t *testing.T, db *DB, key []byte) string {
	t.Helper()
	if at := bytes.LastIndexByte(key, '/'); bytes.HasPrefix(key, []byte(pAbsoluteRefs)) {
		reference, err := base64.RawURLEncoding.DecodeString(string(key[at+1:]))
		if err != nil {
			t.Fatal(err)
		}
		return string(key[:at+1]) + withoutSequence(t, db, reference)
	}
	if entry, ok := db.entryOf(key); ok && entry.State == domain.QueueStateReady {
		return fmt.Sprintf("ready task %s of %s and %s with the priority %d", entry.ID, entry.Command, entry.Tenant, entry.Priority)
	}
	return string(key)
}

// turns returns the numbers of the creates whose tasks have a place among others, in
// the order of these places: the ready tasks of a shard, and the delayed ones with a
// concurrency key.
func (w *batchTwin) turns(t *testing.T, shard worldShard) []int {
	t.Helper()
	type turn struct {
		seq    uint64
		create int
	}
	var turns []turn
	it, err := shard.db.Iter([]byte(pQueue), prefixUpper([]byte(pQueue)))
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	for valid := it.First(); valid; valid = it.Next() {
		entry, ok := shard.db.entryOf(it.Key())
		if !ok {
			t.Fatalf("%q is no entry", it.Key())
		}
		at := turn{seq: readNote(it.Value()).seq}
		switch entry.State {
		case domain.QueueStateReady:
			at.seq = entry.Order
		case domain.QueueStateDelayed:
		default:
			continue
		}
		if at.seq == 0 {
			continue
		}
		if at.create, err = strconv.Atoi(w.made[string(entry.ID)]); err != nil {
			t.Fatal(err)
		}
		turns = append(turns, at)
	}
	slices.SortFunc(turns, func(a, b turn) int { return cmp.Compare(a.seq, b.seq) })
	creates := make([]int, len(turns))
	for i, at := range turns {
		creates[i] = at.create
	}
	return creates
}

// batchTwins are a node that creates tasks in batches and one that creates the same
// tasks one by one.
type batchTwins struct {
	batches, singles *batchTwin
	r                *rand.Rand
	creates          int // so far
	seen             map[string]int
	log              []string
	// due has the seconds in which a delayed task is due. No two tasks share one: their
	// IDs would decide who is first, and the two nodes choose different ones.
	due map[int64]bool
}

func (p *batchTwins) note(format string, args ...any) {
	p.log = append(p.log, fmt.Sprintf(format, args...))
}

// aCreate returns any create. Few names and keys are in use, so many creates meet an
// earlier one, of the same batch too.
func (p *batchTwins) aCreate() coretask.Create {
	r := p.r
	p.creates++
	q := batchQueues[r.IntN(len(batchQueues))]
	ctx := domain.WithTaskMetadata(context.Background(), map[string]string{madeBy: strconv.Itoa(p.creates)})
	c := coretask.Create{Command: q.cmd, TenantID: q.tenant, Payload: []string{`{"n":1}`, `{"n":1}`, `{"n":2}`}[r.IntN(3)], Priority: 3 * r.IntN(4), MaxAttempts: 3}
	switch r.IntN(20) {
	case 0, 1, 2, 3:
		c.TaskID = fmt.Sprint("name-", r.IntN(9))
	case 4, 5, 6, 7:
		c.IdempotencyKey = coretask.TenantIdempotencyKey(q.tenant, fmt.Sprint("key-", r.IntN(9)))
	case 8, 9, 10, 11:
		c.DeduplicationKey = fmt.Sprint("key-", r.IntN(4))
	case 12:
		// Two of them, which is one too many.
		c.TaskID, c.IdempotencyKey, c.DeduplicationKey = "name-1", coretask.TenantIdempotencyKey(q.tenant, "key-1"), "key-1"
		*[]*string{&c.TaskID, &c.IdempotencyKey, &c.DeduplicationKey}[r.IntN(3)] = ""
	default:
	}
	if r.IntN(3) == 0 {
		ctx = domain.WithConcurrency(ctx, fmt.Sprint("line-", r.IntN(3)), r.IntN(3))
	}
	if r.IntN(4) == 0 {
		c.RunAt = p.batches.now().Add(time.Duration(r.IntN(60)-10) * time.Second)
		for p.due[c.RunAt.Unix()] {
			c.RunAt = c.RunAt.Add(time.Second)
		}
		p.due[c.RunAt.Unix()] = true
	}
	if r.IntN(5) == 0 {
		ctx = coretask.WithServerAttempts(ctx)
	}
	if absolute := q.cmd == absoluteTestTopic; absolute && r.IntN(10) > 0 || !absolute && r.IntN(30) == 0 {
		ctx = domain.WithTaskExpiry(ctx, p.batches.now().Add([]time.Duration{-time.Second, time.Minute, time.Hour, time.Hour, 3 * time.Hour}[r.IntN(5)]))
	}
	c.Context = ctx
	return c
}

// createSome gives both nodes the same creates, and compares what they answer.
func (p *batchTwins) createSome(t *testing.T) {
	t.Helper()
	creates := make([]coretask.Create, 1+p.r.IntN(14))
	old := p.r.IntN(6) == 0
	if old {
		creates = creates[:1]
	}
	for i := range creates {
		creates[i] = p.aCreate()
		c := &creates[i]
		if old {
			// As releases up to v0.5.15 stored it: without the tenant.
			c.TaskID, c.DeduplicationKey, c.IdempotencyKey = "", "", fmt.Sprint("key-", p.r.IntN(9))
		}
		key, limit := domain.RequestedConcurrency(c.Context)
		p.note("create %s: %s of %q, id %q, idempotency %q, dedupe %q, line %q %d, priority %d, at %v, until %v",
			domain.RequestedTaskMetadata(c.Context)[madeBy], c.Command, c.TenantID, c.TaskID, c.IdempotencyKey, c.DeduplicationKey, key, limit, c.Priority, c.RunAt, domain.RequestedTaskExpiry(c.Context))
	}
	got := p.batches.answers(t, p.batches.tasks.EnqueueMany(creates))
	want := p.singles.answers(t, enqueueEach(p.singles.tasks, creates))
	for i := range creates {
		if got[i] != want[i] {
			t.Fatalf("create %d of a batch of %d:\nin the batch %s\nby itself    %s", i+1, len(creates), got[i], want[i])
		}
		what, _, _ := strings.Cut(want[i], ": ")
		switch {
		case !strings.HasPrefix(want[i], "{"):
		case !strings.Contains(want[i], fmt.Sprintf(`%q:"%d"`, madeBy, p.creates-len(creates)+i+1)):
			what = "the task of an earlier create"
		case strings.Contains(want[i], fmt.Sprintf(`"lastKnownLocation":%q`, domain.LocationPending)):
			what = "a ready task"
		default:
			what = "a delayed task"
		}
		p.seen[what]++
	}
}

// changeSome does the same to the same task on both nodes: it cancels it or deletes it.
func (p *batchTwins) changeSome(t *testing.T) {
	t.Helper()
	numbers := slices.Sorted(maps.Values(p.singles.made))
	if len(numbers) == 0 {
		return
	}
	number, what := numbers[p.r.IntN(len(numbers))], p.r.IntN(2)
	var outcomes [2]error
	for i, w := range []*batchTwin{p.batches, p.singles} {
		for id, made := range w.made {
			if made != number {
				continue
			}
			if what == 0 {
				outcomes[i] = w.tasks.DeleteTask(context.Background(), id)
				continue
			}
			task, err := w.tasks.Get(context.Background(), id)
			if err == nil {
				_, err = w.tasks.CancelTask(context.Background(), cancelOf(task, cancelReason))
			}
			outcomes[i] = err
		}
	}
	p.note("change %d of the task of create %s: %v", what, number, outcomes[1])
	if domain.CodeOf(outcomes[0]) != domain.CodeOf(outcomes[1]) {
		t.Fatalf("change %d of the task of create %s: %v in one node and %v in the other", what, number, outcomes[0], outcomes[1])
	}
}

// pass lets the same time pass on both nodes, with the sweeps that belong to it.
func (p *batchTwins) pass(t *testing.T) {
	t.Helper()
	step := []time.Duration{time.Second, time.Minute, 90 * time.Minute, 50 * time.Hour}[p.r.IntN(4)]
	p.note("%v pass", step)
	for _, w := range []*batchTwin{p.batches, p.singles} {
		w.clock.Add(int64(step))
		for _, shard := range w.shards {
			if shard.leader != nil {
				shard.leader.epoch.Add(1)
			}
			if err := shard.repo.ensureLeaderDispatch(context.Background()); err != nil {
				t.Fatal(err)
			}
			if _, err := shard.reaper.ttlSweep(context.Background()); err != nil {
				t.Fatal(err)
			}
			if _, err := shard.db.sweepAbsolute(context.Background(), 10_000); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// work lets a worker take some tasks of a queue on both nodes, and give up half of
// them. It has to get the same tasks in the same order.
func (p *batchTwins) work(t *testing.T) {
	t.Helper()
	q, n := batchQueues[p.r.IntN(len(batchQueues))], 1+p.r.IntN(6)
	p.note("claim %d of %s of %q", n, q.cmd, q.tenant)
	var got [2][]string
	for i, w := range []*batchTwin{p.batches, p.singles} {
		tasks, err := w.tasks.ClaimMany(context.Background(), countWorker, []domain.Command{q.cmd}, 1_000_000, n, 50, 3, q.tenant)
		if err != nil {
			t.Fatal(err)
		}
		for j, task := range tasks {
			got[i] = append(got[i], w.made[task.ID])
			if j%2 == 0 {
				continue
			}
			if _, err := w.tasks.Nack(context.Background(), task.ID, countWorker, q.tenant, coretask.Nack{NotRetryable: true, Reason: failureText}, coretask.Limits{}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !slices.Equal(got[0], got[1]) {
		t.Fatalf("a claim of %d tasks of %s of %q got those of the creates %v, and %v where they came one by one", n, q.cmd, q.tenant, got[0], got[1])
	}
	p.seen["a claimed task"] += len(got[0])
}

// check compares what the two nodes hold.
func (p *batchTwins) check(t *testing.T, inOrder bool) {
	t.Helper()
	got, want := p.batches.facts(t), p.singles.facts(t)
	for i := range max(len(got), len(want)) {
		if i >= len(got) || i >= len(want) || got[i] != want[i] {
			t.Fatalf("the stores differ:\nafter the batches %q\nafter the singles %q", slices.Concat(got, []string{""})[min(i, len(got))], slices.Concat(want, []string{""})[min(i, len(want))])
		}
	}
	for i, shard := range p.batches.shards {
		turns := p.batches.turns(t, shard)
		if inOrder && !slices.IsSorted(turns) {
			t.Fatalf("the tasks of shard %d stand in the order of the creates %v", i, turns)
		}
		if single := p.singles.turns(t, p.singles.shards[i]); len(p.batches.shards) == 1 && !slices.Equal(turns, single) {
			t.Fatalf("the tasks stand in the order of the creates %v, and %v where they came one by one", turns, single)
		}
	}
	requireCounted(t, "after the batches", p.batches.waiting, p.batches.dbs()...)
	requireCounted(t, "after the singles", p.singles.waiting, p.singles.dbs()...)
}

// TestABatchIsItsCreatesOneByOne: two nodes get the same creates, one of them in
// batches and the other one after another. Whatever these creates bring, the answers
// are the same, and so is everything in the two stores.
func TestABatchIsItsCreatesOneByOne(t *testing.T) {
	seeds := uint64(12)
	if testing.Short() {
		seeds = 2
	}
	seen := map[string]int{}
	var mu sync.Mutex
	t.Run("seeds", func(t *testing.T) {
		for _, shards := range []int{1, 3} {
			for mode, replicated := range worldModes {
				for seed := range seeds {
					t.Run(fmt.Sprintf("%s with %d shards/%d", mode, shards, seed), func(t *testing.T) {
						t.Parallel()
						twins := playBatches(t, shards, replicated, seed)
						mu.Lock()
						defer mu.Unlock()
						for what, n := range twins.seen {
							seen[what] += n
						}
					})
				}
			}
		}
	})
	t.Logf("what the creates got: %v", seen)
	for _, what := range []string{
		"a ready task", "a delayed task", "the task of an earlier create", "a claimed task",
		domain.ErrTaskIDConflict.Code, domain.ErrTaskExpired.Code, domain.ErrQueueFull.Code, domain.ErrAbsoluteExpiryCapacity.Code,
		domain.ErrInvalidRequest.Code, domain.ErrFeatureUnavailable.Code,
	} {
		if seen[what] == 0 {
			t.Errorf("the test is not worth much: no create got %q", what)
		}
	}
}

func playBatches(t *testing.T, shards int, replicated bool, seed uint64) *batchTwins {
	t.Helper()
	// With several shards the ID of a task decides which budget it counts in, and the
	// two nodes choose different IDs.
	budget := 5
	if shards > 1 {
		budget = 1000
	}
	quota := []int64{0, 9, 30}[seed%3]
	p := &batchTwins{
		r: rand.New(rand.NewPCG(seed, 934)), seen: map[string]int{}, due: map[int64]bool{},
		batches: newBatchTwin(t, "in batches", shards, replicated, quota, budget),
		singles: newBatchTwin(t, "one by one", shards, replicated, quota, budget),
	}
	p.singles.clock.Store(p.batches.clock.Load())
	defer func() {
		if t.Failed() {
			for _, line := range p.log[max(0, len(p.log)-40):] {
				t.Log(line)
			}
		}
	}()
	for range 60 {
		switch p.r.IntN(8) {
		case 0, 1:
			p.changeSome(t)
		case 2:
			p.pass(t)
		case 3:
			if shards == 1 {
				p.work(t)
			}
		default:
			p.createSome(t)
		}
		p.check(t, shards > 1)
	}
	if got, want := p.batches.overBudget(t), p.singles.overBudget(t); got != want || int(want) != p.seen[domain.ErrAbsoluteExpiryCapacity.Code] {
		t.Fatalf("%v creates are counted as refused by the budget for deadlines, and %v where they came one by one, want %d", got, want, p.seen[domain.ErrAbsoluteExpiryCapacity.Code])
	}
	return p
}

// ---------------- the commits ----------------

// plainCreates returns n creates that bring neither a key nor an ID.
func plainCreates(cmd domain.Command, n int) []coretask.Create {
	creates := make([]coretask.Create, n)
	for i := range creates {
		creates[i] = coretask.Create{Context: context.Background(), Command: cmd, Payload: `{}`, MaxAttempts: 3, TenantID: countTenant}
	}
	return creates
}

// countCommits returns how many commits each shard makes while do runs.
func countCommits(w *waitingWorld, do func()) []int {
	commits := make([]int, len(w.shards))
	for i, shard := range w.shards {
		shard.db.onWrite = func() { commits[i]++ }
		defer func() { shard.db.onWrite = nil }()
	}
	do()
	return commits
}

func mustCreateAll(t *testing.T, created []coretask.Created) {
	t.Helper()
	for i, c := range created {
		if c.Err != nil || c.Task == nil {
			t.Fatalf("item %d: %+v, %v", i, c.Task, c.Err)
		}
	}
}

// TestABatchTakesOneCommitForEachShard: that is what a batch is for.
func TestABatchTakesOneCommitForEachShard(t *testing.T) {
	const cmd = domain.Command("counted")
	onShard := func(w *waitingWorld, shard int, name string) string {
		for i := 0; ; i++ {
			if id := fmt.Sprint(name, i); w.tasks.shardOf(id) == shard {
				return id
			}
		}
	}
	named := func(ids ...string) []coretask.Create {
		creates := plainCreates(cmd, len(ids))
		for i, id := range ids {
			creates[i].TaskID = id
		}
		return creates
	}
	big := plainCreates(cmd, 8)
	for i := range big {
		big[i].Payload = `"` + strings.Repeat("x", maxCreateBytes/4) + `"`
	}
	delayed := plainCreates(cmd, 50)
	for i := range delayed {
		if i%3 == 0 {
			delayed[i].RunAt = time.Now().Add(time.Hour)
		}
	}
	for name, tc := range map[string]struct {
		shards  int
		creates func(w *waitingWorld) []coretask.Create
		want    []int
	}{
		"fifty tasks":                    {1, func(*waitingWorld) []coretask.Create { return plainCreates(cmd, 50) }, []int{1}},
		"fifty tasks in three shards":    {3, func(*waitingWorld) []coretask.Create { return plainCreates(cmd, 50) }, []int{1, 1, 1}},
		"some of them delayed":           {1, func(*waitingWorld) []coretask.Create { return delayed }, []int{1}},
		"with IDs":                       {1, func(*waitingWorld) []coretask.Create { return named("a", "b", "c", "d") }, []int{1}},
		"an ID twice":                    {1, func(*waitingWorld) []coretask.Create { return named("a", "b", "a") }, []int{1}},
		"a new task after an ID twice":   {1, func(*waitingWorld) []coretask.Create { return named("a", "b", "a", "c") }, []int{2}},
		"an ID three times, four of all": {1, func(*waitingWorld) []coretask.Create { return named("a", "a", "a", "b") }, []int{2}},
		"on two of three shards": {3, func(w *waitingWorld) []coretask.Create {
			return named(onShard(w, 0, "p"), onShard(w, 2, "q"), onShard(w, 0, "r"), onShard(w, 2, "s"))
		}, []int{1, 0, 1}},
		"two MiB": {1, func(*waitingWorld) []coretask.Create { return big }, []int{2}},
		"nothing": {1, func(*waitingWorld) []coretask.Create { return nil }, []int{0}},
	} {
		for mode, replicated := range worldModes {
			t.Run(name+", "+mode, func(t *testing.T) {
				t.Parallel()
				w := newWaitingWorld(t, tc.shards, replicated, 0)
				w.settle(t)
				creates := tc.creates(w)
				var created []coretask.Created
				commits := countCommits(w, func() { created = w.tasks.EnqueueMany(creates) })
				mustCreateAll(t, created)
				if len(created) != len(creates) || !slices.Equal(commits, tc.want) {
					t.Fatalf("%d creates took %v commits and have %d answers, want %v", len(creates), commits, len(created), tc.want)
				}
				requireCounted(t, "after the batch", w.waiting, w.dbs()...)
			})
		}
	}
}

// TestTheRepositoryOfAShardCreatesABatch: a node with one shard has no
// ShardedTaskRepository.
func TestTheRepositoryOfAShardCreatesABatch(t *testing.T) {
	f := newChangeFixture(t)
	writes := 0
	f.db.onWrite = func() { writes++ }
	created := f.repo.EnqueueMany(plainCreates("one-shard", 5))
	f.db.onWrite = nil
	mustCreateAll(t, created)
	if writes != 1 {
		t.Fatalf("%d commits", writes)
	}
	for i, c := range created {
		if got := f.claim(t, "one-shard"); got.ID != c.Task.ID {
			t.Fatalf("claim %d got %s, want %s", i, got.ID, c.Task.ID)
		}
	}
}

// ---------------- what goes wrong ----------------

// TestTheOutcomeOfACommitIsThatOfItsTasks: when a shard cannot commit, every task of the
// batch that it was to write has that answer, and the other shards write theirs.
func TestTheOutcomeOfACommitIsThatOfItsTasks(t *testing.T) {
	unsure := domain.ErrOutcomeUnknown.Withf("nobody answered")
	w := newWaitingWorld(t, 3, true, 40)
	w.settle(t)
	w.shards[1].leader.before = func() error { return unsure }
	created := w.tasks.EnqueueMany(plainCreates("unsure", 30))
	failed := 0
	for i, c := range created {
		switch {
		case c.Err == nil && w.tasks.shardOf(c.Task.ID) != 1:
			if _, err := w.tasks.Get(context.Background(), c.Task.ID); err != nil {
				t.Fatalf("item %d: %v", i, err)
			}
		case errors.Is(c.Err, domain.ErrOutcomeUnknown) && c.Task == nil:
			failed++
		default:
			t.Fatalf("item %d: %+v, %v", i, c.Task, c.Err)
		}
	}
	if failed == 0 || failed == len(created) {
		t.Fatalf("%d of %d tasks were to go to the shard that fails", failed, len(created))
	}
	// Their places in the queue are free again.
	requireCounted(t, "after the batch", w.waiting, w.dbs()...)
	if free := 40 - (len(created) - failed); len(w.tasks.EnqueueMany(plainCreates("unsure", free))) != free {
		t.Fatal("answers are missing")
	}
	if got := w.waiting.Of("unsure", countTenant); got.Ready != 40 {
		t.Fatalf("%+v wait, want as many as the queue may hold", got)
	}
}

// TestABatchBelongsToOneLeadership: a create that was decided under one leadership is not
// written in the next one, although this node leads again. Another leader may have
// used the key in between, and what the create has read does not say so.
func TestABatchBelongsToOneLeadership(t *testing.T) {
	const cmd = domain.Command("one-leadership")
	w := newWaitingWorld(t, 1, true, 10)
	w.settle(t)
	shard := w.shards[0]
	shard.db.SetTopicPolicyReader(expiryPolicyReader(func(_ context.Context, tenant, name string) (queuetopic.Topic, error) {
		if name == "elections" {
			shard.leader.epoch.Add(1)
		}
		return queuetopic.Topic{}, &queuetopic.NotFoundError{TopicID: tenant + "." + name}
	}))
	creates := plainCreates(cmd, 3)
	creates[0].IdempotencyKey, creates[2].Command = "key", "elections"
	commits := countCommits(w, func() {
		for i, c := range w.tasks.EnqueueMany(creates) {
			if !errors.Is(c.Err, ErrNotLeader) || c.Task != nil {
				t.Fatalf("item %d: %+v, %v", i, c.Task, c.Err)
			}
		}
	})
	if commits[0] != 0 {
		t.Fatalf("%d commits", commits[0])
	}
	w.settle(t)
	requireCounted(t, "after the batch", w.waiting, w.dbs()...)
	mustCreateAll(t, w.tasks.EnqueueMany(creates[:2]))
}

// TestANodeThatDoesNotLeadCreatesNothing: every item says so, with the address of the
// leader, because the whole batch can go there.
func TestANodeThatDoesNotLeadCreatesNothing(t *testing.T) {
	w := newWaitingWorld(t, 1, true, 10)
	w.settle(t)
	w.shards[0].leader.lose(t, w.shards[0].db)
	for i, c := range w.tasks.EnqueueMany(plainCreates("elsewhere", 3)) {
		hint, ok := errors.AsType[*NotLeaderError](c.Err)
		if !ok || hint.LeaderURL == "" || c.Task != nil {
			t.Fatalf("item %d: %+v, %v", i, c.Task, c.Err)
		}
	}
}

// TestADeadlineKeepsBackOnlyItsOwnTask: the deadline of one task passes, or the budget for
// deadlines is used up, between the decision and the commit. Then the store refuses the
// commit as a whole, and all the others are written without that task.
func TestADeadlineKeepsBackOnlyItsOwnTask(t *testing.T) {
	const tasks = 9
	for late := range tasks {
		t.Run(fmt.Sprint("item ", late), func(t *testing.T) {
			t.Parallel()
			w := newWaitingWorld(t, 1, true, 0)
			w.settle(t)
			db := w.shards[0].db
			creates := plainCreates(absoluteTestTopic, tasks)
			for i := range creates {
				ends := w.now().Add(time.Hour)
				if i == late {
					ends = w.now().Add(time.Minute)
				}
				creates[i].TenantID = "tenant-a"
				creates[i].Context = domain.WithTaskExpiry(creates[i].Context, ends)
			}
			// The batch has decided about everything once it asks for the last command.
			creates = append(creates, plainCreates("the-end", 1)...)
			db.SetTopicPolicyReader(expiryPolicyReader(func(ctx context.Context, tenant, name string) (queuetopic.Topic, error) {
				if name == "the-end" {
					w.clock.Add(int64(2 * time.Minute))
				}
				return worldTopics(ctx, tenant, name)
			}))
			created := w.tasks.EnqueueMany(creates)
			for i, c := range created {
				if refused := errors.Is(c.Err, domain.ErrTaskExpired); refused != (i == late) || !refused && c.Err != nil {
					t.Errorf("item %d: %+v, %v", i, c.Task, c.Err)
				}
			}
			if n, err := db.absoluteCount(); err != nil || n != tasks-1 {
				t.Fatalf("%d tasks have a deadline, %v", n, err)
			}
			requireCounted(t, "after the batch", w.waiting, w.dbs()...)
		})
	}
}

// TestAQueueThatFillsUpInABatchTakesTheFirstOnes: also when they lie in several shards.
func TestAQueueThatFillsUpInABatchTakesTheFirstOnes(t *testing.T) {
	const quota = 7
	w := newWaitingWorld(t, 3, false, quota)
	creates := plainCreates("full", 20)
	for i := range creates {
		if i%3 == 0 {
			creates[i].Command = "empty"
		}
	}
	taken := 0
	for i, c := range w.tasks.EnqueueMany(creates) {
		full := creates[i].Command == "full" && taken == quota
		if full != errors.Is(c.Err, domain.ErrQueueFull) || !full && c.Err != nil {
			t.Fatalf("item %d, with %d tasks in the queue: %v", i, taken, c.Err)
		}
		if creates[i].Command == "full" && !full {
			taken++
		}
	}
	requireCounted(t, "after the batch", w.waiting, w.dbs()...)
}

// TestThePlacesOfABatchBecomeItsTasks in the commit. If they did a moment later, the
// tasks would count twice until then, and a queue with room would refuse a create.
func TestThePlacesOfABatchBecomeItsTasks(t *testing.T) {
	w := newWaitingWorld(t, 1, false, 4)
	repo, creates := w.shards[0].repo, plainCreates("first", 3)
	arrivals := make([]*arrival, len(creates))
	for i := range creates {
		_, a, err := repo.decide(fmt.Sprint("task-", i), &creates[i], createKeys{})
		if err != nil {
			t.Fatal(err)
		}
		arrivals[i] = &a
	}
	if err := repo.commitArrivals(arrivals); err != nil {
		t.Fatal(err)
	}
	// Nobody has given a place back yet.
	next := repo.EnqueueMany(plainCreates("first", 2))
	if next[0].Err != nil || !errors.Is(next[1].Err, domain.ErrQueueFull) {
		t.Fatalf("a queue with three of four tasks answers the next two creates with %v and %v", next[0].Err, next[1].Err)
	}
}

// mustPanic runs do, which has to panic, and goes on as the server does.
func mustPanic(t *testing.T, do func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Error("nothing panicked, so this test sees nothing")
		}
	}()
	do()
}

// TestACreateThatPanicsLeavesNothingBehind: the server answers a panic and goes on. So the
// queue still has all of its places, and nobody waits for the keys of the creates.
func TestACreateThatPanicsLeavesNothingBehind(t *testing.T) {
	const quota = 3
	for how, create := range map[string]func(*waitingWorld, []coretask.Create) []coretask.Created{
		"in a batch": func(w *waitingWorld, creates []coretask.Create) []coretask.Created {
			return w.tasks.EnqueueMany(creates)
		},
		"one by one": func(w *waitingWorld, creates []coretask.Create) []coretask.Created {
			return enqueueEach(w.tasks, creates)
		},
	} {
		for where, arm := range map[string]func(db *DB, last context.Context){
			"in the decision about the last one": func(db *DB, last context.Context) {
				db.SetTopicPolicyReader(expiryPolicyReader(func(ctx context.Context, tenant, name string) (queuetopic.Topic, error) {
					if ctx == last {
						panic("the policy")
					}
					return worldTopics.Get(ctx, tenant, name)
				}))
			},
			"in the commit": func(db *DB, _ context.Context) { db.onWrite = func() { panic("the commit") } },
		} {
			t.Run(how+", "+where, func(t *testing.T) {
				w := newWaitingWorld(t, 1, false, quota)
				creates, db := plainCreates("first", quota), w.shards[0].db
				for i := range creates {
					creates[i].IdempotencyKey = fmt.Sprint("key-", i)
				}
				creates[quota-1].Context = t.Context()
				arm(db, t.Context())
				mustPanic(t, func() { create(w, creates) })
				db.onWrite = nil
				db.SetTopicPolicyReader(worldTopics)
				mustCreateAll(t, create(w, creates))
				requireCounted(t, "after the panic", w.waiting, w.dbs()...)
			})
		}
	}
}

// TestAPanicWaitsForTheOtherShards: it gives the keys of the batch back, and another shard
// must not write under them any more.
func TestAPanicWaitsForTheOtherShards(t *testing.T) {
	w := newWaitingWorld(t, 2, false, 0)
	creates := plainCreates("first", 2)
	for shard := range creates {
		creates[shard].TaskID = w.tasks.idOnShard(shard)
	}
	panics := make(chan struct{})
	w.shards[0].db.onWrite = func() { <-panics }
	w.shards[1].db.onWrite = func() { close(panics); panic("the commit") }
	mustPanic(t, func() { w.tasks.EnqueueMany(creates) })
	if _, err := w.shards[0].db.Get(KeyTask(creates[0].TaskID)); err != nil {
		t.Errorf("the panic went on before the first shard had written its task: %v", err)
	}
}

// TestTheKeysOfABatchCount once for each new task with an idempotency key. The walk that
// forgets the keys goes by that number, so that it does not fall behind the creates
// (keyWalk).
func TestTheKeysOfABatchCount(t *testing.T) {
	f := newKeyFixture(t)
	f.mustCreate(t.Context(), "a", "old")
	added := func(want int64, keys ...string) []coretask.Created {
		t.Helper()
		creates := plainCreates("a", len(keys))
		for i, key := range keys {
			creates[i].IdempotencyKey, creates[i].TenantID = key, keyTenant
		}
		before := f.db.keysAdded.Load()
		created := f.repo.EnqueueMany(creates)
		if got := f.db.keysAdded.Load() - before; got != want {
			t.Errorf("a batch with the keys %q counts as %d keys, want %d", keys, got, want)
		}
		return created
	}
	mustCreateAll(t, added(2, "new-1", "old", "", "new-2", "new-1"))
	f.leader.before = func() error { return errRefused }
	for i, c := range added(0, "new-3", "new-4") {
		if !errors.Is(c.Err, errRefused) {
			t.Errorf("item %d of a batch that was not written: %+v, %v", i, c.Task, c.Err)
		}
	}
}

// ---------------- at the same time ----------------

// TestBatchesWithTheSameKeysDoNotWaitForEachOther: batches that name the same keys in any
// order, and single creates beside them, all come to an end, and every key has made
// one task.
func TestBatchesWithTheSameKeysDoNotWaitForEachOther(t *testing.T) {
	const cmd, keys, clients, rounds = domain.Command("same-keys"), 24, 8, 40
	for mode, replicated := range worldModes {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			w := newWaitingWorld(t, 3, replicated, 0)
			w.settle(t)
			tasks := make([]sync.Map, rounds)
			done := make(chan struct{})
			var all sync.WaitGroup
			for client := range clients {
				all.Go(func() {
					r := rand.New(rand.NewPCG(uint64(client), 934))
					for round := range rounds {
						creates := plainCreates(cmd, keys)
						for i, n := range r.Perm(keys) {
							name := fmt.Sprintf("%d-%d", round, n)
							switch n % 3 {
							case 0:
								creates[i].TaskID = name
							case 1:
								creates[i].IdempotencyKey = coretask.TenantIdempotencyKey(countTenant, name)
							default:
								creates[i].DeduplicationKey = name
							}
							creates[i].Payload = strconv.Itoa(n)
						}
						created := w.tasks.EnqueueMany
						if client%4 == 0 {
							created = func(creates []coretask.Create) []coretask.Created { return enqueueEach(w.tasks, creates) }
						}
						for i, c := range created(creates) {
							if c.Err != nil {
								t.Errorf("item %d: %v", i, c.Err)
								return
							}
							if id, known := tasks[round].LoadOrStore(creates[i].Payload, c.Task.ID); known && id != c.Task.ID {
								t.Errorf("key %s of round %d has made the tasks %s and %s", creates[i].Payload, round, id, c.Task.ID)
							}
						}
					}
				})
			}
			go func() { all.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(2 * wait.DefaultTimeout):
				t.Fatal("the batches wait for each other")
			}
			if got := w.waiting.Of(cmd, countTenant); got.Ready != keys*rounds {
				t.Fatalf("%+v wait, want one task for each of %d keys", got, keys*rounds)
			}
			requireCounted(t, "after the batches", w.waiting, w.dbs()...)
		})
	}
}

// TestACreateWaitsForTheBatchWithItsKey: while a batch commits, a create with a key of one of
// its items, in another batch or alone, waits and then finds the task.
func TestACreateWaitsForTheBatchWithItsKey(t *testing.T) {
	const cmd = domain.Command("one-key")
	by := map[string]func(c *coretask.Create){
		"ID":                func(c *coretask.Create) { c.TaskID = "k" },
		"idempotency key":   func(c *coretask.Create) { c.IdempotencyKey = coretask.TenantIdempotencyKey(countTenant, "k") },
		"deduplication key": func(c *coretask.Create) { c.DeduplicationKey = "k" },
	}
	for key, give := range by {
		for name, orders := range map[string][2]bool{"a create after a batch": {true, false}, "a batch after a create": {false, true}, "two batches": {true, true}} {
			t.Run(name+", "+key, func(t *testing.T) {
				f := newChangeFixture(t)
				var got [2]coretask.Created
				create := func(n int) func() error {
					return func() error {
						creates := plainCreates(cmd, 3)
						creates[1].Context = domain.WithTaskMetadata(creates[1].Context, map[string]string{madeBy: strconv.Itoa(n)})
						give(&creates[1])
						if orders[n] {
							got[n] = f.repo.EnqueueMany(creates)[1]
						} else {
							got[n] = enqueueEach(f.repo, creates[1:2])[0]
						}
						return got[n].Err
					}
				}
				if first, second := interleave(f.db, create(0), create(1)); first != nil || second != nil {
					t.Fatalf("%v, %v", first, second)
				}
				for n, c := range got {
					if c.Task.ID != got[0].Task.ID || c.Task.Metadata[madeBy] != "0" {
						t.Fatalf("create %d got %+v, want the task that create 0 has made", n, c.Task)
					}
				}
			})
		}
	}
}
