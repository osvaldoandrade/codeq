package pebble

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// queueStateKeyPrefix starts the key of a paused queue:
//
//	codeq/admin/queues/<tenant>/<cmd> → JSON domain.QueuePause
//
// Tenant and command are spelled as in the keys of the queue itself, so the
// record is about exactly the tasks those keys hold. The command comes last
// because an old one may contain a '/', which a tenant never does.
const queueStateKeyPrefix = "codeq/admin/queues/"

var (
	queueStateKeysStart = []byte(queueStateKeyPrefix)
	queueStateKeysEnd   = prefixUpper(queueStateKeysStart)
)

func (ref queueRef) stateKey() []byte {
	return []byte(queueStateKeyPrefix + ref.tenant + "/" + string(ref.cmd))
}

// refOfStateKey returns the queue a key of the queue states is about, and
// false for any other key.
func refOfStateKey(key []byte) (queueRef, bool) {
	name, isState := bytes.CutPrefix(key, queueStateKeysStart)
	if !isState {
		return queueRef{}, false
	}
	tenant, cmd, ok := strings.Cut(string(name), "/")
	return queueRef{cmd: domain.Command(cmd), tenant: tenant}, ok
}

// QueueStateStore keeps which queues are paused (ADR 0020). A paused queue has
// a record in the shard that holds the topics and the schedules, whether it has
// a topic or not, and one that is not paused has none. Writes work like those
// of the other two catalogs: one at a time on the leader, decided from the
// store, replicated and part of every snapshot.
type QueueStateStore struct {
	db     *DB
	mu     sync.Mutex
	paused *pausedQueues
}

// OpenQueueStateStore reads the queue states in catalog, the shard with the
// catalogs, and has the claims of that shard and of the others follow them from
// now on. It must run before the shards serve claims.
func OpenQueueStateStore(catalog *DB, otherShards ...*DB) (*QueueStateStore, error) {
	set := &pausedQueues{db: catalog, shards: append([]*DB{catalog}, otherShards...)}
	// Attached first and read second: a write that the state machine applies
	// meanwhile is either in what is read or looked at afterwards.
	for _, shard := range set.shards {
		shard.paused.Store(set)
	}
	if err := set.lookAll(); err != nil {
		return nil, err
	}
	return &QueueStateStore{db: catalog, paused: set}, nil
}

// Pause stores that the queue (cmd, tenantID) is paused, as pause describes it,
// and returns what is stored with true. A queue that is paused already stays as
// it is: Pause returns the earlier pause and false.
//
// A claim that had a task in hand before may still commit when Pause returns.
// TaskRepository.AwaitClaims waits for those.
func (s *QueueStateStore) Pause(ctx context.Context, cmd domain.Command, tenantID string, pause domain.QueuePause) (domain.QueuePause, bool, error) {
	ref := refOf(cmd, tenantID)
	unlock, err := s.lockForWrite(ctx)
	if err != nil {
		return domain.QueuePause{}, false, err
	}
	defer unlock()
	if stored, paused, err := s.paused.read(ref); err != nil || paused {
		return stored, false, err
	}
	pause.Paused = true
	body, err := json.Marshal(pause)
	if err != nil {
		return domain.QueuePause{}, false, fmt.Errorf("marshal the pause of queue %q: %w", cmd, err)
	}
	err = s.db.SetAudited(ctx, ref.stateKey(), body)
	s.paused.look(ref) // a write that failed may still have arrived
	if err != nil {
		return domain.QueuePause{}, false, fmt.Errorf("store the pause of queue %q: %w", cmd, err)
	}
	return pause, true, nil
}

// Resume ends the pause of the queue (cmd, tenantID) and wakes a claim that
// waits for it. It returns the pause it ended, which is not Paused when there
// was none.
func (s *QueueStateStore) Resume(ctx context.Context, cmd domain.Command, tenantID string) (domain.QueuePause, error) {
	ref := refOf(cmd, tenantID)
	unlock, err := s.lockForWrite(ctx)
	if err != nil {
		return domain.QueuePause{}, err
	}
	defer unlock()
	ended, paused, err := s.paused.read(ref)
	if err != nil || !paused {
		return domain.QueuePause{}, err
	}
	err = s.db.DeleteAudited(ctx, ref.stateKey())
	s.paused.look(ref)
	if err != nil {
		return domain.QueuePause{}, fmt.Errorf("end the pause of queue %q: %w", cmd, err)
	}
	return ended, nil
}

// Paused reports whether the queue (cmd, tenantID) is paused, as the claims of
// this node see it.
func (s *QueueStateStore) Paused(cmd domain.Command, tenantID string) bool {
	return s.paused.get(cmd, tenantID).Paused
}

// lockForWrite passes the leader gate, takes the lock of the store and passes
// the gate again: the leadership may have changed while it waited. A follower
// is refused here, also when there is nothing to write.
func (s *QueueStateStore) lockForWrite(ctx context.Context) (func(), error) {
	if err := s.checkWrite(ctx); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if err := s.checkWrite(ctx); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	return s.mu.Unlock, nil
}

func (s *QueueStateStore) checkWrite(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.db.RequireCurrentLeader(ctx)
}

// pausedQueues is the set of paused queues in memory, one for all shards of a
// node. A claim asks it for every queue it looks at, so an answer costs two
// atomic loads while no queue is paused, and a map lookup otherwise.
//
// It is a copy of the records. Whoever has written a record has the set look at
// it again, after the write and before the writer is answered: QueueStateStore
// for the writes it makes, DB.NoteApplied for those that arrive through the
// Raft log, on every node. A look reads the store and not the write, so the
// last one is right whatever order they come in. When a snapshot has replaced
// the state, or this node begins to lead, the set looks at every record.
//
// A nil set holds nothing.
type pausedQueues struct {
	db *DB // the shard with the records
	// shards are the ones whose claims ask this set.
	shards []*DB

	mu sync.Mutex // one look at a time
	// queues never changes once it is stored. nil is an empty one.
	queues atomic.Pointer[map[queueRef]domain.QueuePause]
}

// get returns the pause of a queue, or the zero value when it has none.
func (p *pausedQueues) get(cmd domain.Command, tenantID string) domain.QueuePause {
	if p == nil {
		return domain.QueuePause{}
	}
	queues := p.queues.Load()
	if queues == nil || len(*queues) == 0 {
		return domain.QueuePause{}
	}
	return (*queues)[refOf(cmd, tenantID)]
}

// read returns what the store says about a queue.
func (p *pausedQueues) read(ref queueRef) (domain.QueuePause, bool, error) {
	body, err := p.db.Get(ref.stateKey())
	if errors.Is(err, ErrNotFound) {
		return domain.QueuePause{}, false, nil
	}
	if err != nil {
		return domain.QueuePause{}, false, fmt.Errorf("read the state of queue %q: %w", ref.cmd, err)
	}
	pause, paused := decodePause(body)
	return pause, paused, nil
}

// decodePause reads a stored pause. A record that does not decode was still
// written to hold the queue back, so the queue stays paused, without the
// details, until somebody resumes it.
func decodePause(body []byte) (domain.QueuePause, bool) {
	var pause domain.QueuePause
	if err := json.Unmarshal(body, &pause); err != nil {
		return domain.QueuePause{Paused: true}, true
	}
	return pause, pause.Paused
}

// look brings the set up to date about one queue. If the queue is not paused
// any more, it wakes a claim that waits for it.
func (p *pausedQueues) look(ref queueRef) {
	if p == nil {
		return
	}
	p.mu.Lock()
	pause, paused, err := p.read(ref)
	if err != nil {
		// Held back until somebody knows better: a task that waits can still be
		// delivered, and one that was delivered cannot be called back.
		pause, paused = domain.QueuePause{Paused: true}, true
	}
	_, wasPaused := p.all()[ref]
	if paused || wasPaused {
		after := map[queueRef]domain.QueuePause{}
		maps.Copy(after, p.all())
		if paused {
			after[ref] = pause
		} else {
			delete(after, ref)
		}
		p.queues.Store(&after)
	}
	p.mu.Unlock()
	if wasPaused && !paused {
		p.wake(ref)
	}
}

// lookAll replaces the set with what the store says and wakes a claim for
// every queue that is not paused any more. When it fails the set stays as it
// was.
func (p *pausedQueues) lookAll() error {
	p.mu.Lock()
	after, err := p.readAll()
	if err != nil {
		p.mu.Unlock()
		return err
	}
	before := p.all()
	p.queues.Store(&after)
	p.mu.Unlock()
	for ref := range before {
		if _, paused := after[ref]; !paused {
			p.wake(ref)
		}
	}
	return nil
}

func (p *pausedQueues) readAll() (map[queueRef]domain.QueuePause, error) {
	it, err := p.db.Iter(queueStateKeysStart, queueStateKeysEnd)
	if err != nil {
		return nil, fmt.Errorf("read the queue states: %w", err)
	}
	defer it.Close()
	queues := map[queueRef]domain.QueuePause{}
	for valid := it.First(); valid; valid = it.Next() {
		ref, ok := refOfStateKey(it.Key())
		if !ok {
			continue
		}
		if pause, paused := decodePause(it.Value()); paused {
			queues[ref] = pause
		}
	}
	if err := it.Error(); err != nil {
		return nil, fmt.Errorf("read the queue states: %w", err)
	}
	return queues, nil
}

// refresh is lookAll for when the state was replaced or a leadership begins.
// Nobody can be told that it failed, so that goes to the log.
func (p *pausedQueues) refresh() {
	if p == nil {
		return
	}
	// A leadership can begin while the server shuts down.
	p.db.runOpen(func() {
		if err := p.lookAll(); err != nil {
			slog.Error("codeq: the paused queues could not be read; claims go by the ones known before",
				"event", "codeq_queue_states_unreadable", "error", err)
		}
	})
}

func (p *pausedQueues) all() map[queueRef]domain.QueuePause {
	if p == nil {
		return nil
	}
	if queues := p.queues.Load(); queues != nil {
		return *queues
	}
	return nil
}

// wake tells the claims that wait for a queue, on every shard, that it can be
// claimed from again.
func (p *pausedQueues) wake(ref queueRef) {
	for _, shard := range p.shards {
		shard.NoteQueueActivity(ref.cmd, ref.tenant)
	}
}

// queuePause returns the pause that holds back the claims of a queue on this
// node. It is not Paused when there is none.
func (d *DB) queuePause(cmd domain.Command, tenantID string) domain.QueuePause {
	return d.paused.Load().get(cmd, tenantID)
}

// pausedHere returns the set of paused queues if this shard holds its records,
// and nil otherwise.
func (d *DB) pausedHere() *pausedQueues {
	if set := d.paused.Load(); set != nil && set.db == d {
		return set
	}
	return nil
}

// AwaitClaims returns once every claim that had a task in hand when it was
// called has committed or given the task back. A claim takes no task of a queue
// that it sees is paused, so after a pause and AwaitClaims no lease of the queue
// begins until it is resumed.
func (r *TaskRepository) AwaitClaims(ctx context.Context) error {
	underWay := map[string]uint64{}
	r.dispatchMu.Lock()
	for id, f := range r.inflight {
		if f.own != 0 {
			underWay[id] = f.own
		}
	}
	r.dispatchMu.Unlock()
	return r.waitUntil(ctx, func() bool {
		r.dispatchMu.Lock()
		defer r.dispatchMu.Unlock()
		for id, own := range underWay {
			if f, inFlight := r.inflight[id]; inFlight && f.own == own {
				return false
			}
			delete(underWay, id)
		}
		return true
	})
}

// AwaitClaims waits for the claims of every shard.
func (s *ShardedTaskRepository) AwaitClaims(ctx context.Context) error {
	for _, shard := range s.shards {
		if err := shard.AwaitClaims(ctx); err != nil {
			return err
		}
	}
	return nil
}
