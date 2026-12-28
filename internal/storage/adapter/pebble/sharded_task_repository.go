package pebble

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/repository"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// isNotLeader checks whether err is the local pebble.ErrNotLeader
// sentinel. In raft mode, a shard's local writes return this when the
// current node isn't the leader for that shard's raft group; the
// fan-out methods below treat it as "skip this shard, try the next"
// rather than a fatal error. A write of the same call whose outcome is
// unknown is no reason to skip: the caller has to hear about it.
func isNotLeader(err error) bool {
	return errors.Is(err, ErrNotLeader) && !errors.Is(err, domain.ErrOutcomeUnknown)
}

// ShardedTaskRepository owns N TaskRepository instances (one per Pebble
// shard) and routes every task-keyed operation by hash(task_id) % N.
// Phase 8 single-node parallelism: compaction, commit pipeline, and the
// commit coalescer all run independently per shard, so writes on one
// shard don't stall writes on another.
//
// Atomic invariant: all keys derived from a single task ID (KeyTask,
// KeyPending, KeyInprog, KeyTTLIndex, KeyDelayed, KeyDLQ) hash to the
// same shard because the routing key IS the task ID. Each individual
// task operation still gets a single Pebble batch with one commit.
//
// Cross-shard operations:
//   - Claim / ClaimMany: round-robin across shards each call; per-shard
//     channels give the fast-path drain
//   - MoveDueDelayed: fan-out per shard
//   - AdminQueues / PendingLength / QueueStats: aggregate across shards
//   - Idempotency: lookup goes to the shard hash(idempotency_key) % N;
//     the original Enqueue wrote the idempo map into the same shard, so
//     replays land back on the right entry
//
// The tasks of one concurrency key are all on one shard (shardOfKey), because one
// leader has to count them and to keep their order.
type ShardedTaskRepository struct {
	shards    []*TaskRepository
	rrCounter atomic.Uint64
}

// NewShardedTaskRepository builds the wrapper over a pre-constructed
// slice of per-shard TaskRepositories. Caller owns DB lifecycles. It needs at
// least one shard.
func NewShardedTaskRepository(shards []*TaskRepository) (*ShardedTaskRepository, error) {
	if len(shards) == 0 {
		return nil, errors.New("pebble: ShardedTaskRepository requires at least one shard")
	}
	s := &ShardedTaskRepository{shards: shards}
	for i, shard := range shards {
		shard.db.owns = func(id string) bool { return s.shardOf(id) == i }
		shard.db.unrouted = shards[0].db.unrouted
	}
	return s, nil
}

// shardOf returns the shard index for the given key (task ID or any
// stable string). FNV-1a 64-bit is cheap and uniform — task IDs are
// UUID v4 strings, so any decent hash gives near-uniform balance.
func (s *ShardedTaskRepository) shardOf(key string) int {
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	return int(h.Sum64() % uint64(len(s.shards))) // #nosec G115 -- modulo bounds the shard index.
}

// nextStart returns the round-robin starting shard for fan-out scans.
// Wrapping uint64 atomic — no need to worry about overflow.
func (s *ShardedTaskRepository) nextStart() int {
	return int(s.rrCounter.Add(1) % uint64(len(s.shards))) // #nosec G115 -- modulo bounds the shard index.
}

// ---------------- TaskRepository interface ----------------

// Enqueue creates a task on the shard its ID (or its concurrency, idempotency or
// deduplication key) routes to. See EnqueueWithReady.
func (s *ShardedTaskRepository) Enqueue(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, maxAttempts int, idempotencyKey, deduplicationKey, taskID string, visibleAt time.Time, tenantID string) (*domain.Task, error) {
	task, _, err := s.EnqueueWithReady(ctx, cmd, payload, priority, webhook, maxAttempts, idempotencyKey, deduplicationKey, taskID, visibleAt, tenantID)
	return task, err
}

// EnqueueWithReady is Enqueue that also reports whether the new task is
// immediately ready to claim.
func (s *ShardedTaskRepository) EnqueueWithReady(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, maxAttempts int, idempotencyKey, deduplicationKey, taskID string, visibleAt time.Time, tenantID string) (*domain.Task, bool, error) {
	c := coretask.Create{Context: ctx, Command: cmd, IdempotencyKey: idempotencyKey, DeduplicationKey: deduplicationKey, TaskID: taskID, TenantID: tenantID}
	if err := s.checkKeys(&c); err != nil {
		return nil, false, err
	}
	if replay, err := s.replayOf(&c); replay != nil || err != nil {
		return replay, false, err
	}
	if taskID != "" {
		return s.shards[s.shardOf(taskID)].EnqueueNamed(ctx, taskID, cmd, payload, priority, webhook, maxAttempts, visibleAt, tenantID)
	}
	id := s.newID(&c)
	return s.shards[s.shardOf(id)].EnqueueWithID(ctx, id, cmd, payload, priority, webhook, maxAttempts, idempotencyKey, deduplicationKey, visibleAt, tenantID)
}

// checkKeys refuses two keys that would each decide what the create does. The
// scheduler has refused most of them already. A client-chosen task ID is stored on
// the shard that owns that ID, and the existence check runs there. So a store with
// several shards refuses one together with a concurrency key, which chooses the shard
// too.
func (s *ShardedTaskRepository) checkKeys(c *coretask.Create) error {
	concurrencyKey, _ := domain.RequestedConcurrency(c.Context)
	switch {
	case c.IdempotencyKey != "" && c.DeduplicationKey != "":
		return domain.ErrDeduplicationWithIdempotency
	case c.TaskID == "":
		return nil
	case c.IdempotencyKey != "":
		return domain.ErrTaskIDWithIdempotency
	case c.DeduplicationKey != "":
		return domain.ErrTaskIDWithDeduplication
	case concurrencyKey != "" && len(s.shards) > 1:
		return domain.ErrTaskIDWithConcurrencyKey
	default:
		return nil
	}
}

// newID returns an ID for the task of c, on the shard it has to live on. With an
// idempotency key that is the key's shard, so the task and its idempotency
// index are written by one batch on the shard the next replay reads. A
// deduplication key routes the same way, so every create of one key meets
// the same lookup and lock. A concurrency key comes before them: the other two
// count within it, and its shard finds a replay by itself.
func (s *ShardedTaskRepository) newID(c *coretask.Create) string {
	concurrencyKey, _ := domain.RequestedConcurrency(c.Context)
	switch {
	case concurrencyKey != "":
		return s.idOnShard(s.shardOfKey(c.Command, c.TenantID, concurrencyKey))
	case c.IdempotencyKey != "":
		return s.idOnShard(s.shardOf(c.IdempotencyKey))
	case c.DeduplicationKey != "":
		return s.idOnShard(s.shardOf(string(KeyDedupe(c.Command, c.TenantID, c.DeduplicationKey))))
	default:
		return uuid.NewString()
	}
}

// routeOf returns where a create of a batch goes, or why it goes nowhere.
func (s *ShardedTaskRepository) routeOf(c *coretask.Create) (createRoute, error) {
	if err := s.checkKeys(c); err != nil {
		return createRoute{}, err
	}
	route := createRoute{id: c.TaskID, keys: keysOf(c)}
	switch {
	case c.TaskID != "":
		route.lookup = string(KeyTask(c.TaskID))
	case route.keys.idempotency != "":
		route.lookup = string(KeyIdempo(route.keys.idempotency))
	default:
		route.lookup = string(route.keys.dedupe)
	}
	if route.id == "" {
		route.id = s.newID(c)
	}
	route.shard = s.shardOf(route.id)
	return route, nil
}

// replayOf returns the task of the idempotency key of c, or nil when there is none, for
// a key that only the store as a whole can look up: see replayIdempotent.
func (s *ShardedTaskRepository) replayOf(c *coretask.Create) (*domain.Task, error) {
	concurrencyKey, _ := domain.RequestedConcurrency(c.Context)
	if c.IdempotencyKey == "" || concurrencyKey != "" || len(s.shards) == 1 {
		return nil, nil
	}
	replay, _, err := s.replayIdempotent(c.Context, c.IdempotencyKey, c.TenantID)
	return replay, err
}

// replayIdempotent resolves a stored idempotency key to its task. A key that
// is indexed replays to a caller of the task's tenant only; any other caller
// gets domain.ErrIdempotencyConflict and no task.
//
// The new task and its mapping go to the key's shard, so that shard's leader
// decides, behind the leader gate: a follower answers not-leader, and a new
// leader first applies what its predecessor committed.
//
// A key in the tenant form that is not indexed is looked up once more in the
// form releases up to v0.5.15 stored it in (see
// TaskRepository.replayIdempotencyKey). That form hashes to its own shard,
// which is why the lookup happens here, across the shards, and not only on
// the shard of the new key. Such a mapping is accepted only for a task of
// tenantID; a mapping of another tenant is a miss.
func (s *ShardedTaskRepository) replayIdempotent(ctx context.Context, idempotencyKey, tenantID string) (*domain.Task, bool, error) {
	if err := s.shards[s.shardOf(idempotencyKey)].ensureLeaderDispatch(ctx); err != nil {
		return nil, false, err
	}
	task, err := s.idempotentTask(ctx, idempotencyKey)
	if err != nil {
		return nil, false, err
	}
	if task != nil {
		replay, err := repository.ReplayIdempotent(task, tenantID)
		return replay, true, err
	}
	legacyKey, ok := coretask.LegacyIdempotencyKey(idempotencyKey, tenantID)
	if !ok {
		return nil, false, nil
	}
	task, err = s.idempotentTask(ctx, legacyKey)
	if err != nil || task == nil || task.TenantID != tenantID {
		return nil, false, err
	}
	return task, true, nil
}

// idempotentTask returns the live task a stored idempotency key maps to, on
// whichever shards hold the mapping and the task. It returns nil when the key
// is not indexed or its task is gone, and an error when that cannot be told.
// Each shard this node leads is read behind the leader gate (see
// currentIfLeading).
func (s *ShardedTaskRepository) idempotentTask(ctx context.Context, storedKey string) (*domain.Task, error) {
	index := s.shards[s.shardOf(storedKey)]
	if err := index.currentIfLeading(ctx); err != nil {
		return nil, err
	}
	id, err := index.db.Get(KeyIdempo(storedKey))
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("idempo lookup: %w", err)
	}
	owner := s.shards[s.shardOf(string(id))]
	if err := owner.currentIfLeading(ctx); err != nil {
		return nil, err
	}
	switch task, err := owner.Get(ctx, string(id)); {
	case err == nil:
		return task, nil
	case errors.Is(err, domain.ErrLeaderUnavailable): // the store holds no state now
		return nil, fmt.Errorf("idempo task lookup: %w", err)
	}
	// The key points at a task that no longer exists: the caller recreates
	// it.
	return nil, nil
}

// shardOfKey returns the shard that holds the tasks of a concurrency key, for a
// command in any spelling. Stored tasks depend on it: with another result, two
// shards would hand out the tasks of one key at the same time.
func (s *ShardedTaskRepository) shardOfKey(cmd domain.Command, tenantID, concurrencyKey string) int {
	queue := refOf(cmd, tenantID)
	return s.shardOf(queue.tenant + "/" + string(queue.cmd) + "/" + concurrencyKey)
}

// idOnShard returns a fresh UUID owned by shard idx. It keeps the invariant that
// every key of a task lives on shardOf(task ID). With N shards it takes N draws
// on average, and it does not give up, because a task on another shard than the
// rest of its concurrency key would get past the limit of that key.
func (s *ShardedTaskRepository) idOnShard(idx int) string {
	id := uuid.NewString()
	for s.shardOf(id) != idx {
		id = uuid.NewString()
	}
	return id
}

func (s *ShardedTaskRepository) Claim(ctx context.Context, workerID string, commands []domain.Command, leaseSeconds int, inspectLimit int, maxAttemptsDefault int, tenantID string) (*domain.Task, bool, error) {
	start := s.nextStart()
	n := len(s.shards)
	for i := range n {
		idx := (start + i) % n
		t, ok, err := s.shards[idx].Claim(ctx, workerID, commands, leaseSeconds, inspectLimit, maxAttemptsDefault, tenantID)
		if err != nil {
			if isNotLeader(err) {
				// In raft mode this shard is read-only on this node;
				// try the next one. The wrapper's job is to find
				// claimable work across whichever shards we lead.
				continue
			}
			return nil, false, err
		}
		if ok && t != nil {
			return t, true, nil
		}
	}
	return nil, false, nil
}

func (s *ShardedTaskRepository) ClaimMany(ctx context.Context, workerID string, commands []domain.Command, leaseSeconds int, max int, inspectLimit int, maxAttemptsDefault int, tenantID string) ([]*domain.Task, error) {
	if max <= 0 {
		return nil, nil
	}
	out := make([]*domain.Task, 0, max)
	start := s.nextStart()
	n := len(s.shards)
	for i := range n {
		if len(out) >= max {
			break
		}
		idx := (start + i) % n
		remain := max - len(out)
		got, err := s.shards[idx].ClaimMany(ctx, workerID, commands, leaseSeconds, remain, inspectLimit, maxAttemptsDefault, tenantID)
		if err != nil {
			if isNotLeader(err) {
				continue
			}
			return out, err
		}
		out = append(out, got...)
	}
	return out, nil
}

// LeaderElsewhere returns the error that sends a claim to another node: this node
// leads no shard, and that one leads them all. While the shards have different
// leaders, or one of them has none that is known here, it returns nil. A claim that
// waits does so on this node then, and wakes when there is a leader to follow.
func (s *ShardedTaskRepository) LeaderElsewhere() error {
	var elsewhere *NotLeaderError
	for _, shard := range s.shards {
		var other *NotLeaderError
		if !errors.As(shard.db.RequireWriteLeader(), &other) || other.LeaderURL == "" {
			return nil
		}
		if elsewhere != nil && elsewhere.LeaderURL != other.LeaderURL {
			return nil
		}
		elsewhere = other
	}
	return elsewhere
}

// Heartbeat routes to the shard that owns taskID.
func (s *ShardedTaskRepository) Heartbeat(ctx context.Context, taskID, workerID, tenantID string, extendSeconds int) (coretask.Extended, error) {
	return s.shards[s.shardOf(taskID)].Heartbeat(ctx, taskID, workerID, tenantID, extendSeconds)
}

// Progress routes to the shard that owns taskID.
func (s *ShardedTaskRepository) Progress(ctx context.Context, taskID, workerID, tenantID string, progress json.RawMessage) (cancelRequested bool, err error) {
	return s.shards[s.shardOf(taskID)].Progress(ctx, taskID, workerID, tenantID, progress)
}

// Defer routes to the shard that owns taskID.
func (s *ShardedTaskRepository) Defer(ctx context.Context, taskID, workerID, tenantID string, deferral coretask.Deferral, limits coretask.Limits) (coretask.Returned, error) {
	return s.shards[s.shardOf(taskID)].Defer(ctx, taskID, workerID, tenantID, deferral, limits)
}

// Release routes to the shard that owns the claimed task.
func (s *ShardedTaskRepository) Release(ctx context.Context, claimed *domain.Task, limits coretask.Limits) (coretask.Returned, error) {
	return s.shards[s.shardOf(claimed.ID)].Release(ctx, claimed, limits)
}

// Nack routes to the shard that owns taskID.
func (s *ShardedTaskRepository) Nack(ctx context.Context, taskID, workerID, tenantID string, nack coretask.Nack, limits coretask.Limits) (coretask.Returned, error) {
	return s.shards[s.shardOf(taskID)].Nack(ctx, taskID, workerID, tenantID, nack, limits)
}

func (s *ShardedTaskRepository) MoveDueDelayed(ctx context.Context, cmd domain.Command, limit int) (int, error) {
	total := 0
	for _, sh := range s.shards {
		n, err := sh.MoveDueDelayed(ctx, cmd, limit)
		if err != nil {
			if isNotLeader(err) {
				continue
			}
			return total, err
		}
		total += n
	}
	return total, nil
}

func (s *ShardedTaskRepository) PendingLength(ctx context.Context, cmd domain.Command) (int64, error) {
	var total int64
	for _, sh := range s.shards {
		n, err := sh.PendingLength(ctx, cmd)
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}

func (s *ShardedTaskRepository) Get(ctx context.Context, taskID string) (*domain.Task, error) {
	return s.shards[s.shardOf(taskID)].Get(ctx, taskID)
}

// AdminQueues sums the queue counts of one tenant across the shards.
func (s *ShardedTaskRepository) AdminQueues(ctx context.Context, tenantID string) (map[string]any, error) {
	return s.sumQueues(func(sh *TaskRepository) (map[string]any, error) { return sh.AdminQueues(ctx, tenantID) })
}

// AdminQueuesAllTenants sums the queue counts of every tenant across the
// shards.
func (s *ShardedTaskRepository) AdminQueuesAllTenants(ctx context.Context) (map[string]any, error) {
	return s.sumQueues(func(sh *TaskRepository) (map[string]any, error) { return sh.AdminQueuesAllTenants(ctx) })
}

// sumQueues adds up, by label, the queue counts each shard gives.
func (s *ShardedTaskRepository) sumQueues(counts func(*TaskRepository) (map[string]any, error)) (map[string]any, error) {
	out := make(map[string]any)
	for _, sh := range s.shards {
		m, err := counts(sh)
		if err != nil {
			return nil, err
		}
		for k, v := range m {
			n, _ := v.(int64)
			prev, _ := out[k].(int64)
			out[k] = prev + n
		}
	}
	return out, nil
}

// QueueStats counts the tasks of a queue in all shards.
func (s *ShardedTaskRepository) QueueStats(ctx context.Context, cmd domain.Command, tenantID string) (*domain.QueueStats, error) {
	return queueStats(ctx, s.shards, cmd, tenantID)
}

// ListTasks pages a queue state across the shards in shard order, resuming
// each shard from its own cursor. Finished tasks are merged by the time they
// finished instead. The shards share the reads of a metadata filter, so more
// shards do not make a request read more. Each shard after the first can read
// one entry past them (listing.endsAt), which is set aside here.
func (s *ShardedTaskRepository) ListTasks(ctx context.Context, cmd domain.Command, tenantID string, state domain.QueueState, metadata map[string]string, limit int, cursor string) (*domain.TaskPage, error) {
	reads := maxFilteredReads - (len(s.shards) - 1)
	return s.listTasks(ctx, cmd, tenantID, state, metadata, limit, cursor, &reads)
}

// listTasks is ListTasks with the reads its filter has left.
func (s *ShardedTaskRepository) listTasks(ctx context.Context, cmd domain.Command, tenantID string, state domain.QueueState, metadata map[string]string, limit int, cursor string, reads *int) (*domain.TaskPage, error) {
	if status, finished := state.FinishedStatus(); finished {
		return s.listFinished(cmd, tenantID, status, metadata, limit, cursor, reads)
	}
	partitions := make([]string, len(s.shards))
	for i := range s.shards {
		partitions[i] = strconv.Itoa(i)
	}
	return repository.ListAcrossPartitions(ctx, partitions, limit, cursor, func(_ context.Context, partition string, limit int, cursor string) (*domain.TaskPage, error) {
		idx, _ := strconv.Atoi(partition) // partition names come from the slice above
		return s.shards[idx].listTasks(cmd, tenantID, state, metadata, limit, cursor, reads)
	})
}

// CleanupExpired runs the retention sweep across tenants on every shard this
// node leads. Like TaskRepository.CleanupExpired, no request path calls it.
func (s *ShardedTaskRepository) CleanupExpired(ctx context.Context, limit int, before time.Time) (int, error) {
	total := 0
	per := limit
	if per <= 0 || per > 100 {
		per = 100
	}
	for _, sh := range s.shards {
		n, err := sh.CleanupExpired(ctx, per, before)
		if err != nil {
			if isNotLeader(err) {
				continue
			}
			return total, err
		}
		total += n
	}
	return total, nil
}

// CleanupFinished removes finished tasks of one tenant on every shard this
// node leads, up to limit in total. A shard led elsewhere is skipped: its
// leader answers the same call.
func (s *ShardedTaskRepository) CleanupFinished(ctx context.Context, tenantID string, limit int, before time.Time) (int, error) {
	if limit <= 0 {
		limit = 100
	}
	total := 0
	for _, sh := range s.shards {
		if total >= limit {
			break
		}
		n, err := sh.CleanupFinished(ctx, tenantID, limit-total, before)
		total += n
		if err != nil && !isNotLeader(err) {
			return total, err
		}
	}
	return total, nil
}

// RequeueDLQTask routes to the shard that owns taskID.
func (s *ShardedTaskRepository) RequeueDLQTask(ctx context.Context, taskID string) (*domain.Task, error) {
	return s.shards[s.shardOf(taskID)].RequeueDLQTask(ctx, taskID)
}

// DeleteTask routes to the shard that owns taskID.
func (s *ShardedTaskRepository) DeleteTask(ctx context.Context, taskID string) error {
	return s.shards[s.shardOf(taskID)].DeleteTask(ctx, taskID)
}

// CancelTask routes to the shard that owns the task.
func (s *ShardedTaskRepository) CancelTask(ctx context.Context, c coretask.Cancel) (coretask.Cancelled, error) {
	return s.shards[s.shardOf(c.TaskID)].CancelTask(ctx, c)
}

// RequeueDLQ walks the shards in order, requeueing up to limit tasks on the
// shards this node leads. See drainShards for a shard that another node leads.
func (s *ShardedTaskRepository) RequeueDLQ(ctx context.Context, cmd domain.Command, tenantID string, limit int) (*domain.DLQRequeue, error) {
	out, err := s.drainShards(cmd, tenantID, domain.QueueStateDLQ, limit, func(sh *TaskRepository, limit int) (drained, error) {
		res, err := sh.RequeueDLQ(ctx, cmd, tenantID, limit)
		if err != nil {
			return drained{}, err
		}
		return drained{tasks: res.Requeued, remaining: res.Remaining}, nil
	})
	if err != nil {
		return nil, err
	}
	return &domain.DLQRequeue{Requeued: out.tasks, Remaining: out.remaining}, nil
}

// ---- compile-time check ----
var _ repository.TaskRepository = (*ShardedTaskRepository)(nil)

// OnShard returns a view of the sharded repository whose creates place the
// task, and its idempotency mapping, on shard idx; every other method is the
// sharded one. A writer that leads only that shard's Raft group (the
// recurring schedule runner leads the catalog shard) can then enqueue
// without depending on the leaders of the other shards.
func (s *ShardedTaskRepository) OnShard(idx int) repository.TaskRepository {
	return &shardPinnedRepository{ShardedTaskRepository: s, idx: idx}
}

type shardPinnedRepository struct {
	*ShardedTaskRepository
	idx int
}

// Enqueue creates the task on the pinned shard.
func (p *shardPinnedRepository) Enqueue(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, maxAttempts int, idempotencyKey, deduplicationKey, taskID string, visibleAt time.Time, tenantID string) (*domain.Task, error) {
	task, _, err := p.EnqueueWithReady(ctx, cmd, payload, priority, webhook, maxAttempts, idempotencyKey, deduplicationKey, taskID, visibleAt, tenantID)
	return task, err
}

// EnqueueWithReady creates the task on the pinned shard with an ID that
// shard owns, so every later lookup by ID routes back to it. A client-chosen
// ID or a deduplication key keeps the ordinary routing: those keys decide
// their own shard.
func (p *shardPinnedRepository) EnqueueWithReady(ctx context.Context, cmd domain.Command, payload string, priority int, webhook string, maxAttempts int, idempotencyKey, deduplicationKey, taskID string, visibleAt time.Time, tenantID string) (*domain.Task, bool, error) {
	if taskID != "" || deduplicationKey != "" {
		return p.ShardedTaskRepository.EnqueueWithReady(ctx, cmd, payload, priority, webhook, maxAttempts, idempotencyKey, deduplicationKey, taskID, visibleAt, tenantID)
	}
	return p.shards[p.idx].EnqueueWithID(ctx, p.idOnShard(p.idx), cmd, payload, priority, webhook, maxAttempts, idempotencyKey, "", visibleAt, tenantID)
}

// EnqueueMany creates the tasks one by one: whoever needs a pinned shard creates one
// at a time.
func (p *shardPinnedRepository) EnqueueMany(creates []coretask.Create) []coretask.Created {
	out := make([]coretask.Created, len(creates))
	for i, c := range creates {
		out[i].Task, out[i].Ready, out[i].Err = p.EnqueueWithReady(c.Context, c.Command, c.Payload, c.Priority, c.Webhook, c.MaxAttempts, c.IdempotencyKey, c.DeduplicationKey, c.TaskID, c.RunAt, c.TenantID)
	}
	return out
}
