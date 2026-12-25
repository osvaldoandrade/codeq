package pebble

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/bytedance/sonic"
	pebbledb "github.com/cockroachdb/pebble"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func (r *TaskRepository) Claim(ctx context.Context, workerID string, commands []domain.Command, leaseSeconds int, inspectLimit int, maxAttemptsDefault int, tenantID string) (*domain.Task, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if err := r.ensureLeaderDispatch(ctx); err != nil {
		return nil, false, err
	}
	if inspectLimit <= 0 {
		inspectLimit = defaultInspectLimit
	}

	// Delayed→pending sweep on the hot path so Nack(delaySeconds=0) becomes
	// immediately claimable. Lease-expiry repair is throttled. We pass the
	// claimer's tenant explicitly so the iter scope (and the delayed-count
	// fast-path skip) matches the bucket the producer-side Nack/Enqueue
	// actually wrote to — the public MoveDueDelayed entry point still
	// defaults to tenant="" for admin/test paths.
	for _, cmd := range commands {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		if _, err := r.moveDueDelayedForTenant(ctx, cmd, inspectLimit, tenantID); err != nil {
			return nil, false, err
		}
		if r.reconcile.shouldRun(cmd, tenantID) {
			if _, err := r.requeueExpired(ctx, cmd, inspectLimit, maxAttemptsDefault, tenantID); err != nil {
				return nil, false, err
			}
		}
	}

	// One budget covers all priorities and commands, including stale hints.
	remaining := inspectLimit
	held := &expiredHints{tenantID: tenantID}
	for _, cmd := range commands {
		if remaining == 0 {
			break
		}
		t, ok, err := r.popFromAnyPriority(ctx, workerID, cmd, leaseSeconds, tenantID, &remaining, held)
		if err != nil {
			// Expired rows met before the failure still retire; a canceled
			// claim keeps that progress and loses no live hint.
			return nil, false, joinErrors(err, r.retireHeld(held))
		}
		if ok {
			// The lease is durable: a retirement failure now must not turn
			// it into an error the worker would treat as "nothing leased".
			// Rows that did not retire keep their hints for a later claim.
			if err := r.retireHeld(held); err != nil {
				slog.Warn("codeq: claim leased a task but could not retire expired absolute rows; their hints were republished",
					"command", string(cmd), "tenant", tenantID, "task", t.ID, "error", err)
			}
			return t, true, nil
		}
	}
	if remaining == 0 {
		// The budget went into hints that led to no task; more may follow.
		r.signalUnseen(commands, tenantID)
	}
	if err := r.retireHeld(held); err != nil {
		return nil, false, err
	}
	return nil, false, ctx.Err()
}

// expiredHints holds the expired absolute rows one claim met, with their
// hints still in flight, so they retire together in one replicated batch
// (retireHeld) instead of one Raft round trip per row. The claim retires
// them after it commits its own lease (or finds nothing): a held row is in
// flight, so no other claimer can take it meanwhile, and leasing first keeps
// the gap between reading the live row and leasing it as short as it was
// with per-row retirement.
type expiredHints struct {
	tenantID string
	tasks    []*domain.Task
	hints    []heldHint
}

type heldHint struct {
	cmd      domain.Command
	priority int
	hint     pendingHint
}

func (e *expiredHints) hold(cmd domain.Command, priority int, h pendingHint, task *domain.Task) {
	e.tasks = append(e.tasks, task)
	e.hints = append(e.hints, heldHint{cmd: cmd, priority: priority, hint: h})
}

// retireHeld retires every held row in one batch and then finishes its hint.
// A hint whose row did not retire (failed commit, staging error, or a row no
// longer expired) is republished, as a failed per-row purge was. The commit
// does not depend on the claim's context: retirement is cleanup that must
// make progress even when the claimant has gone.
func (r *TaskRepository) retireHeld(held *expiredHints) error {
	if len(held.tasks) == 0 {
		return nil
	}
	retired, err := r.db.purgeAbsoluteRows(held.tasks)
	for i, h := range held.hints {
		r.finishHint(h.cmd, held.tenantID, h.priority, h.hint, !retired[i])
	}
	held.tasks, held.hints = held.tasks[:0], held.hints[:0]
	return err
}

// popFromAnyPriority walks priorities high→low. For each priority it grabs
// the lowest-seq pending key (FIFO within bucket), atomically deletes it,
// adds the id to the inprog set, updates the task body, and writes the
// lease — all in one batch so we never observe a half-moved task.
func (r *TaskRepository) popFromAnyPriority(ctx context.Context, workerID string, cmd domain.Command, leaseSeconds int, tenantID string, remaining *int, held *expiredHints) (*domain.Task, bool, error) {
	ready := r.readyPriorities(cmd, tenantID)
	for p := coretask.MaxPriority; p >= coretask.MinPriority && *remaining > 0; p-- {
		if !ready.has(p) {
			continue
		}
		t, ok, err := r.tryPopPriority(ctx, workerID, cmd, p, leaseSeconds, tenantID, remaining, held)
		if err != nil {
			return nil, false, err
		}
		if ok {
			return t, true, nil
		}
	}
	return nil, false, ctx.Err()
}

func (r *TaskRepository) tryPopPriority(ctx context.Context, workerID string, cmd domain.Command, priority, leaseSeconds int, tenantID string, remaining *int, held *expiredHints) (*domain.Task, bool, error) {
	for *remaining > 0 {
		h, ok := r.popHintWithinBudget(ctx, cmd, tenantID, priority, remaining)
		if !ok {
			return nil, false, ctx.Err()
		}
		var task *domain.Task
		result := claimSkipped
		err := ctx.Err()
		if err == nil {
			task, result, err = r.completeClaim(ctx, workerID, cmd, tenantID, priority, leaseSeconds, h.seq, h.id)
		}
		if err == nil && result == claimExpired {
			// The hint stays in flight until its row retires with the rest.
			held.hold(cmd, priority, h, task)
			continue
		}
		r.finishHint(cmd, tenantID, priority, h, err != nil)
		if err != nil || result == claimTaken {
			return task, result == claimTaken, err
		}
		// A retired/stale hint is not proof this priority is empty. Keep
		// looking before the caller backs off and fresh tasks expire behind it.
	}
	return nil, false, ctx.Err()
}

// claimResult is what completeClaim did with one hint.
type claimResult int

const (
	// claimSkipped: the hint was stale and is finished.
	claimSkipped claimResult = iota
	// claimTaken: the task is leased to the worker.
	claimTaken
	// claimExpired: the row is expired; the caller holds the hint until the
	// row retires in a batch.
	claimExpired
)

// completeClaim performs the durable side of a claim. Because the channel
// hint carries the seq we used at enqueue time, we can rebuild the exact
// pending key with KeyPending — no iterator scan. The hot path is now:
// 1 Get (task body) + 1 batch commit (5 ops). Pebble's internal write
// lock serializes the commits but at microsecond cost.
//
// It holds the stripe of the task, although no other claim can meet it while
// its hint is in flight. Without the stripe the delayed move could reset the
// task under its new worker, if a release before v0.6.0 left two entries of it,
// and the nack that returned the task could drop the lease of a claim that found
// it by refilling a deep queue, before the nack was done.
//
// Ghosts: if the task body is missing (admin cleanup raced), we drop the
// matching pending key by exact key — no scan — and signal empty.
//
// An expired absolute row is returned as claimExpired for the caller to hold;
// the claim retires every held row in one batch after it commits its own
// lease. A claim that met N expired heads therefore commits twice, not N+1
// times, and the live row is leased right after it was read.
//
// A live row whose deadline passes between that read and the lease commit
// (the FIFO's first live row is the closest to its deadline) is held as
// expired too, and the claim moves on to the next hint. The failed lease
// writes nothing, so a moving expiry frontier costs reads, never commits.
func (r *TaskRepository) completeClaim(ctx context.Context, workerID string, cmd domain.Command, tenantID string, priority, leaseSeconds int, seq uint64, id string) (*domain.Task, claimResult, error) {
	stripe := r.db.lockTask(id)
	defer stripe.Unlock()
	pendingKey := KeyPending(cmd, tenantID, priority, seq, id)
	row, expired, err := r.readClaimable(pendingKey, id)
	if err != nil || row == nil {
		return nil, claimSkipped, err
	}
	if expired {
		return row, claimExpired, nil
	}
	// This claim has its task. The next one can start on the rest while this
	// one commits.
	r.passOn(cmd, tenantID)
	t := *row

	// The lease starts now, immediately before its commit.
	now := r.now()
	leaseUntil := now.Add(time.Duration(leaseSeconds) * time.Second).UTC()
	leaseUntil, err = r.db.limitTaskLease(&t, leaseUntil)
	if err != nil {
		return nil, claimSkipped, err
	}
	t.Status = domain.StatusInProgress
	t.LastKnownLocation = domain.LocationInProgress
	t.WorkerID = workerID
	t.LeaseUntil = taskLeaseText(&t, leaseUntil)
	t.Attempts++
	t.UpdatedAt = now

	b := r.db.Batch()
	defer b.Close()
	if err := r.stageClaim(b, cmd, tenantID, pendingKey, &t, now); err != nil {
		return nil, claimSkipped, err
	}
	if err := r.db.commitBatchContext(ctx, b); err != nil {
		if r.expiredSinceRead(err, row) {
			return row, claimExpired, nil
		}
		return nil, claimSkipped, fmt.Errorf("commit claim: %w", err)
	}
	r.leases.Set(id, workerID, cmd, tenantID, taskLeaseUnix(&t, leaseUntil))
	metrics.QueueDepth.WithLabelValues(string(cmd), "ready").Dec()
	return &t, claimTaken, nil
}

// expiredSinceRead reports a lease commit refused because the row's absolute
// deadline passed after it was read. The commit wrote nothing, and the row is
// now an expired row like any other.
func (r *TaskRepository) expiredSinceRead(err error, row *domain.Task) bool {
	return errors.Is(err, domain.ErrTaskExpired) && errors.Is(r.db.checkTaskExpiry(row), domain.ErrTaskExpired)
}

// readClaimable loads the row behind a hint. It returns a pending row ready
// to lease, an expired absolute row (expired=true), or nil once a stale hint
// has been handled.
func (r *TaskRepository) readClaimable(pendingKey []byte, id string) (*domain.Task, bool, error) {
	taskJSON, err := r.db.Get(KeyTask(id))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, false, r.dropEntry(pendingKey)
		}
		return nil, false, err
	}
	var t domain.Task
	if err := sonic.Unmarshal(taskJSON, &t); err != nil {
		return nil, false, r.dropEntry(pendingKey)
	}
	if err := r.db.checkTaskExpiry(&t); err != nil {
		if errors.Is(err, domain.ErrTaskExpired) {
			return &t, true, nil
		}
		return nil, false, err
	}
	// Defense in depth: only PENDING tasks may transition to INPROG.
	// If we got here with the task already INPROG / COMPLETED / FAILED,
	// a duplicate pending hint reached the channel (recovery race or a
	// missed single-flight in moveDueDelayedForTenant). Drop the stale
	// pending key and bail — the rightful claimer is already at work
	// and we must not steal the worker assignment.
	if t.Status != domain.StatusPending {
		return nil, false, r.dropEntry(pendingKey)
	}
	return &t, false, nil
}

// stageClaim stages the lease of t (already marked in progress): its pending
// key leaves, its in-progress key and body are written, its dedupe key is
// released and its TTL index moves.
func (r *TaskRepository) stageClaim(b *pebbledb.Batch, cmd domain.Command, tenantID string, pendingKey []byte, t *domain.Task, now time.Time) error {
	updatedJSON, _ := sonic.Marshal(t)
	if err := b.Delete(pendingKey, nil); err != nil {
		return err
	}
	if err := b.Set(KeyInprog(cmd, tenantID, t.ID), nil, nil); err != nil {
		return err
	}
	if err := b.Set(KeyTask(t.ID), updatedJSON, nil); err != nil {
		return err
	}
	if err := r.releaseDedupe(b, t); err != nil {
		return err
	}
	// Phase 6 / M2: lease lives in memory; task body's LeaseUntil
	// stays as the durable source of truth for recovery.
	return b.Set(KeyTTLIndex(taskTTLScore(t, now.Add(taskRetention)), t.ID), nil, nil)
}

// dropEntry deletes an index entry that no longer points at a task in its
// state. The task mostly took the entry along when it moved on, or when it was
// retired, so dropEntry looks before it pays for a replicated delete.
func (r *TaskRepository) dropEntry(key []byte) error {
	exists, err := r.db.Has(key)
	if err != nil || !exists {
		return err
	}
	return r.db.Delete(key)
}

// ClaimMany is the Phase 7 batch claim path. Pops up to `max` hints
// from the per-(cmd, tenant, prio) channels in priority order (highest
// first, FIFO within priority), loads each task body, validates, and
// writes ALL state transitions for the batch in a single Pebble batch
// with one commit. Compared to N sequential Claim calls this saves
// (N-1) batch.Close + (N-1) coalescer trips through the channel +
// reduces the total fsync amplification by amortizing the commit's
// fixed cost across N tasks. Drops invalid pending hints (ghost, bad
// JSON, status != PENDING) into the same batch so the channel and
// disk stay in sync without an extra round-trip.
//
// Returns the claimed tasks in pop order. May return fewer than `max`
// if channels emptied. Returns a nil slice (no error) when nothing was
// claimed — caller decides whether to retry.
//
// Reconciliation prelude (moveDueDelayed + requeueExpired) runs once
// before the pop loop, same as Claim.
func (r *TaskRepository) ClaimMany(ctx context.Context, workerID string, commands []domain.Command, leaseSeconds int, max int, inspectLimit int, maxAttemptsDefault int, tenantID string) ([]*domain.Task, error) {
	if max <= 0 {
		return nil, nil
	}
	if err := r.ensureLeaderDispatch(ctx); err != nil {
		return nil, err
	}
	if inspectLimit <= 0 {
		inspectLimit = defaultInspectLimit
	}
	// Same prelude as Claim: move due-delayed entries into pending and
	// rescue expired in-progress tasks (throttled). Both write through
	// the channel hints we're about to pop.
	for _, cmd := range commands {
		if _, err := r.moveDueDelayedForTenant(ctx, cmd, inspectLimit, tenantID); err != nil {
			return nil, err
		}
		if r.reconcile.shouldRun(cmd, tenantID) {
			if _, err := r.requeueExpired(ctx, cmd, inspectLimit, maxAttemptsDefault, tenantID); err != nil {
				return nil, err
			}
		}
	}

	type popped struct {
		cmd      domain.Command
		priority int
		seq      uint64
		id       string
	}
	hints := make([]popped, 0, max)
	committed := false
	// retiredHint[i] is set for a popped expired row: true once it retired
	// (its hint is dropped whatever happens to the claim batch), false while
	// it remains (its hint is republished).
	retiredHint := map[int]bool{}
	defer func() {
		for i, h := range hints {
			republish := !committed
			if retired, expired := retiredHint[i]; expired {
				republish = !retired
			}
			r.finishHint(h.cmd, tenantID, h.priority, pendingHint{seq: h.seq, id: h.id}, republish)
		}
	}()
	// Drain non-blocking, highest priority first, across all commands.
	// Stop when we hit max or every queue is empty in this pass.
collect:
	for _, cmd := range commands {
		ready := r.readyPriorities(cmd, tenantID)
		for p := coretask.MaxPriority; p >= coretask.MinPriority && len(hints) < max; p-- {
			if !ready.has(p) {
				continue
			}
			for len(hints) < max {
				h, ok := r.popHint(cmd, tenantID, p)
				if !ok {
					break
				}
				hints = append(hints, popped{cmd: cmd, priority: p, seq: h.seq, id: h.id})
			}
		}
		if len(hints) >= max {
			break collect
		}
	}
	if len(hints) == 0 {
		return nil, nil
	}
	if len(hints) == max {
		// The batch is full, so there may be more for the next claim. It
		// need not wait for the stripes of this one.
		for _, cmd := range commands {
			r.passOn(cmd, tenantID)
		}
	}
	ids := make([]string, len(hints))
	for i, h := range hints {
		ids[i] = h.id
	}
	stripes := r.db.lockTasks(ids) // see completeClaim
	defer stripes.Unlock()

	// Read every popped hint. Drop the bad ones (ghost / bad JSON /
	// status != pending) by deleting only their pending key — same
	// invariant as completeClaim, just folded into the batch. Expired rows
	// keep their hints in flight and retire in one batch after the leases
	// commit, so the leases start right after their rows were read.
	var expired []*domain.Task
	var expiredAt []int
	holdExpired := func(at int, task *domain.Task) {
		expired = append(expired, task)
		expiredAt = append(expiredAt, at)
		retiredHint[at] = false
	}
	var drops [][]byte
	live := make([]claimCandidate, 0, len(hints))
	for i, h := range hints {
		pendingKey := KeyPending(h.cmd, tenantID, h.priority, h.seq, h.id)
		taskJSON, err := r.db.Get(KeyTask(h.id))
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				drops = append(drops, pendingKey)
				continue
			}
			return nil, joinErrors(err, r.retireClaimManyRows(expired, expiredAt, retiredHint))
		}
		var t domain.Task
		if err := sonic.Unmarshal(taskJSON, &t); err != nil {
			drops = append(drops, pendingKey)
			continue
		}
		if err := r.db.checkTaskExpiry(&t); err != nil {
			if errors.Is(err, domain.ErrTaskExpired) {
				holdExpired(i, &t)
				continue
			}
			return nil, joinErrors(err, r.retireClaimManyRows(expired, expiredAt, retiredHint))
		}
		if t.Status != domain.StatusPending {
			// Stale hint — duplicate publication or recovery race. Drop
			// the pending key; the rightful claimer already owns it.
			drops = append(drops, pendingKey)
			continue
		}
		live = append(live, claimCandidate{at: i, cmd: h.cmd, pendingKey: pendingKey, row: t})
	}

	out, leases, err := r.commitClaimMany(workerID, tenantID, leaseSeconds, drops, live)
	for err != nil && errors.Is(err, domain.ErrTaskExpired) {
		// A live row's deadline passed after it was read. The refused batch
		// wrote nothing: hold that row with the expired ones and lease the
		// rest. Every retry drops at least one row, and none commits.
		kept := make([]claimCandidate, 0, len(live))
		for _, c := range live {
			if row := c.row; errors.Is(r.db.checkTaskExpiry(&row), domain.ErrTaskExpired) {
				holdExpired(c.at, &row)
				continue
			}
			kept = append(kept, c)
		}
		if len(kept) == len(live) {
			break
		}
		live = kept
		out, leases, err = r.commitClaimMany(workerID, tenantID, leaseSeconds, drops, live)
	}
	if err != nil {
		return nil, joinErrors(err, r.retireClaimManyRows(expired, expiredAt, retiredHint))
	}
	committed = true
	if len(out) == 0 && len(hints) == max {
		// Every hint of a full batch was stale and more may follow.
		r.signalUnseen(commands, tenantID)
	}
	// Lease table updates happen post-commit so a failed Pebble commit
	// doesn't leave the in-memory state ahead of disk.
	for i, t := range out {
		r.leases.Set(t.ID, workerID, t.Command, tenantID, leases[i])
		metrics.QueueDepth.WithLabelValues(string(t.Command), "ready").Dec()
	}
	// The leases are durable: a retirement failure now is logged, not
	// returned, and its rows keep their hints for a later claim.
	if err := r.retireClaimManyRows(expired, expiredAt, retiredHint); err != nil {
		slog.Warn("codeq: claim-many leased tasks but could not retire expired absolute rows; their hints were republished",
			"tenant", tenantID, "leased", len(out), "error", err)
	}
	return out, nil
}

// claimCandidate is a pending row ClaimMany read and is about to lease.
type claimCandidate struct {
	at         int
	cmd        domain.Command
	pendingKey []byte
	row        domain.Task
}

// commitClaimMany leases every candidate and drops every stale pending key in
// one batch. The leases start immediately before the commit. An empty batch
// is not replicated. It returns the leased tasks and their lease deadlines.
func (r *TaskRepository) commitClaimMany(workerID, tenantID string, leaseSeconds int, drops [][]byte, live []claimCandidate) ([]*domain.Task, []int64, error) {
	now := r.now()
	leaseUntil := now.Add(time.Duration(leaseSeconds) * time.Second).UTC()
	out := make([]*domain.Task, 0, len(live))
	leases := make([]int64, 0, len(live))
	b := r.db.Batch()
	defer b.Close()
	for _, key := range drops {
		if err := b.Delete(key, nil); err != nil {
			return nil, nil, err
		}
	}
	for _, c := range live {
		// A value copy per task: the returned pointers are independent and
		// a retry starts again from the row as read.
		t := c.row
		taskLease, err := r.db.limitTaskLease(&t, leaseUntil)
		if err != nil {
			return nil, nil, err
		}
		t.Status = domain.StatusInProgress
		t.LastKnownLocation = domain.LocationInProgress
		t.WorkerID = workerID
		t.LeaseUntil = taskLeaseText(&t, taskLease)
		t.Attempts++
		t.UpdatedAt = now
		// Phase 6 / M2: lease lives in-memory, recovered from task body
		// on restart; the caller sets it only after the durable commit.
		if err := r.stageClaim(b, c.cmd, tenantID, c.pendingKey, &t, now); err != nil {
			return nil, nil, err
		}
		out = append(out, &t)
		leases = append(leases, taskLeaseUnix(&t, taskLease))
	}
	if b.Empty() {
		return out, leases, nil
	}
	if err := r.db.CommitBatch(b); err != nil {
		return nil, nil, fmt.Errorf("commit claim-many: %w", err)
	}
	return out, leases, nil
}

// retireClaimManyRows retires the expired rows ClaimMany popped in one batch
// and records which of their hints can be dropped.
func (r *TaskRepository) retireClaimManyRows(expired []*domain.Task, expiredAt []int, retiredHint map[int]bool) error {
	retired, err := r.db.purgeAbsoluteRows(expired)
	for j, i := range expiredAt {
		retiredHint[i] = retired[j]
	}
	return err
}
