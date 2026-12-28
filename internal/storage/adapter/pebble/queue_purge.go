package pebble

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/observability/metrics"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// purgeChunk bounds the entries one commit of a purge removes, for the reasons
// of dlqRequeueChunk.
const purgeChunk = 64

// PurgeQueue removes tasks that wait in one state of the (cmd, tenant) queue,
// ready, delayed or dead-lettered, in the order they are listed. What it removes
// of a task is what DeleteTask removes. It never removes a task in progress, and
// skips one that a claim or another operation has in hand.
//
// limit bounds the entries one call removes, so a call that met entries without
// a task purges fewer tasks. A task that arrives while the call runs can go too.
// Remaining reports whether the state still holds entries after the call. A
// failure keeps the chunks already committed.
//
// The claim hints of the ready tasks it removes stay in memory, as after a
// delete. The claims that meet them drop them.
func (r *TaskRepository) PurgeQueue(ctx context.Context, cmd domain.Command, tenantID string, state domain.QueueState, limit int) (*domain.QueuePurge, error) {
	if !state.Purgeable() {
		return nil, domain.ErrInvalidPurgeState
	}
	spans, err := stateRanges(cmd, tenantID, state)
	if err != nil {
		return nil, err
	}
	if err := r.ensureLeaderDispatch(ctx); err != nil {
		return nil, err
	}
	p := &purge{TaskRepository: r, cmd: cmd, tenantID: tenantID, entries: r.db.entriesOf(cmd, tenantID, state), left: limit}
	// Also what a call has removed that fails on the way.
	defer func() { audit.FromContext(ctx).Count(audit.DetailPurged, p.purged) }()
	for _, span := range spans {
		if err := p.empty(ctx, span); err != nil {
			return nil, err
		}
	}
	remaining, err := p.entries.exist()
	if err != nil {
		return nil, err
	}
	return &domain.QueuePurge{Purged: p.purged, Remaining: remaining}, nil
}

// purge is one call of PurgeQueue.
type purge struct {
	*TaskRepository
	cmd      domain.Command
	tenantID string
	entries  queueEntries // the ones it is asked to remove
	left     int          // how many more of them it may remove
	purged   int          // how many tasks it has removed
}

// empty removes the entries of span, chunk by chunk, until none is left that it
// can take or the call has done its share.
func (p *purge) empty(ctx context.Context, span keyRange) error {
	var after []byte
	for p.left > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		last, err := p.chunk(ctx, span, after)
		if err != nil || last == nil {
			return err
		}
		after = last
	}
	return nil
}

// chunk handles the next entries of span after the key after, from the start
// when it is nil, in one commit. It returns the last entry it visited, or nil
// when there was none.
func (p *purge) chunk(ctx context.Context, span keyRange, after []byte) ([]byte, error) {
	if p.entries.state == domain.QueueStateDelayed {
		// The delayed move works through the same entries. It stays away while
		// its flag is taken, instead of waiting for tasks that are gone then.
		unlock, err := p.lockDelayed(ctx, p.cmd, p.tenantID)
		if err != nil {
			return nil, err
		}
		defer unlock()
	}
	keys, err := p.entries.keysAfter(span, after, min(p.left, purgeChunk))
	if err != nil || len(keys) == 0 {
		return nil, err
	}
	held := p.reserveFree(keys)
	defer func() {
		for id := range held {
			p.release(id)
		}
	}()
	return keys[len(keys)-1], p.remove(keys, held)
}

// remove deletes the entries of keys whose task is in held, and those tasks, in
// one replicated batch. It holds their stripes meanwhile.
func (p *purge) remove(keys [][]byte, held map[string]struct{}) error {
	stripes := p.db.lockTasks(slices.Collect(maps.Keys(held)))
	defer stripes.Unlock()
	b := p.db.Batch()
	defer b.Close()
	entries := 0
	tasks := make(map[string]struct{}, len(held)) // an older release can have left two entries of a task
	var keyed []*domain.Task
	for _, key := range keys {
		id := indexedID(key)
		if _, ok := held[id]; !ok {
			continue
		}
		found, task, err := p.stage(b, key, id)
		if err != nil {
			return err
		}
		if found {
			entries++
		}
		if task == nil {
			continue
		}
		tasks[id] = struct{}{}
		if task.ConcurrencyKey != "" {
			keyed = append(keyed, task)
		}
	}
	if entries == 0 {
		return nil
	}
	if err := p.db.CommitBatch(b); err != nil {
		return fmt.Errorf("commit purge: %w", err)
	}
	p.count(entries, len(tasks))
	p.leaveKeys(keyed)
	return nil
}

// leaveKeys takes purged tasks out of their concurrency keys.
func (p *purge) leaveKeys(tasks []*domain.Task) {
	switch p.entries.state {
	case domain.QueueStateReady:
		p.forgetParked(tasks...)
	case domain.QueueStateDelayed:
		for _, t := range tasks {
			p.leases.endHold(t.ID)
		}
	default: // a dead letter takes no room in its key
	}
}

// stage adds to b the removal of the entry key and, if it waits there, of the
// task id, which it returns. found is false when the entry is gone: the task has
// moved on since the scan. If it waits again already, it has a later entry, which
// the scan has yet to come to.
func (p *purge) stage(b *pebbledb.Batch, key []byte, id string) (found bool, task *domain.Task, err error) {
	if found, err = p.db.Has(key); err != nil || !found {
		return false, nil, err
	}
	if task, err = p.queuedTask(id, p.cmd, p.tenantID, p.waitsHere); err != nil {
		return false, nil, err
	}
	if task != nil {
		if err := p.stageDelete(b, task); err != nil {
			return false, nil, err
		}
	}
	return true, task, b.Delete(key, nil)
}

// waitsHere reports whether t is in the state that is purged. A task has one
// state, whatever entries an older release left of it.
func (p *purge) waitsHere(t *domain.Task) bool {
	switch p.entries.state {
	case domain.QueueStateReady:
		return t.Status == domain.StatusPending && t.LastKnownLocation != domain.LocationDelayed
	case domain.QueueStateDelayed:
		return coretask.AwaitsDelayedMove(t)
	default:
		return t.Status == domain.StatusFailed
	}
}

// count adds up what a committed chunk has removed.
func (p *purge) count(entries, tasks int) {
	p.left -= entries
	p.purged += tasks
	if p.entries.state == domain.QueueStateReady {
		metrics.QueueDepth.WithLabelValues(string(p.cmd), "ready").Sub(float64(tasks))
	}
}

// PurgeQueue walks the shards in order and purges up to limit entries on the
// ones this node leads. See drainShards for a shard that another node leads.
func (s *ShardedTaskRepository) PurgeQueue(ctx context.Context, cmd domain.Command, tenantID string, state domain.QueueState, limit int) (*domain.QueuePurge, error) {
	out, err := s.drainShards(cmd, tenantID, state, limit, func(sh *TaskRepository, limit int) (drained, error) {
		res, err := sh.PurgeQueue(ctx, cmd, tenantID, state, limit)
		if err != nil {
			return drained{}, err
		}
		return drained{tasks: res.Purged, remaining: res.Remaining}, nil
	})
	if err != nil {
		return nil, err
	}
	return &domain.QueuePurge{Purged: out.tasks, Remaining: out.remaining}, nil
}

// drained is what a call that empties a part of a queue did: how many tasks it
// took out, and whether there is more.
type drained struct {
	tasks     int
	remaining bool
}

// drainShards runs drain on the shards in order, each time with what is left of
// limit, and adds up the answers. drain takes tasks out of one state of the
// (cmd, tenant) queue. A shard led elsewhere is skipped, but its entries still
// count toward remaining. When the led shards gave nothing and a shard led
// elsewhere still holds entries, its not-leader error is returned so the HTTP
// layer forwards the call to that shard's leader: a client repeating the call
// while there is more always reaches a node that can make progress.
func (s *ShardedTaskRepository) drainShards(cmd domain.Command, tenantID string, state domain.QueueState, limit int, drain func(sh *TaskRepository, limit int) (drained, error)) (drained, error) {
	var out drained
	var elsewhere error
	for _, sh := range s.shards {
		res, err := drain(sh, limit-out.tasks)
		if isNotLeader(err) {
			notLeader := err
			if res.remaining, err = sh.db.entriesOf(cmd, tenantID, state).exist(); res.remaining && elsewhere == nil {
				elsewhere = notLeader
			}
		}
		if err != nil {
			return drained{}, err
		}
		out.tasks += res.tasks
		out.remaining = out.remaining || res.remaining
	}
	if out.tasks == 0 && elsewhere != nil {
		return drained{}, elsewhere
	}
	return out, nil
}

// queuedTask loads the task that an entry of the (cmd, tenant) queue points at
// and that is still where the entry says, which inState decides. It returns nil
// without error when the entry is a leftover: the body is gone, does not decode,
// is in another state, belongs to another queue, or is past its deadline and
// waits for the sweep that retires it.
func (r *TaskRepository) queuedTask(id string, cmd domain.Command, tenantID string, inState func(*domain.Task) bool) (*domain.Task, error) {
	body, err := r.db.Get(KeyTask(id))
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	task, decoded := decodeTask(body)
	if !decoded || !inState(task) || !inQueue(task, cmd, tenantID) {
		return nil, nil
	}
	if err := r.db.checkTaskExpiry(task); err != nil {
		if errors.Is(err, domain.ErrTaskExpired) {
			return nil, nil
		}
		return nil, err
	}
	return task, nil
}
