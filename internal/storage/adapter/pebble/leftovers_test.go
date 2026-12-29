package pebble

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/core/fanout"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/internal/core/schedule"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// This file holds the store to one rule: what is there because of a task goes
// when the task does. The other tests look at one kind of key each, so a kind
// that nobody ever removes is found by none of them (#928).

const (
	leftoverTenant = "tenant-a"
	// The queue of a task says by the beginning of its name what its topic wants.
	deadlineQueue = "deadline-"
	copiedQueue   = "copied-"
	sourceQueue   = "source-"

	dayLong        = 24 * time.Hour
	auditRetention = 90 * dayLong
)

// leftoverTopics is the catalog of a leftoverWorld.
var leftoverTopics = expiryPolicyReader(func(_ context.Context, tenant, name string) (queuetopic.Topic, error) {
	topic := queuetopic.Topic{TenantID: tenant, TopicName: name, UpdatedAt: time.Unix(0, 0), Policy: serverPolicy}
	switch {
	case strings.HasPrefix(name, deadlineQueue):
		topic.Policy.AbsoluteExpiry = true
	case strings.HasPrefix(name, sourceQueue):
		topic.Policy.DeadLetterTopicRef = copiedQueue + strings.TrimPrefix(name, sourceQueue)
	case !strings.HasPrefix(name, copiedQueue):
		return queuetopic.Topic{}, &queuetopic.NotFoundError{TopicID: tenant + "." + name}
	}
	return topic, nil
})

// leftoverWorld is a node with several shards on which tasks come and go in
// every way there is.
type leftoverWorld struct {
	*waitingWorld
	t         *testing.T
	schedules *ScheduleStore
	audits    []*auditWalk
	// ways says of everything that a task was known by, its ID and its keys,
	// how that task came and went.
	ways map[string]string
	way  string
}

func newLeftoverWorld(t *testing.T, replicated bool) *leftoverWorld {
	t.Helper()
	w := &leftoverWorld{waitingWorld: newWaitingWorld(t, 3, replicated, 0), t: t, ways: map[string]string{}}
	w.schedules = NewScheduleStore(w.shards[0].db)
	for i, shard := range w.shards {
		shard.db.SetTopicPolicyReader(leftoverTopics)
		w.results.shards[i].clock = w.now
		w.audits = append(w.audits, &auditWalk{db: shard.db, keep: auditRetention})
	}
	return w
}

func (w *leftoverWorld) must(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatalf("a task %s: %v", w.way, err)
	}
}

func (w *leftoverWorld) pass(d time.Duration) { w.clock.Add(int64(d)) }

// known notes the names that a task has.
func (w *leftoverWorld) known(names ...string) {
	for _, name := range names {
		w.ways[name] = w.way
	}
}

// newTask is a create of a client.
type newTask struct {
	idempotencyKey, deduplicationKey, concurrencyKey, id string
	delay                                                time.Duration
}

// enqueuer is the repository, or one shard of it.
type enqueuer interface {
	Enqueue(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, maxAttempts int, idempotencyKey, deduplicationKey, taskID string, visibleAt time.Time, tenantID string) (*domain.Task, error)
}

func (w *leftoverWorld) enqueue(ctx context.Context, tasks enqueuer, queue domain.Command, n newTask) *domain.Task {
	w.t.Helper()
	if strings.HasPrefix(string(queue), deadlineQueue) {
		ctx = coretask.WithExpiry(ctx, w.now().Add(time.Hour))
	}
	ctx = coretask.WithConcurrency(ctx, n.concurrencyKey, 0)
	visibleAt := time.Time{}
	if n.delay > 0 {
		visibleAt = w.now().Add(n.delay)
	}
	task, err := tasks.Enqueue(ctx, queue, `{}`, 3, "", 2, n.idempotencyKey, n.deduplicationKey, n.id, visibleAt, leftoverTenant)
	w.must(err)
	return task
}

// wayIn is a way in which a task comes into the store. key is a name that no other
// task has, and create passes it to known if it uses it.
type wayIn struct {
	name, queue string
	create      func(w *leftoverWorld, queue domain.Command, key string) *domain.Task
}

// created is a way that is one create with the fields that fill returns.
func created(fill func(key string) newTask) func(*leftoverWorld, domain.Command, string) *domain.Task {
	return func(w *leftoverWorld, queue domain.Command, key string) *domain.Task {
		w.t.Helper()
		w.known(key)
		return w.enqueue(context.Background(), w.tasks, queue, fill(key))
	}
}

func withTenantKey(key string) newTask {
	return newTask{idempotencyKey: coretask.TenantIdempotencyKey(leftoverTenant, key)}
}

var waysIn = []wayIn{
	{"created with nothing", "", created(func(string) newTask { return newTask{} })},
	{"created with an idempotency key", "", created(withTenantKey)},
	{"created with an idempotency key and a token for one event type", "", created(func(key string) newTask {
		return newTask{idempotencyKey: coretask.BindingIdempotencyKey(leftoverTenant, "order-paid", key)}
	})},
	{"created with an idempotency key before v0.5.16", "", created(func(key string) newTask { return newTask{idempotencyKey: key} })},
	{"created with a deduplication key", "", created(func(key string) newTask { return newTask{deduplicationKey: key} })},
	{"created with a concurrency key", "", created(func(key string) newTask { return newTask{concurrencyKey: key} })},
	{"created with a concurrency key and an idempotency key", "", created(func(key string) newTask {
		n := withTenantKey(key)
		n.concurrencyKey = key
		return n
	})},
	{"created with a concurrency key and a deduplication key", "", created(func(key string) newTask {
		return newTask{concurrencyKey: key, deduplicationKey: key}
	})},
	{"created with an ID of its own", "", created(func(key string) newTask { return newTask{id: key} })},
	{"created with a delay and an idempotency key", "", created(func(key string) newTask {
		n := withTenantKey(key)
		n.delay = time.Minute
		return n
	})},
	{"created in a batch and with an idempotency key", "", func(w *leftoverWorld, queue domain.Command, key string) *domain.Task {
		w.known(key)
		made := w.tasks.EnqueueMany([]coretask.Create{{
			Context: context.Background(), Command: queue, Payload: `{}`, MaxAttempts: 2,
			IdempotencyKey: coretask.TenantIdempotencyKey(leftoverTenant, key), TenantID: leftoverTenant,
		}})
		w.must(made[0].Err)
		return made[0].Task
	}},
	{"created for the slot of a schedule", "", func(w *leftoverWorld, queue domain.Command, key string) *domain.Task { return w.fire(queue, key) }},
	{"copied to a dead-letter topic", sourceQueue, func(w *leftoverWorld, queue domain.Command, key string) *domain.Task { return w.copied(queue, key) }},
	{"published to a topic", "", func(w *leftoverWorld, topic domain.Command, key string) *domain.Task {
		return w.published(string(topic), key)
	}},
	{"created with a deadline and an ID of its own", deadlineQueue, created(func(key string) newTask { return newTask{id: key} })},
	{"created with a deadline and an idempotency key", deadlineQueue, created(withTenantKey)},
	{"created with a deadline and a deduplication key", deadlineQueue, created(func(key string) newTask { return newTask{deduplicationKey: key} })},
	{"created with a deadline, a concurrency key and an idempotency key", deadlineQueue, created(func(key string) newTask {
		n := withTenantKey(key)
		n.concurrencyKey = key
		return n
	})},
	{"created with a deadline and a delay", deadlineQueue, created(func(key string) newTask { return newTask{id: key, delay: time.Minute} })},
}

// fire creates the task of a slot of a schedule and records the slot, as the
// runner of the schedules does.
func (w *leftoverWorld) fire(queue domain.Command, key string) *domain.Task {
	w.t.Helper()
	slot := w.now().Truncate(time.Second)
	id := schedule.PhysicalID(leftoverTenant, key)
	stored, _, err := w.schedules.Upsert(context.Background(), schedule.Schedule{
		ScheduleID: id, TenantID: leftoverTenant, Name: key, Spec: schedule.Spec{Cron: "@every 1h", Command: string(queue)}, NextRunAt: slot,
	})
	w.must(err)
	w.known(schedule.SlotKey(id, slot))
	once := coretask.WithSingleUseKey(coretask.WithAcceptedPriority(context.Background()))
	task := w.enqueue(once, w.tasks.OnShard(0), queue, newTask{idempotencyKey: schedule.SlotKey(id, slot)})
	run := schedule.Run{Slot: slot, FiredAt: w.now(), TaskID: task.ID, Outcome: schedule.OutcomeFired}
	_, applied, err := w.schedules.Advance(context.Background(), id, schedule.Step{
		Version: stored.Version, Slot: slot, TaskID: task.ID, Next: slot.Add(time.Hour), Runs: []schedule.Run{run},
	})
	w.must(err)
	if !applied {
		w.t.Fatalf("a task %s: the slot was not recorded", w.way)
	}
	return task
}

// copied makes a dead letter in a queue that has a dead-letter topic, and returns
// the task that comes of it there.
func (w *leftoverWorld) copied(queue domain.Command, key string) *domain.Task {
	w.t.Helper()
	w.known(key)
	source := w.enqueue(context.Background(), w.tasks, queue, withTenantKey(key))
	w.known(source.ID)
	w.claim(source)
	w.nack(source, coretask.Nack{NotRetryable: true})
	page, err := w.tasks.ListTasks(context.Background(), domain.Command(copiedQueue+strings.TrimPrefix(string(queue), sourceQueue)), leftoverTenant, domain.QueueStateReady, nil, 10, "")
	w.must(err)
	if len(page.Tasks) != 1 {
		w.t.Fatalf("a task %s: %d copies", w.way, len(page.Tasks))
	}
	return w.stored(page.Tasks[0].ID)
}

// published gives a message to a new topic with one subscription, and returns the
// task that comes of it.
func (w *leftoverWorld) published(name, key string) *domain.Task {
	w.t.Helper()
	topic, err := queuetopic.New(leftoverTenant, name, testPolicy(1), w.now())
	w.must(err)
	storeTopic(w.t, w.publisher.catalog, topic)
	sub, err := queuetopic.NewSubscription(leftoverTenant, name, "billing", testPolicy(1), nil, w.now())
	w.must(err)
	storeSubscription(w.t, w.publisher.catalog, sub)
	w.known(key)
	out, err := w.publisher.Publish(context.Background(), fanout.Message{ID: key, Named: true, TenantID: leftoverTenant, Topic: name, Payload: `{}`})
	w.must(err)
	return w.stored(out.Tasks[0].ID)
}

// ---------- what happens to a task ----------

func (w *leftoverWorld) stored(id string) *domain.Task {
	w.t.Helper()
	task, err := w.tasks.Get(context.Background(), id)
	w.must(err)
	return task
}

// claim gives the task, which is the only one of its queue, to a worker. It lets
// the time pass that the task has to wait.
func (w *leftoverWorld) claim(task *domain.Task) {
	w.t.Helper()
	if coretask.AwaitsDelayedMove(w.stored(task.ID)) {
		w.pass(2 * time.Minute)
	}
	claimed, ok, err := w.tasks.Claim(context.Background(), countWorker, []domain.Command{task.Command}, 60, 50, 5, leftoverTenant)
	w.must(err)
	if !ok || claimed.ID != task.ID {
		w.t.Fatalf("a task %s: claimed %+v", w.way, claimed)
	}
}

func (w *leftoverWorld) nack(task *domain.Task, nack coretask.Nack) {
	w.t.Helper()
	_, err := w.tasks.Nack(context.Background(), task.ID, countWorker, leftoverTenant, nack, coretask.Limits{MaxAttempts: 5})
	w.must(err)
}

func (w *leftoverWorld) finish(task *domain.Task, status domain.TaskStatus) {
	w.t.Helper()
	_, err := w.results.Finish(context.Background(), submissionBy(countWorker, leftoverTenant, task.ID, status))
	w.must(err)
}

// administer is the request of an administrator, whose record the trail keeps.
func (w *leftoverWorld) administer(do func(ctx context.Context) error) {
	w.t.Helper()
	entry := audit.Open(audit.Subject{TenantID: leftoverTenant, Actor: "ops", Action: audit.TaskDelete, Target: w.way}, true, w.now)
	w.must(do(audit.NewContext(context.Background(), entry)))
}

func (w *leftoverWorld) cancel(task *domain.Task) {
	w.t.Helper()
	w.administer(func(ctx context.Context) error {
		_, err := w.tasks.CancelTask(ctx, cancelOf(task, cancelReason))
		return err
	})
}

func (w *leftoverWorld) delete(task *domain.Task) {
	w.t.Helper()
	w.administer(func(ctx context.Context) error { return w.tasks.DeleteTask(ctx, task.ID) })
}

func (w *leftoverWorld) purge(task *domain.Task, state domain.QueueState) {
	w.t.Helper()
	w.administer(func(ctx context.Context) error {
		purged, err := w.tasks.PurgeQueue(ctx, task.Command, leftoverTenant, state, 10)
		if err == nil && purged.Purged != 1 {
			err = fmt.Errorf("%d tasks were purged", purged.Purged)
		}
		return err
	})
}

func (w *leftoverWorld) sweepLeases() {
	w.t.Helper()
	for _, shard := range w.shards {
		_, err := shard.reaper.sweepLeases(context.Background())
		w.must(err)
	}
}

// wayOut is a way in which a task ends. For one that only a task with a deadline
// has, or only one without, deadline says so.
type wayOut struct {
	name     string
	deadline deadlineRule
	end      func(w *leftoverWorld, task *domain.Task)
}

type deadlineRule int

const (
	anyTask deadlineRule = iota
	onlyWithDeadline
	// notWithDeadline: a task with a deadline leaves nothing when it completes or
	// is cancelled, so there is nothing to do to it afterwards.
	notWithDeadline
)

var waysOut = []wayOut{
	{"completed", anyTask, func(w *leftoverWorld, task *domain.Task) {
		w.claim(task)
		w.finish(task, domain.StatusCompleted)
	}},
	{"failed", anyTask, func(w *leftoverWorld, task *domain.Task) {
		w.claim(task)
		w.finish(task, domain.StatusFailed)
	}},
	{"nacked for good", anyTask, func(w *leftoverWorld, task *domain.Task) {
		w.claim(task)
		w.nack(task, coretask.Nack{NotRetryable: true})
	}},
	{"nacked until no attempt was left", anyTask, func(w *leftoverWorld, task *domain.Task) {
		for range task.MaxAttempts {
			w.claim(task)
			w.nack(task, coretask.Nack{DelaySeconds: 5})
		}
	}},
	{"abandoned by its workers, which the reaper found", anyTask, func(w *leftoverWorld, task *domain.Task) {
		for range task.MaxAttempts {
			w.claim(task)
			w.pass(2 * time.Minute)
			w.sweepLeases()
		}
	}},
	{"abandoned by its workers, which a claim found", anyTask, func(w *leftoverWorld, task *domain.Task) {
		for range task.MaxAttempts {
			w.claim(task)
			w.pass(2 * time.Minute)
			_, claimed, err := w.tasks.Claim(context.Background(), countWorker, []domain.Command{task.Command}, 60, 50, 5, leftoverTenant)
			w.must(err)
			if claimed {
				w.t.Fatalf("a task %s: claimed before its retry was due", w.way)
			}
		}
	}},
	{"cancelled while it waited", anyTask, func(w *leftoverWorld, task *domain.Task) { w.cancel(task) }},
	{"cancelled by its worker", anyTask, func(w *leftoverWorld, task *domain.Task) {
		w.claim(task)
		w.cancel(task)
		w.finish(task, domain.StatusCancelled)
	}},
	{"cancelled when its worker gave it back", anyTask, func(w *leftoverWorld, task *domain.Task) {
		w.claim(task)
		w.cancel(task)
		w.nack(task, coretask.Nack{})
	}},
	{"cancelled when its lease ran out", anyTask, func(w *leftoverWorld, task *domain.Task) {
		w.claim(task)
		w.cancel(task)
		w.pass(2 * time.Minute)
		w.sweepLeases()
	}},
	{"deleted while it waited", anyTask, func(w *leftoverWorld, task *domain.Task) { w.delete(task) }},
	{"deleted after it completed", notWithDeadline, func(w *leftoverWorld, task *domain.Task) {
		w.claim(task)
		w.finish(task, domain.StatusCompleted)
		w.delete(task)
	}},
	{"deleted as a dead letter", anyTask, func(w *leftoverWorld, task *domain.Task) {
		w.claim(task)
		w.finish(task, domain.StatusFailed)
		w.delete(task)
	}},
	{"purged while it waited", anyTask, func(w *leftoverWorld, task *domain.Task) {
		state := domain.QueueStateReady
		if coretask.AwaitsDelayedMove(task) {
			state = domain.QueueStateDelayed
		}
		w.purge(task, state)
	}},
	{"purged as a dead letter", anyTask, func(w *leftoverWorld, task *domain.Task) {
		w.claim(task)
		w.finish(task, domain.StatusFailed)
		w.purge(task, domain.QueueStateDLQ)
	}},
	{"requeued as a dead letter and completed", anyTask, func(w *leftoverWorld, task *domain.Task) {
		w.claim(task)
		w.finish(task, domain.StatusFailed)
		_, err := w.tasks.RequeueDLQTask(context.Background(), task.ID)
		w.must(err)
		w.claim(task)
		w.finish(task, domain.StatusCompleted)
	}},
	{"deferred, taken back and completed", anyTask, func(w *leftoverWorld, task *domain.Task) {
		w.claim(task)
		_, err := w.tasks.Defer(context.Background(), task.ID, countWorker, leftoverTenant, coretask.Deferral{DelaySeconds: 5}, coretask.Limits{MaxAttempts: 5})
		w.must(err)
		w.claim(task)
		_, err = w.tasks.Release(context.Background(), w.stored(task.ID), coretask.Limits{MaxAttempts: 5})
		w.must(err)
		w.claim(task)
		w.finish(task, domain.StatusCompleted)
	}},
	{"cleaned up by its tenant", notWithDeadline, func(w *leftoverWorld, task *domain.Task) {
		w.claim(task)
		w.finish(task, domain.StatusCompleted)
		w.pass(dayLong + time.Minute)
		n, err := w.tasks.CleanupFinished(context.Background(), leftoverTenant, 1000, w.now())
		w.must(err)
		if n == 0 {
			w.t.Fatalf("a task %s: nothing was cleaned up", w.way)
		}
	}},
	{"left to its deadline while it waited", onlyWithDeadline, func(w *leftoverWorld, _ *domain.Task) { w.pass(2 * time.Hour) }},
	{"left to its deadline while it waited, which a claim found", onlyWithDeadline, func(w *leftoverWorld, task *domain.Task) {
		w.pass(2 * time.Hour)
		if _, claimed, err := w.tasks.Claim(context.Background(), countWorker, []domain.Command{task.Command}, 60, 50, 5, leftoverTenant); err != nil || claimed {
			w.t.Fatalf("a task %s: claimed %v, %v", w.way, claimed, err)
		}
	}},
	{"left to its deadline by its worker", onlyWithDeadline, func(w *leftoverWorld, task *domain.Task) {
		w.claim(task)
		w.pass(2 * time.Hour)
	}},
	{"left to its deadline as a dead letter", onlyWithDeadline, func(w *leftoverWorld, task *domain.Task) {
		w.claim(task)
		w.finish(task, domain.StatusFailed)
		w.pass(2 * time.Hour)
	}},
	{"put in the place of one with the same ID that was past its deadline", onlyWithDeadline, func(w *leftoverWorld, task *domain.Task) {
		w.pass(2 * time.Hour)
		w.sweep() // retires it, and from now on its ID is refused for a while
		w.pass(absoluteReplayWindow)
		again := w.enqueue(context.Background(), w.tasks, task.Command, newTask{id: task.ID})
		w.claim(again)
		w.finish(again, domain.StatusCompleted)
	}},
}

// ---------- the test ----------

// sweep is one tick of everything that removes old things.
func (w *leftoverWorld) sweep() (done int) {
	w.t.Helper()
	ctx := context.Background()
	for i, shard := range w.shards {
		for name, tick := range map[string]func(context.Context) (sweepResult, error){
			sweepLease: shard.reaper.leaseSweep, sweepTTLLabel: shard.reaper.ttlSweep, sweepRetention: shard.reaper.retentionSweep,
			sweepKeys:  shard.reaper.keySweep,
			sweepAudit: func(ctx context.Context) (sweepResult, error) { return w.audits[i].run(ctx, w.now()) },
		} {
			res, err := tick(ctx)
			if err != nil {
				w.t.Fatalf("sweep %s: %v", name, err)
			}
			done += res.done
		}
	}
	return done
}

// sweepAfter lets the time d pass and sweeps until there is nothing left to do.
func (w *leftoverWorld) sweepAfter(d time.Duration) {
	w.t.Helper()
	w.pass(d)
	for idle := 0; idle < 3; idle++ {
		if w.sweep() > 0 {
			idle = 0
		}
		w.pass(keyRound)
	}
}

// left returns what the store holds, and says of it which task is named there.
func (w *leftoverWorld) left(except ...string) []string {
	w.t.Helper()
	var left []string
	names := slices.Collect(maps.Keys(w.ways))
	for i, shard := range w.shards {
		for key, value := range storeContents(w.t, shard.db) {
			if key == absoluteCountKey && value == "0" || slices.ContainsFunc(except, func(prefix string) bool { return strings.HasPrefix(key, prefix) }) {
				continue
			}
			about := "no task by a name of it"
			if at := slices.IndexFunc(names, func(name string) bool { return strings.Contains(key, name) || strings.Contains(value, name) }); at >= 0 {
				about = "a task " + w.ways[names[at]]
			}
			left = append(left, fmt.Sprintf("shard %d: %.120q = %.80q: %s", i, key, value, about))
		}
	}
	slices.Sort(left)
	return left
}

func (w *leftoverWorld) deleteSchedules() {
	w.t.Helper()
	schedules, err := w.schedules.List(context.Background(), leftoverTenant)
	w.must(err)
	if len(schedules) == 0 {
		w.t.Error("there are no schedules, so the test did not see a slot")
	}
	for _, s := range schedules {
		w.must(w.schedules.Delete(context.Background(), leftoverTenant, s.Name))
	}
}

// deleteTopics deletes every topic with its subscriptions.
func (w *leftoverWorld) deleteTopics() {
	w.t.Helper()
	ctx, catalog := context.Background(), w.publisher.catalog
	page, err := catalog.List(ctx, leftoverTenant, 1000, "")
	w.must(err)
	for _, topic := range page.Topics {
		subs, err := catalog.Subscriptions(ctx, leftoverTenant, topic.TopicName, 10, "")
		w.must(err)
		for _, sub := range subs.Subscriptions {
			w.must(catalog.DeleteSubscription(ctx, leftoverTenant, topic.TopicName, sub.Name, func(context.Context) error { return nil }))
		}
		w.must(catalog.Delete(ctx, leftoverTenant, topic.TopicName))
	}
}

// TestNothingIsLeftOfATaskThatIsGone creates tasks in every way there is and ends
// each of them in every way, and lets time go by. What the store holds then is
// what a document says is kept longer, and that goes as well when its time comes.
func TestNothingIsLeftOfATaskThatIsGone(t *testing.T) {
	for mode, replicated := range worldModes {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			w := newLeftoverWorld(t, replicated)
			n := 0
			for _, in := range waysIn {
				deadline := in.queue == deadlineQueue
				if deadline && !replicated {
					continue // the standalone node of this test does not sync its commits
				}
				for _, out := range waysOut {
					if deadline && out.deadline == notWithDeadline || !deadline && out.deadline == onlyWithDeadline {
						continue
					}
					n++
					w.way = in.name + " and " + out.name
					key := "key-" + strconv.Itoa(n)
					task := in.create(w, domain.Command(in.queue+strconv.Itoa(n)), key)
					w.known(task.ID)
					out.end(w, task)
				}
			}
			t.Logf("%d tasks", n)
			w.sweepAfter(14*dayLong + time.Minute) // the longest retention: that of a dead letter
			w.sweepAfter(absoluteReplayWindow)     // and the key of a slot is kept no longer
			for _, left := range w.left(auditKeyPrefix, scheduleKeyPrefix, topicKeyPrefix, subscriptionKeyPrefix) {
				t.Error(left)
			}

			// The records of the administrators have a retention of their own. A schedule
			// and a topic stay until somebody deletes them.
			w.deleteSchedules()
			w.deleteTopics()
			w.sweepAfter(auditRetention)
			for _, left := range w.left() {
				t.Error(left)
			}
		})
	}
}
