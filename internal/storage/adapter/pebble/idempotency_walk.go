package pebble

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/schedule"
)

// This file holds how the store forgets idempotency keys (#928). The record of a
// key names the task it made, and a create that finds the task gone makes another
// one, so the record is worth nothing from then on. What removes a task cannot
// remove the record with it, because the task does not know its key (ADR 0009). So
// the leader walks over the records and removes those whose task is gone. A record
// and its task are on one shard, in every form a key was ever stored in.
//
// The key of a slot of a schedule has a longer life: see slots.

const (
	// keyScan and keyScanBytes bound the records one step of the walk looks at, and
	// so what one commit of it removes. No rule bounds the length of a key.
	keyScan      = 1024
	keyScanBytes = 256 << 10
	// keyRest is how many times as long as a step took the walk rests after it.
	keyRest = 9
	// keyBudget bounds the time of one tick, which goes on where the last one
	// stopped.
	keyBudget = 30 * time.Second
	// keyRound is how long after the beginning of a round the next one begins.
	keyRound = 10 * time.Minute
)

// lockKey holds the stripe of an idempotency key, a deduplication key or an ID that
// a create brings, from the lookup to the commit. key is where the store has it. The
// lookup and the batch that records the key are not one compare-and-swap, so two
// creates that both miss it would both commit a task. The caller unlocks what it
// returns.
//
// A create with a deadline waits for absoluteMu while it holds the stripe. So
// whoever has absoluteMu must not wait for a stripe, and takes free ones (freeKeys).
func (d *DB) lockKey(key []byte) *sync.Mutex {
	stripe := d.keyStripes.of(string(key))
	d.keyStripes.lock(stripe)
	return &d.keyStripes.mu[stripe]
}

// freeKeys takes the stripes of keys that no create has in hand.
func (d *DB) freeKeys() *freeStripes { return &freeStripes{stripes: &d.keyStripes} }

// ---------- the walk ----------

// keyWalk goes over the idempotency keys of one shard, round after round, and
// removes the ones that nobody needs. Only the goroutine of its loop uses it.
//
// Most of what it looks at stays, and a store has as many keys as it has kept
// tasks. So the walk takes a small part of the time of a shard and no more: a step
// that takes long, on a slow disk or in a busy cluster, has a long rest behind it.
type keyWalk struct {
	db *DB
	// rest, budget and round are the constants of these names. Tests change them.
	rest          int
	budget, round time.Duration
	// next is where the round goes on. It is nil between two rounds.
	next []byte
	// begun is when the round began, or the last one.
	begun time.Time
}

func newKeyWalk(db *DB) *keyWalk {
	return &keyWalk{db: db, rest: keyRest, budget: keyBudget, round: keyRound}
}

// run goes on with the round, or begins one when it is time to at now.
func (w *keyWalk) run(ctx context.Context, now time.Time) (sweepResult, error) {
	if w.next == nil {
		if !w.begun.IsZero() && now.Sub(w.begun) < w.round {
			return sweepResult{}, nil
		}
		w.next, w.begun = []byte(pIdempo), now
	}
	var res sweepResult
	for stop := time.Now().Add(w.budget); ; {
		began := time.Now()
		removed, err := w.step(ctx, now)
		res.due += removed
		res.done += removed
		if isNotLeader(err) {
			// The next leader does its own rounds. This node goes on from here when
			// it leads again.
			return res, nil
		}
		if err != nil || w.next == nil || time.Now().After(stop) {
			return res, err
		}
		if !pause(ctx, time.Duration(w.rest)*time.Since(began)) {
			return res, nil
		}
	}
}

// step looks at the next records and removes the ones among them that nobody
// needs. It returns how many those were. When it fails the walk stays where it was.
func (w *keyWalk) step(ctx context.Context, now time.Time) (int, error) {
	epoch, err := w.db.currentLeadership(ctx)
	if err != nil {
		return 0, err
	}
	spent, next, err := w.db.spentKeys(w.next, now)
	if err != nil {
		return 0, err
	}
	removed, err := w.db.forgetKeys(epoch, spent)
	if err == nil {
		w.next = next
	}
	return removed, err
}

// keyRecord is the record of an idempotency key as the walk has read it.
type keyRecord struct{ key, id []byte }

// spentKeys looks at the records from start on and returns the ones that nobody
// needs at the given time, and where to go on. That is nil after the last record.
func (d *DB) spentKeys(start []byte, at time.Time) (spent []keyRecord, next []byte, err error) {
	it, err := d.Iter(start, prefixUpper([]byte(pIdempo)))
	if err != nil {
		return nil, nil, err
	}
	defer it.Close()
	slots, task := d.slotsAt(at), []byte(pTasks)
	looked, size := 0, 0
	for valid := it.First(); valid; valid = it.Next() {
		if looked == keyScan || size >= keyScanBytes {
			return spent, bytes.Clone(it.Key()), nil
		}
		looked++
		size += len(it.Key())
		if isSlot, over := slots.look(string(it.Key()[len(pIdempo):])); isSlot && !over {
			continue
		}
		task = append(task[:len(pTasks)], it.Value()...)
		stored, err := d.Has(task)
		if err != nil {
			return nil, nil, err
		}
		if !stored {
			spent = append(spent, keyRecord{key: bytes.Clone(it.Key()), id: bytes.Clone(it.Value())})
		}
	}
	return spent, nil, it.Error()
}

// forgetKeys removes records whose task was gone when they were read, in the
// leadership of epoch. It does so in one commit, and returns how many it removed.
//
// Only a create changes a record, and it holds the stripe of its key meanwhile. With
// the stripe in hand forgetKeys looks at the record again: if it names another task
// by now, the key is in use again. A create that comes later waits for the commit
// and finds no record. If somebody has the stripe the record stays for the next
// round, because the create that has it may well be about to write it.
func (d *DB) forgetKeys(epoch uint64, records []keyRecord) (int, error) {
	stripes := d.freeKeys()
	defer stripes.Unlock()
	b := d.Batch()
	defer b.Close()
	removed := 0
	for _, r := range records {
		if !stripes.take(string(r.key)) {
			continue
		}
		id, err := d.Get(r.key)
		if errors.Is(err, ErrNotFound) || err == nil && !bytes.Equal(id, r.id) {
			continue
		}
		if err == nil {
			err = b.Delete(r.key, nil)
		}
		if err != nil {
			return 0, err
		}
		removed++
	}
	if removed == 0 {
		return 0, nil
	}
	// Another leader may have used the keys since, and this store may not know yet.
	if d.leadershipEpoch() != epoch {
		return 0, &NotLeaderError{}
	}
	if err := d.CommitBatch(b); err != nil {
		return 0, err
	}
	return removed, nil
}

// pause waits for d and reports false if ctx ends first.
func pause(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// ---------- the slots of schedules ----------

// slots tells which slots of the schedules of a store are over at a time. The
// record of a slot says that it has had its task, which can be gone for long while
// the slot comes up again. So it stays until the slot is over, and with a slot that
// is over a create is refused whether the record is there or not.
//
// A slot is over when it is older than schedule.SlotKeyKept, and its schedule is
// past it or does not exist.
type slots struct {
	schedules *ScheduleStore
	at        time.Time
	// id is the schedule that was read last, and current what was found. The records
	// of one schedule lie next to each other.
	id      string
	current schedule.Schedule
	exists  bool
}

func (d *DB) slotsAt(at time.Time) *slots { return &slots{schedules: NewScheduleStore(d), at: at} }

// look reports whether a stored key is that of a slot, and whether that slot is
// over.
func (s *slots) look(key string) (isSlot, over bool) {
	id, slot, isSlot := schedule.SlotOf(key)
	if !isSlot || s.at.Sub(slot) < schedule.SlotKeyKept {
		return isSlot, false
	}
	if id != s.id {
		current, exists, err := s.schedules.read(id)
		if err != nil {
			// Nobody can say where it goes on. The scan for due schedules fails
			// with the same error, and that is in the log.
			return true, false
		}
		s.id, s.current, s.exists = id, current, exists
	}
	return true, !s.exists || s.current.Past(slot)
}
