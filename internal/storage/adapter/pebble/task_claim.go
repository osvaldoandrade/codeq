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
	hint     takenHint
}

func (e *expiredHints) hold(h heldHint, task *domain.Task) {
	e.tasks = append(e.tasks, task)
	e.hints = append(e.hints, h)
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
		r.letGo(held.tenantID, h, !retired[i])
	}
	held.tasks, held.hints = held.tasks[:0], held.hints[:0]
	return err
}

// popFromAnyPriority walks priorities high→low. For each priority it grabs
// the lowest-seq pending key (FIFO within bucket), atomically deletes it,
// adds the id to the inprog set, updates the task body, and writes the
// lease — all in one batch so we never observe a half-moved task.
func (r *TaskRepository) popFromAnyPriority(ctx context.Context, workerID string, cmd domain.Command, leaseSeconds int, tenantID string, remaining *int, held *expiredHints) (*domain.Task, bool, error) {
	view, err := r.lookAt(ctx, cmd, tenantID)
	if err != nil {
		return nil, false, err
	}
	for p := coretask.MaxPriority; p >= coretask.MinPriority && *remaining > 0; p-- {
		if !view.ready.has(p) {
			continue
		}
		t, ok, err := r.tryPopPriority(ctx, workerID, cmd, p, leaseSeconds, tenantID, &view, remaining, held)
		if err != nil {
			return nil, false, err
		}
		if ok {
			return t, true, nil
		}
	}
	return nil, false, ctx.Err()
}

func (r *TaskRepository) tryPopPriority(ctx context.Context, workerID string, cmd domain.Command, priority, leaseSeconds int, tenantID string, view *queueView, remaining *int, held *expiredHints) (*domain.Task, bool, error) {
	for *remaining > 0 {
		hint, ok := r.popHintWithinBudget(ctx, cmd, tenantID, priority, view, remaining)
		if !ok {
			return nil, false, ctx.Err()
		}
		h := heldHint{cmd: cmd, priority: priority, hint: hint}
		task, result, err := r.claimHint(ctx, workerID, tenantID, leaseSeconds, h)
		if err == nil && result == claimExpired {
			// The hint stays in flight until its row retires with the rest. The
			// task will never run, so the next one, for which this claim may need
			// the place, does not have to wait for that.
			r.giveBack(&h.hint)
			held.hold(h, task)
			continue
		}
		if result == claimTaken {
			h.hint.place, h.hint.room = nil, nil // the lease has them
		}
		r.letGo(tenantID, h, err != nil)
		if err != nil || result == claimTaken {
			return task, result == claimTaken, err
		}
		if result == claimGone {
			// There was nothing to inspect. Deleting a whole queue leaves as
			// many of these as it had tasks, and the claim that comes next has
			// to get to the task behind them. Each is met once.
			*remaining++
		}
		// A retired/stale hint is not proof this priority is empty. Keep
		// looking before the caller backs off and fresh tasks expire behind it.
	}
	return nil, false, ctx.Err()
}

// claimHint is completeClaim for a hint that the claim has just taken. If it panics, the
// hint goes back to the queue.
func (r *TaskRepository) claimHint(ctx context.Context, workerID, tenantID string, leaseSeconds int, h heldHint) (*domain.Task, claimResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, claimSkipped, err
	}
	returned := false
	defer func() {
		if !returned {
			r.letGo(tenantID, h, true)
		}
	}()
	task, result, err := r.completeClaim(ctx, workerID, tenantID, leaseSeconds, h)
	returned = true
	return task, result, err
}

// claimResult is what completeClaim did with one hint.
type claimResult int

const (
	// claimSkipped: the entry of the hint was stale and is dropped.
	claimSkipped claimResult = iota
	// claimTaken: the task is leased to the worker, and what the claim took
	// under the limits is the lease's.
	claimTaken
	// claimExpired: the row is expired; the caller holds the hint until the
	// row retires in a batch.
	claimExpired
	// claimGone: the entry of the hint had gone before. The hint led nowhere.
	claimGone
)

// completeClaim performs the durable side of a claim. Because the channel
// hint carries the seq we used at enqueue time, we can rebuild the exact
// pending key with KeyPending — no iterator scan. The hot path is now:
// 2 Gets (index entry, task body) + 1 batch commit (5 ops). Pebble's internal
// write lock serializes the commits but at microsecond cost.
//
// The hint leads to its own entry only, so that entry is read first. The task
// the hint was made for may have been deleted, and the row may be another task
// that got its ID (#839).
//
// It holds the stripe of the task, although no other claim can meet it while
// its hint is in flight. Without the stripe the delayed move could reset the
// task under its new worker, if the task has a delayed entry too, and the nack
// that returned the task could drop the lease of a claim that found it by
// refilling a deep queue, before the nack was done.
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
func (r *TaskRepository) completeClaim(ctx context.Context, workerID, tenantID string, leaseSeconds int, held heldHint) (*domain.Task, claimResult, error) {
	cmd, h := held.cmd, held.hint
	stripe := r.db.lockTask(h.id)
	defer stripe.Unlock()
	pendingKey := KeyPending(cmd, tenantID, held.priority, h.seq, h.id)
	if ready, err := r.db.Has(pendingKey); err != nil || !ready {
		return nil, claimGone, err
	}
	row, expired, err := r.readClaimable(cmd, tenantID, h.id)
	if err != nil {
		return nil, claimSkipped, err
	}
	if row == nil {
		return nil, claimSkipped, r.db.Delete(pendingKey)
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
	t.ClaimedAt = &now

	b := r.db.Batch()
	defer b.Close()
	if err := r.stageClaim(b, pendingKey, h.seq, &t, now); err != nil {
		return nil, claimSkipped, err
	}
	// The entry was there under the stripe. Only the retirement of an expired
	// task could have removed it since, and the commit refuses such a task.
	if err := r.db.commitBatchKnown(ctx, b, true, nil); err != nil {
		if r.expiredSinceRead(err, row) {
			return row, claimExpired, nil
		}
		return nil, claimSkipped, fmt.Errorf("commit claim: %w", err)
	}
	r.leases.grant(h.id, leaseEntry{workerID: workerID, cmd: cmd, tenantID: tenantID, untilU: taskLeaseUnix(leaseUntil), place: h.place}, h.room)
	r.db.dropRetiredLease(&t)
	countWait(row, now)
	trimForWorker(&t)
	return &t, claimTaken, nil
}

// countWait counts the time that a task waited until its claim. row is the task
// as it was before: whatever makes a task ready notes the time in UpdatedAt.
func countWait(row *domain.Task, claimed time.Time) {
	// The clock of the node that led before may have been ahead.
	wait := max(claimed.Sub(row.UpdatedAt), 0)
	metrics.TaskWaitSeconds.WithLabelValues(metrics.Command(row.Command)).Observe(wait.Seconds())
}

// trimForWorker takes off a claimed task what is not for its worker (see
// repository.TaskRepository). The stored task keeps it.
func trimForWorker(t *domain.Task) { t.AttemptLog, t.Recipients = nil, nil }

// expiredSinceRead reports a lease commit refused because the row's absolute
// deadline passed after it was read. The commit wrote nothing, and the row is
// now an expired row like any other.
func (r *TaskRepository) expiredSinceRead(err error, row *domain.Task) bool {
	return errors.Is(err, domain.ErrTaskExpired) && errors.Is(r.db.checkTaskExpiry(row), domain.ErrTaskExpired)
}

// readClaimable loads the row behind a ready entry of (cmd, tenantID). It
// returns a pending row ready to lease, or an expired absolute row
// (expired=true). It returns nil when the entry is stale: it leads to nothing a
// claim of this queue may take, and the caller drops it.
func (r *TaskRepository) readClaimable(cmd domain.Command, tenantID, id string) (*domain.Task, bool, error) {
	taskJSON, err := r.db.Get(KeyTask(id))
	if errors.Is(err, ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	t, decoded := decodeTask(taskJSON)
	if !decoded || !inQueue(t, cmd, tenantID) {
		return nil, false, nil
	}
	if err := r.db.checkTaskExpiry(t); err != nil {
		if errors.Is(err, domain.ErrTaskExpired) {
			return t, true, nil
		}
		return nil, false, err
	}
	// Defense in depth: only PENDING tasks may transition to INPROG.
	// If we got here with the task already INPROG / COMPLETED / FAILED,
	// it has a second pending key (recovery race or a missed single-flight
	// in moveDueDelayedForTenant). The key is stale — the rightful claimer is
	// already at work and we must not steal the worker assignment.
	if t.Status != domain.StatusPending {
		return nil, false, nil
	}
	return t, false, nil
}

// stageClaim stages the lease of t (already marked in progress): its pending
// key, which has the sequence seq, leaves, its in-progress key and body are
// written, its dedupe key is released and its TTL index moves.
func (r *TaskRepository) stageClaim(b *pebbledb.Batch, pendingKey []byte, seq uint64, t *domain.Task, now time.Time) error {
	updatedJSON, _ := sonic.Marshal(t)
	if err := b.Delete(pendingKey, nil); err != nil {
		return err
	}
	if err := setInProgress(b, t, seq); err != nil {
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
	return r.db.stageTimeEntry(b, t, now)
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

// batchHint is a hint a batch claim has in hand, with the key of its entry.
type batchHint struct {
	heldHint
	entry []byte
}

// popBatch pops up to max hints, highest priority first within each command,
// and takes the stripes of their tasks. Every hint it returns leads to an entry.
// The others are finished and replaced, so there are fewer than max only when
// the queues have no more, or when a limit leaves no room for more.
//
// What counts is the entry as it is under the stripe (see completeClaim), and
// the stripes of a claim are taken in one call. So when some hints of a batch led
// nowhere it gives the stripes back, fills itself up and looks at all entries
// again. Where one such hint is there may be thousands: those it meets while it
// fills itself up it finishes one by one, without a stripe.
func (r *TaskRepository) popBatch(ctx context.Context, commands []domain.Command, tenantID string, max int) ([]batchHint, heldStripes, error) {
	hints := make([]batchHint, 0, max)
	var err error
	for again := false; ; again = true {
		if hints, err = r.fillBatch(ctx, hints, commands, tenantID, max, again); err != nil {
			break
		}
		if len(hints) == max {
			// There may be more for the next claim. It need not wait for the
			// stripes of this one.
			for _, cmd := range commands {
				r.passOn(cmd, tenantID)
			}
		}
		ids := make([]string, len(hints))
		for i, h := range hints {
			ids[i] = h.hint.id
		}
		stripes := r.db.lockTasks(ids)
		popped := len(hints)
		hints, err = r.finishGone(hints, tenantID)
		if err == nil && len(hints) == popped {
			return hints, stripes, nil
		}
		stripes.Unlock()
		if err != nil {
			break
		}
	}
	for _, h := range hints {
		r.letGo(tenantID, h.heldHint, true)
	}
	return nil, heldStripes{}, err
}

// fillBatch pops hints until there are max of them, the queues have no more, or
// a limit leaves no room for more. If check is set it adds only hints that lead
// to an entry.
func (r *TaskRepository) fillBatch(ctx context.Context, hints []batchHint, commands []domain.Command, tenantID string, max int, check bool) ([]batchHint, error) {
	for _, cmd := range commands {
		if len(hints) == max {
			break
		}
		view, err := r.lookAt(ctx, cmd, tenantID)
		if err != nil {
			return hints, err
		}
		for p := coretask.MaxPriority; p >= coretask.MinPriority; p-- {
			for view.ready.has(p) && len(hints) < max {
				h, ok := r.popHintWithinBudget(ctx, cmd, tenantID, p, &view, nil)
				if !ok {
					break
				}
				hints = append(hints, batchHint{
					heldHint: heldHint{cmd, p, h},
					entry:    KeyPending(cmd, tenantID, p, h.seq, h.id),
				})
				if !check {
					continue
				}
				last := len(hints) - 1
				kept, err := r.finishGone(hints[last:], tenantID)
				if hints = hints[:last+len(kept)]; err != nil {
					return hints, err
				}
			}
		}
	}
	return hints, ctx.Err()
}

// finishGone finishes the hints whose entry has gone and returns the others.
func (r *TaskRepository) finishGone(hints []batchHint, tenantID string) ([]batchHint, error) {
	kept := hints[:0]
	for i, h := range hints {
		ready, err := r.db.Has(h.entry)
		if err != nil {
			return append(kept, hints[i:]...), err
		}
		if !ready {
			r.letGo(tenantID, h.heldHint, false)
			continue
		}
		kept = append(kept, h)
	}
	return kept, nil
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
// claimed — caller decides whether to retry. Hints that lead nowhere do not
// count (popBatch).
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

	hints, stripes, err := r.popBatch(ctx, commands, tenantID, max)
	if err != nil {
		return nil, err
	}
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
			r.letGo(tenantID, h.heldHint, republish)
		}
	}()
	defer stripes.Unlock()
	if len(hints) == 0 {
		return nil, nil
	}

	// Read the task behind every entry. Drop the stale entries (ghost / bad
	// JSON / status != pending) — same invariant as completeClaim, just folded
	// into the batch. Expired rows keep their hints in flight and retire in one
	// batch after the leases commit, so the leases start right after their rows
	// were read.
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
		row, late, err := r.readClaimable(h.cmd, tenantID, h.hint.id)
		switch {
		case err != nil:
			return nil, joinErrors(err, r.retireClaimManyRows(expired, expiredAt, retiredHint))
		case row == nil:
			drops = append(drops, h.entry)
		case late:
			holdExpired(i, row)
		default:
			live = append(live, claimCandidate{at: i, pendingKey: h.entry, seq: h.hint.seq, row: *row})
		}
	}

	out, leases, err := r.commitClaimMany(workerID, leaseSeconds, drops, live)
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
		out, leases, err = r.commitClaimMany(workerID, leaseSeconds, drops, live)
	}
	if err != nil {
		return nil, joinErrors(err, r.retireClaimManyRows(expired, expiredAt, retiredHint))
	}
	committed = true
	if len(out) == 0 && len(hints) == max {
		// Every entry of a full batch was stale and more may follow.
		r.signalUnseen(commands, tenantID)
	}
	// Lease table updates happen post-commit so a failed Pebble commit
	// doesn't leave the in-memory state ahead of disk.
	for i, t := range out {
		taken := &hints[live[i].at].hint
		r.leases.grant(t.ID, leaseEntry{workerID: workerID, cmd: t.Command, tenantID: tenantID, untilU: leases[i], place: taken.place}, taken.room)
		taken.place, taken.room = nil, nil
		r.db.dropRetiredLease(t)
		countWait(&live[i].row, t.UpdatedAt)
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
	pendingKey []byte
	seq        uint64 // the one in pendingKey
	row        domain.Task
}

// commitClaimMany leases every candidate and drops every stale pending key in
// one batch. The leases start immediately before the commit. An empty batch
// is not replicated. It returns the leased tasks and their lease deadlines.
func (r *TaskRepository) commitClaimMany(workerID string, leaseSeconds int, drops [][]byte, live []claimCandidate) ([]*domain.Task, []int64, error) {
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
		claimedAt := now
		t.ClaimedAt = &claimedAt
		// Phase 6 / M2: lease lives in-memory, recovered from task body
		// on restart; the caller sets it only after the durable commit.
		if err := r.stageClaim(b, c.pendingKey, c.seq, &t, now); err != nil {
			return nil, nil, err
		}
		trimForWorker(&t)
		out = append(out, &t)
		leases = append(leases, taskLeaseUnix(taskLease))
	}
	if b.Empty() {
		return out, leases, nil
	}
	// As in completeClaim, the entries of the live rows are still there. The
	// commit does not look at the rows of the drops, so it looks at the entries.
	if err := r.db.commitBatchKnown(context.Background(), b, len(drops) == 0, nil); err != nil {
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
