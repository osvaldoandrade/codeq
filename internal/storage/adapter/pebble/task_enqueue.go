package pebble

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/bytedance/sonic"
	pebbledb "github.com/cockroachdb/pebble"
	"github.com/google/uuid"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Enqueue creates a task and returns it, or returns the task an idempotency
// or deduplication key resolves to. See EnqueueWithID.
func (r *TaskRepository) Enqueue(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, maxAttempts int, idempotencyKey, deduplicationKey, taskID string, visibleAt time.Time, tenantID string) (*domain.Task, error) {
	task, _, err := r.EnqueueWithReady(ctx, cmd, payload, priority, webhook, maxAttempts, idempotencyKey, deduplicationKey, taskID, visibleAt, tenantID)
	return task, err
}

// EnqueueWithReady is Enqueue with a fresh task ID, unless taskID names the
// task. It also reports whether the new task is immediately ready to claim.
func (r *TaskRepository) EnqueueWithReady(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, maxAttempts int, idempotencyKey, deduplicationKey, taskID string, visibleAt time.Time, tenantID string) (*domain.Task, bool, error) {
	if taskID != "" {
		if idempotencyKey != "" {
			return nil, false, domain.ErrTaskIDWithIdempotency
		}
		if deduplicationKey != "" {
			return nil, false, domain.ErrTaskIDWithDeduplication
		}
		return r.EnqueueNamed(ctx, taskID, cmd, payload, priority, webhook, maxAttempts, visibleAt, tenantID)
	}
	return r.EnqueueWithID(ctx, uuid.NewString(), cmd, payload, priority, webhook, maxAttempts, idempotencyKey, deduplicationKey, visibleAt, tenantID)
}

// EnqueueNamed creates a task under an ID the client chose. If a task with
// that ID exists, a caller of its tenant gets it back unchanged and any other
// caller gets domain.ErrTaskIDConflict without the task. The ID's stripe is
// held from the lookup to the commit, so two creates of one ID never both
// write. The lookup comes after the leader gate: a new leader first applies
// the creates its predecessor acknowledged.
func (r *TaskRepository) EnqueueNamed(ctx context.Context, id string, cmd domain.Command, payload string, priority int, webhook string, maxAttempts int, visibleAt time.Time, tenantID string) (*domain.Task, bool, error) {
	defer r.db.lockKey(KeyTask(id)).Unlock()
	return r.create(id, &coretask.Create{
		Context: ctx, Command: cmd, Payload: payload, Priority: priority, Webhook: webhook, MaxAttempts: maxAttempts,
		TaskID: id, RunAt: visibleAt, TenantID: tenantID,
	}, createKeys{})
}

// namedTask returns the task with the ID that c names, or nil when there is none.
// The caller holds the stripe of the ID.
func (r *TaskRepository) namedTask(c *coretask.Create) (*domain.Task, error) {
	if err := r.ensureLeaderDispatch(c.Context); err != nil {
		return nil, err
	}
	absolute, err := r.db.validateExpiryIntent(c.Context, c.Command, c.TenantID)
	if err != nil {
		return nil, err
	}
	existing, err := r.db.Get(KeyTask(c.TaskID))
	switch {
	case err == nil:
		var task domain.Task
		if uerr := sonic.Unmarshal(existing, &task); uerr != nil {
			return nil, fmt.Errorf("decode task %s: %w", c.TaskID, uerr)
		}
		if task.TenantID != c.TenantID {
			return nil, domain.ErrTaskIDConflict
		}
		if absolute || task.ExpiresAt != nil {
			if task.ExpiresAt == nil || task.Command != c.Command || task.Payload != c.Payload {
				return nil, domain.ErrTaskIDConflict
			}
			if err := r.db.checkTaskExpiry(&task); err != nil {
				return nil, err
			}
			return r.confirmAbsoluteReplay(c.Context, &task)
		}
		return &task, nil
	case !errors.Is(err, ErrNotFound):
		return nil, fmt.Errorf("task id lookup: %w", err)
	}
	return nil, r.db.replayRetired(c.TaskID, c.TenantID, c.Command, c.Payload)
}

// EnqueueWithID is the variant whose caller picks the task ID. The sharded
// repository picks one that hashes to the shard the task must live on, so
// every later lookup by ID routes back to that shard. Other callers pass
// uuid.NewString() and get the original semantics.
func (r *TaskRepository) EnqueueWithID(ctx context.Context, id string, cmd domain.Command, payload string, priority int, webhook string, maxAttempts int, idempotencyKey, deduplicationKey string, visibleAt time.Time, tenantID string) (*domain.Task, bool, error) {
	c := coretask.Create{
		Context: ctx, Command: cmd, Payload: payload, Priority: priority, Webhook: webhook, MaxAttempts: maxAttempts,
		IdempotencyKey: idempotencyKey, DeduplicationKey: deduplicationKey, RunAt: visibleAt, TenantID: tenantID,
	}
	keys := keysOf(&c)
	unlock, err := r.lockCreateKey(keys)
	if err != nil {
		return nil, false, err
	}
	defer unlock()
	return r.create(id, &c, keys)
}

// createKeys are the keys of a create as the store has them. A create has one of the
// two at most.
type createKeys struct {
	idempotency string // KeyIdempo makes the key of its record
	dedupe      []byte
}

// keysOf returns the keys of c. In a create with a concurrency key the idempotency
// key and the deduplication key count within that key. So they do on a store with
// one shard as well: how many shards a store has must not change what a create
// answers.
func keysOf(c *coretask.Create) createKeys {
	concurrencyKey, _ := domain.RequestedConcurrency(c.Context)
	keys := createKeys{idempotency: coretask.KeyedIdempotencyKey(c.Command, concurrencyKey, c.IdempotencyKey)}
	if c.DeduplicationKey != "" {
		keys.dedupe = KeyDedupeWithin(c.Command, c.TenantID, concurrencyKey, c.DeduplicationKey)
	}
	return keys
}

// create makes the task of c under id, or returns the one that an earlier create has
// made. The caller holds the stripe of the key that c is looked up by.
func (r *TaskRepository) create(id string, c *coretask.Create, keys createKeys) (*domain.Task, bool, error) {
	existing, a, err := r.decide(id, c, keys)
	if existing != nil || err != nil {
		return existing, false, err
	}
	defer a.place.giveBack() // unless it has become the task
	created := r.settle(&a, r.commitArrivals([]*arrival{&a}))
	return created.Task, created.Ready, created.Err
}

// arrival is a new task between the decision to create it and the commit.
type arrival struct {
	ctx  context.Context // of its create
	task *domain.Task
	// body is the task as it is stored.
	body      []byte
	visibleAt time.Time
	delayed   bool
	keys      createKeys
	place     *place
	// epoch is the leadership in which it was decided.
	epoch uint64
	// seq is the sequence of its entry, once that is staged. A delayed task has none.
	seq uint64
	// item is the number of its create in a batch.
	item int
}

// decide returns the task that an earlier create has made for c. When there is none it
// makes the new one, which has its place in the queue and is not written yet. The
// caller holds the stripe of the key that c is looked up by, until the commit.
func (r *TaskRepository) decide(id string, c *coretask.Create, keys createKeys) (existing *domain.Task, a arrival, err error) {
	epoch := r.db.leadershipEpoch()
	if c.TaskID != "" {
		if existing, err = r.namedTask(c); existing != nil || err != nil {
			return existing, arrival{}, err
		}
	}
	if existing, err = r.precheckCreate(c, keys); existing != nil || err != nil {
		return existing, arrival{}, err
	}
	a, err = r.arrive(id, c)
	a.keys, a.epoch = keys, epoch
	return nil, a, err
}

// settle ends the arrival of a task. err is why no commit has written it, or nil when
// one has. The caller gives the place back.
func (r *TaskRepository) settle(a *arrival, err error) coretask.Created {
	if err != nil {
		if errors.Is(err, domain.ErrAbsoluteExpiryCapacity) {
			r.db.noteAbsoluteRefusal()
		}
		return coretask.Created{Err: err}
	}
	if a.keys.idempotency != "" {
		r.db.keysAdded.Add(1)
	}
	// The answer is the task that was written just now, unlike the task of an earlier
	// create, which a majority has to bear out.
	r.db.stored(a.ctx)
	r.announceEnqueue(a.task, a.delayed, a.seq)
	return coretask.Created{Task: a.task, Ready: !a.delayed}
}

// arrive makes the task that c asks for. The replays before it wrote nothing; only
// a genuinely new task meets the policy of its queue and the data-volume guard,
// before any absolute-expiry metadata is reserved.
func (r *TaskRepository) arrive(id string, c *coretask.Create) (arrival, error) {
	ctx, maxAttempts := c.Context, c.MaxAttempts
	policy, err := r.db.policyFor(ctx, c.Command, c.TenantID)
	if err != nil {
		return arrival{}, err
	}
	if !coretask.AcceptedPriority(ctx) {
		if err := checkPriority(policy.Policy, c.Priority); err != nil {
			return arrival{}, err
		}
	}
	if coretask.ServerAttempts(ctx) {
		maxAttempts = cmp.Or(policy.MaxAttempts, maxAttempts)
	}
	if err := r.db.admitCreate(); err != nil {
		return arrival{}, err
	}

	now := r.now()
	traceParent, traceState := domain.TaskTraceContext(ctx)
	concurrencyKey, concurrencyLimit := domain.RequestedConcurrency(ctx)
	task := &domain.Task{
		ID:          id,
		Command:     c.Command,
		Payload:     c.Payload,
		Priority:    coretask.NormalizePriority(c.Priority),
		Webhook:     c.Webhook,
		Metadata:    domain.RequestedTaskMetadata(ctx),
		TraceParent: traceParent,
		TraceState:  traceState,
		MaxAttempts: maxAttempts,
		Status:      domain.StatusPending,
		TenantID:    c.TenantID,
		CreatedAt:   now,
		UpdatedAt:   now,

		MaxDeferrals:     domain.RequestedMaxDeferrals(ctx),
		DeduplicationKey: c.DeduplicationKey,
		ConcurrencyKey:   concurrencyKey,
		ConcurrencyLimit: concurrencyLimit,
	}
	if err := r.db.acceptTaskExpiry(ctx, task, policy); err != nil {
		return arrival{}, err
	}
	a := arrival{ctx: ctx, task: task, visibleAt: c.RunAt, delayed: !c.RunAt.IsZero() && c.RunAt.After(now)}
	task.LastKnownLocation = coretask.EnqueueLocation(a.delayed)
	if a.place, err = r.db.waiting.tasks.takePlace(ctx, c.Command, c.TenantID); err != nil {
		return arrival{}, err
	}
	if a.body, err = sonic.Marshal(task); err != nil {
		a.place.giveBack()
		return arrival{}, fmt.Errorf("encode task %s: %w", id, err)
	}
	return a, nil
}

// announceEnqueue runs after the enqueue batch commits. It publishes the ID
// on the fast-path hint queue (or tells the claims that wait for the queue when
// the delayed task is due) and updates the metrics. If the hint queue happens to
// be full (cap reached) the hint is dropped — the pending key is durable in
// Pebble and the overflowed queue is refilled from it by a claim once it drains.
// A drop here costs a bounded scan, not correctness.
func (r *TaskRepository) announceEnqueue(task *domain.Task, delayed bool, pendingSeq uint64) {
	metrics.TaskCreatedTotal.WithLabelValues(metrics.Command(task.Command)).Inc()
	if delayed {
		r.NoteDelayed(task.Command, task.TenantID)
		return
	}
	r.publish(task, pendingSeq)
}

// precheckCreate runs, under the create key's stripe, the checks a create
// makes before writing: the leader gate, the topic's expiry policy, an
// idempotent replay, then a task already waiting with the deduplication key.
// The gate comes first because each of the others decides the create from what
// the store holds: a follower answers not-leader instead of a replay from its
// own copy, and a new leader waits until it has applied its predecessor's
// entries. It returns the task that the create gets instead of a new one, or nil.
func (r *TaskRepository) precheckCreate(c *coretask.Create, keys createKeys) (*domain.Task, error) {
	ctx := c.Context
	if err := r.ensureLeaderDispatch(ctx); err != nil {
		return nil, err
	}
	if _, err := r.db.validateExpiryIntent(ctx, c.Command, c.TenantID); err != nil {
		return nil, err
	}
	if keys.idempotency != "" {
		if replay, found, err := r.replayIdempotencyKey(ctx, keys.idempotency, c.TenantID); found || err != nil {
			if err == nil && coretask.AbsoluteReplayChanged(replay, c.Command, c.Payload) {
				return nil, domain.ErrTaskIDConflict
			}
			return replay, err
		}
	}
	if keys.dedupe == nil {
		return nil, nil
	}
	existing, err := r.waitingDuplicate(keys.dedupe)
	if err != nil {
		return nil, err
	}
	return r.confirmWaitingReplay(ctx, existing, c.Command, c.Payload)
}

func (r *TaskRepository) confirmWaitingReplay(ctx context.Context, existing *domain.Task, cmd domain.Command, payload string) (*domain.Task, error) {
	if existing == nil || existing.ExpiresAt == nil {
		return existing, nil
	}
	if coretask.AbsoluteReplayChanged(existing, cmd, payload) {
		return nil, domain.ErrTaskIDConflict
	}
	return r.confirmAbsoluteReplay(ctx, existing)
}

// replayIdempotencyKey looks up the task an idempotency key maps to. If it
// exists, found is true and the original task is returned to a caller of the
// same tenant only; a caller of another tenant gets
// domain.ErrIdempotencyConflict and never the task. A key that maps to a
// deleted task is not found, and the caller recreates it.
//
// A key in the tenant form (internal/core/task) that is not found is looked
// up once more in the form releases up to v0.5.15 stored it in, the client
// key alone, which every tenant shared. That mapping is accepted only when
// its task belongs to tenantID; a mapping of another tenant is a miss, so two
// tenants can use the same key. Nothing is written under the old form: the
// create that follows a miss stores the tenant form.
//
// The second read ends with v1.0.0. A store comes there through every release
// since v0.6, and v0.8 forgets the mappings of tasks that are gone. One in the
// old form is then left only for a task of v0.5.15 that has not gone since.
func (r *TaskRepository) replayIdempotencyKey(ctx context.Context, idempotencyKey, tenantID string) (*domain.Task, bool, error) {
	task, err := r.idempotentTask(ctx, idempotencyKey)
	if err != nil {
		return nil, false, err
	}
	if task == nil {
		legacyKey, ok := coretask.LegacyIdempotencyKey(idempotencyKey, tenantID)
		if !ok {
			return nil, false, nil
		}
		task, err = r.idempotentTask(ctx, legacyKey)
		if err != nil || task == nil || task.TenantID != tenantID {
			return nil, false, err
		}
	}
	replay, err := repository.ReplayIdempotent(task, tenantID)
	if err == nil && replay.ExpiresAt != nil {
		replay, err = r.confirmAbsoluteReplay(ctx, replay)
	}
	return replay, true, err
}

// idempotentTask returns the live task a stored idempotency key maps to, or
// nil when the key is not indexed or its task is gone (deleted or expired). A
// key for a single use whose task is gone is a coretask.SpentKeyError, also
// when it is no longer indexed for that reason.
func (r *TaskRepository) idempotentTask(ctx context.Context, storedKey string) (*domain.Task, error) {
	id, err := r.db.Get(KeyIdempo(storedKey))
	if errors.Is(err, ErrNotFound) {
		if coretask.SingleUseKey(ctx) {
			if _, over := r.db.slotsAt(r.now()).look(storedKey); over {
				return nil, &coretask.SpentKeyError{}
			}
		}
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("idempo lookup: %w", err)
	}
	task, err := r.Get(ctx, string(id))
	switch {
	case err == nil:
		return task, nil
	case errors.Is(err, domain.ErrLeaderUnavailable): // the store holds no state now
		return nil, fmt.Errorf("task of an idempotency key: %w", err)
	case !coretask.SingleUseKey(ctx):
		// The key points at a task that no longer exists: the caller
		// recreates it.
		return nil, nil
	case errors.Is(err, domain.ErrTaskNotFound):
		return nil, &coretask.SpentKeyError{TaskID: string(id)}
	default:
		return nil, fmt.Errorf("task of an idempotency key: %w", err)
	}
}

// setEnqueueMappings adds the deduplication and idempotency mappings of a new
// task to its enqueue batch. The idempotency mapping goes last so a
// successful commit makes the whole tuple visible.
func setEnqueueMappings(b *pebbledb.Batch, id string, keys createKeys) error {
	if keys.dedupe != nil {
		if err := b.Set(keys.dedupe, []byte(id), nil); err != nil {
			return err
		}
	}
	if keys.idempotency != "" {
		return b.Set(KeyIdempo(keys.idempotency), []byte(id), nil)
	}
	return nil
}

// commitArrivals writes new tasks in one commit, and they stand in their queues in
// the order they have here. It writes all of them or none.
func (r *TaskRepository) commitArrivals(arrivals []*arrival) error {
	b := r.db.Batch()
	defer b.Close()
	ready := true
	var places []*place
	for _, a := range arrivals {
		// Another leader may have used the keys since, and this store may not know yet.
		if a.epoch != r.db.leadershipEpoch() {
			return cmp.Or(r.db.RequireWriteLeader(), error(&NotLeaderError{db: r.db}))
		}
		if err := r.stageArrival(b, a); err != nil {
			return err
		}
		ready = ready && !a.delayed
		if a.place != nil {
			places = append(places, a.place)
		}
	}
	// The entry of a ready task is new, because its sequence is. The key of a
	// delayed one is the second and the ID of the task, and an entry that an
	// older release has left behind can have the same.
	err := r.db.commitBatchKnown(context.Background(), b, ready, places)
	if err != nil {
		return fmt.Errorf("commit enqueue: %w", err)
	}
	return nil
}

// stageArrival adds a new task to b: its body, time entry, pending or delayed
// bucket, and the deduplication and idempotency mappings when present.
func (r *TaskRepository) stageArrival(b *pebbledb.Batch, a *arrival) error {
	task := a.task
	if err := b.Set(KeyTask(task.ID), a.body, nil); err != nil {
		return err
	}
	if err := r.db.stageTimeEntry(b, task, task.CreatedAt); err != nil {
		return err
	}
	// Pending vs delayed bucket. On an ordered queue the delayed task of a
	// concurrency key goes before the ones that were created after it, once it
	// is due.
	if a.delayed {
		var place uint64
		if task.ConcurrencyKey != "" {
			place = r.db.NextSeq()
		}
		if err := setDelayed(b, task, a.visibleAt, place, false); err != nil {
			return err
		}
	} else {
		a.seq = r.db.NextSeq()
		if err := setReady(b, task, a.seq); err != nil {
			return err
		}
	}
	return setEnqueueMappings(b, task.ID, a.keys)
}

// lockCreateKey holds the stripe of the create's idempotency or
// deduplication key from its lookup to its commit, and returns the unlock.
// A create carries at most one of the two keys; taking two stripes could
// deadlock on one non-reentrant mutex, so both together are refused.
func (r *TaskRepository) lockCreateKey(keys createKeys) (func(), error) {
	switch {
	case keys.idempotency != "" && keys.dedupe != nil:
		return nil, domain.ErrDeduplicationWithIdempotency
	case keys.idempotency != "":
		return r.db.lockKey(KeyIdempo(keys.idempotency)).Unlock, nil
	case keys.dedupe != nil:
		return r.db.lockKey(keys.dedupe).Unlock, nil
	default:
		return func() {}, nil
	}
}

// publishPending pushes a (seq, id) hint onto the per-queue FIFO. A full
// (or already overflowed) queue drops the hint: the pending key is already
// durable, the queue is marked overflowed, and a claim that drains the queue
// refills it from Pebble in key order (refillLocked).
//
// While a Raft rebuild has not finished, the hint is skipped on purpose:
// the rebuild scans Pebble and would otherwise pair with this send.
//
// Either way a claim can reach the task now, so a waiting one is woken.
func (r *TaskRepository) publishPending(cmd domain.Command, tenantID string, prio int, seq uint64, id string) {
	defer r.db.NoteQueueActivity(cmd, tenantID) // after the unlock
	r.dispatchMu.Lock()
	defer r.dispatchMu.Unlock()
	if r.indexesLocked() {
		r.sendHintLocked(cmd, tenantID, prio, seq, id)
	}
}

// indexesLocked reports whether this node keeps the dispatch index: it leads, and
// its rebuild is done. Until then a published hint is dropped, because the rebuild
// finds the entry. Caller holds dispatchMu.
func (r *TaskRepository) indexesLocked() bool { return r.db.repl == nil || r.dispatchReady }
