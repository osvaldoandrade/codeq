package pebble

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"sync"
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
	mu := r.idempoStripe(string(KeyTask(id)))
	mu.Lock()
	defer mu.Unlock()
	if err := r.ensureLeaderDispatch(ctx); err != nil {
		return nil, false, err
	}
	absolute, err := r.db.validateExpiryIntent(ctx, cmd, tenantID)
	if err != nil {
		return nil, false, err
	}
	existing, err := r.db.Get(KeyTask(id))
	switch {
	case err == nil:
		var task domain.Task
		if uerr := sonic.Unmarshal(existing, &task); uerr != nil {
			return nil, false, fmt.Errorf("decode task %s: %w", id, uerr)
		}
		if task.TenantID != tenantID {
			return nil, false, domain.ErrTaskIDConflict
		}
		if absolute || task.ExpiresAt != nil {
			if task.ExpiresAt == nil || task.Command != cmd || task.Payload != payload {
				return nil, false, domain.ErrTaskIDConflict
			}
			if err := r.db.checkTaskExpiry(&task); err != nil {
				return nil, false, err
			}
			confirmed, err := r.confirmAbsoluteReplay(ctx, &task)
			return confirmed, false, err
		}
		return &task, false, nil
	case !errors.Is(err, ErrNotFound):
		return nil, false, fmt.Errorf("task id lookup: %w", err)
	}
	if err := r.db.replayRetired(id, tenantID, cmd, payload); err != nil {
		return nil, false, err
	}
	return r.EnqueueWithID(ctx, id, cmd, payload, priority, webhook, maxAttempts, "", "", visibleAt, tenantID)
}

// EnqueueWithID is the variant whose caller picks the task ID. The sharded
// repository picks one that hashes to the shard the task must live on, so
// every later lookup by ID routes back to that shard. Other callers pass
// uuid.NewString() and get the original semantics.
//
// In a create with a concurrency key the idempotency key and the deduplication
// key count within that key. So they do on a store with one shard as well: how
// many shards a store has must not change what a create answers.
func (r *TaskRepository) EnqueueWithID(ctx context.Context, id string, cmd domain.Command, payload string, priority int, webhook string, maxAttempts int, idempotencyKey, deduplicationKey string, visibleAt time.Time, tenantID string) (*domain.Task, bool, error) {
	concurrencyKey, concurrencyLimit := domain.RequestedConcurrency(ctx)
	idempotencyKey = coretask.KeyedIdempotencyKey(cmd, concurrencyKey, idempotencyKey)
	var dedupeKey []byte
	if deduplicationKey != "" {
		dedupeKey = KeyDedupeWithin(cmd, tenantID, concurrencyKey, deduplicationKey)
	}
	unlock, err := r.lockCreateKey(idempotencyKey, dedupeKey)
	if err != nil {
		return nil, false, err
	}
	defer unlock()
	if existing, found, err := r.precheckCreate(ctx, cmd, payload, tenantID, idempotencyKey, dedupeKey); found || err != nil {
		return existing, false, err
	}
	// Replays above wrote nothing; only a genuinely new task meets the policy
	// of its queue and the data-volume guard, before any absolute-expiry
	// metadata is reserved.
	policy, err := r.db.policyFor(ctx, cmd, tenantID)
	if err != nil {
		return nil, false, err
	}
	if !coretask.AcceptedPriority(ctx) {
		if err := checkPriority(policy.Policy, priority); err != nil {
			return nil, false, err
		}
	}
	if coretask.ServerAttempts(ctx) {
		maxAttempts = cmp.Or(policy.MaxAttempts, maxAttempts)
	}
	if err := r.db.admitCreate(); err != nil {
		return nil, false, err
	}

	now := r.now()
	traceParent, traceState := domain.TaskTraceContext(ctx)
	task := &domain.Task{
		ID:          id,
		Command:     cmd,
		Payload:     payload,
		Priority:    coretask.NormalizePriority(priority),
		Webhook:     webhook,
		Metadata:    domain.RequestedTaskMetadata(ctx),
		TraceParent: traceParent,
		TraceState:  traceState,
		MaxAttempts: maxAttempts,
		Status:      domain.StatusPending,
		TenantID:    tenantID,
		CreatedAt:   now,
		UpdatedAt:   now,

		MaxDeferrals:     domain.RequestedMaxDeferrals(ctx),
		DeduplicationKey: deduplicationKey,
		ConcurrencyKey:   concurrencyKey,
		ConcurrencyLimit: concurrencyLimit,
	}
	if err := r.db.acceptTaskExpiry(ctx, task, policy); err != nil {
		return nil, false, err
	}
	delayed := !visibleAt.IsZero() && visibleAt.After(now)
	task.LastKnownLocation = coretask.EnqueueLocation(delayed)

	place, err := r.db.waiting.tasks.takePlace(ctx, cmd, tenantID)
	if err != nil {
		return nil, false, err
	}
	defer place.giveBack()
	pendingSeq, err := r.commitEnqueue(task, visibleAt, delayed, idempotencyKey, dedupeKey, place)
	if err != nil {
		return nil, false, err
	}
	// The answer is the task that was written just now, unlike the replays
	// above, which a majority has to bear out.
	r.db.stored(ctx)
	r.announceEnqueue(task, delayed, pendingSeq)
	return task, !delayed, nil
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
// entries. found reports that the create must return existing instead of
// writing a task.
func (r *TaskRepository) precheckCreate(ctx context.Context, cmd domain.Command, payload, tenantID, idempotencyKey string, dedupeKey []byte) (*domain.Task, bool, error) {
	if err := r.ensureLeaderDispatch(ctx); err != nil {
		return nil, false, err
	}
	if _, err := r.db.validateExpiryIntent(ctx, cmd, tenantID); err != nil {
		return nil, false, err
	}
	if idempotencyKey != "" {
		if replay, found, err := r.replayIdempotencyKey(ctx, idempotencyKey, tenantID); found || err != nil {
			if err == nil && coretask.AbsoluteReplayChanged(replay, cmd, payload) {
				return nil, false, domain.ErrTaskIDConflict
			}
			return replay, found, err
		}
	}
	if dedupeKey == nil {
		return nil, false, nil
	}
	existing, err := r.waitingDuplicate(dedupeKey)
	if err == nil {
		existing, err = r.confirmWaitingReplay(ctx, existing, cmd, payload)
	}
	return existing, existing != nil, err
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
// create that follows a miss stores the tenant form. The second read lasts
// one release, until mappings written before the upgrade have aged out.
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
// key for a single use whose task is gone is a coretask.SpentKeyError.
func (r *TaskRepository) idempotentTask(ctx context.Context, storedKey string) (*domain.Task, error) {
	id, err := r.db.Get(KeyIdempo(storedKey))
	if errors.Is(err, ErrNotFound) {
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
func setEnqueueMappings(b *pebbledb.Batch, id, idempotencyKey string, dedupeKey []byte) error {
	if dedupeKey != nil {
		if err := b.Set(dedupeKey, []byte(id), nil); err != nil {
			return err
		}
	}
	if idempotencyKey != "" {
		return b.Set(KeyIdempo(idempotencyKey), []byte(id), nil)
	}
	return nil
}

// commitEnqueue writes a new task in one batch: its body, time entry, pending
// or delayed bucket, and the deduplication and idempotency mappings when
// present. The task takes the place p in its queue. It returns the pending
// sequence number (zero for a delayed task).
func (r *TaskRepository) commitEnqueue(task *domain.Task, visibleAt time.Time, delayed bool, idempotencyKey string, dedupeKey []byte, p *place) (uint64, error) {
	taskJSON, _ := sonic.Marshal(task)

	b := r.db.Batch()
	defer b.Close()

	// Persist task body.
	if err := b.Set(KeyTask(task.ID), taskJSON, nil); err != nil {
		return 0, err
	}
	if err := r.db.stageTimeEntry(b, task, task.CreatedAt); err != nil {
		return 0, err
	}
	// Pending vs delayed bucket. On an ordered queue the delayed task of a
	// concurrency key goes before the ones that were created after it, once it
	// is due.
	var pendingSeq uint64
	if delayed {
		var place uint64
		if task.ConcurrencyKey != "" {
			place = r.db.NextSeq()
		}
		if err := setDelayed(b, task, visibleAt, place, false); err != nil {
			return 0, err
		}
	} else {
		pendingSeq = r.db.NextSeq()
		if err := setReady(b, task, pendingSeq); err != nil {
			return 0, err
		}
	}
	if err := setEnqueueMappings(b, task.ID, idempotencyKey, dedupeKey); err != nil {
		return 0, err
	}

	// The entry of a ready task is new, because its sequence is. The key of a
	// delayed one is the second and the ID of the task, and an entry that an
	// older release has left behind can have the same.
	if err := r.db.commitBatchKnown(context.Background(), b, !delayed, p); err != nil {
		return 0, fmt.Errorf("commit enqueue: %w", err)
	}
	return pendingSeq, nil
}

// createStripeCount is how many locks the creates with an ID or a key share by its
// hash. A create holds its lock until its commit is done, and one fsync or one Raft
// round is for all the commits that wait for it. So with few locks few creates share
// it: with 32 of them, 256 producers got a fifth of what they get without a key.
// These take 32 KiB.
const createStripeCount = 4096

// lockCreateKey holds the stripe of the create's idempotency or
// deduplication key from its lookup to its commit, and returns the unlock.
// A create carries at most one of the two keys; taking two stripes could
// deadlock on one non-reentrant mutex, so both together are refused.
func (r *TaskRepository) lockCreateKey(idempotencyKey string, dedupeKey []byte) (func(), error) {
	var key string
	switch {
	case idempotencyKey != "" && dedupeKey != nil:
		return nil, domain.ErrDeduplicationWithIdempotency
	case idempotencyKey != "":
		key = idempotencyKey
	case dedupeKey != nil:
		key = string(dedupeKey)
	default:
		return func() {}, nil
	}
	mu := r.idempoStripe(key)
	mu.Lock()
	return mu.Unlock, nil
}

func (r *TaskRepository) idempoStripe(key string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return &r.idempoStripes[h.Sum32()%uint32(len(r.idempoStripes))]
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
