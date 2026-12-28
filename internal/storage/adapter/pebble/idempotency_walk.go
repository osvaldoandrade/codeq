package pebble

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"time"

	pebbledb "github.com/cockroachdb/pebble"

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
	// keyScan is how many records the walk looks at in a step, and keyPause how long it
	// rests after one. So it looks at 1,000 a second at most, unless creates add more
	// than half as many. See scan.
	keyScan  = 64
	keyPause = 64 * time.Millisecond
	// keyScanBytes bounds the records of a step, and so what one commit of it removes.
	// No rule bounds the length of a key.
	keyScanBytes = 256 << 10
	// keyRest is how many times as long the walk rests as it has looked at records
	// that stay. See restAfter.
	keyRest = 9
	// keyBudget bounds the time of one tick. The next one goes on from there.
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
type keyWalk struct {
	db *DB
	// pause, rest, budget and round are the constants of these names. Tests change
	// them.
	pause         time.Duration
	rest          int
	budget, round time.Duration
	// next is where the round goes on. It is nil between two rounds.
	next []byte
	// begun is when the round began, or the last one.
	begun time.Time
	// added is how many records creates had added at the last step.
	added int64
}

func newKeyWalk(db *DB) *keyWalk {
	return &keyWalk{db: db, pause: keyPause, rest: keyRest, budget: keyBudget, round: keyRound}
}

// run goes on with the round, or begins one when it is time to at now. It comes back
// when the round or its own time is over, and when ctx ends.
func (w *keyWalk) run(ctx context.Context, now time.Time) (sweepResult, error) {
	if w.next == nil {
		if !w.begun.IsZero() && now.Sub(w.begun) < w.round {
			return sweepResult{}, nil
		}
		w.next, w.begun = []byte(pIdempo), now
	}
	w.added = w.db.keysAdded.Load()
	var res sweepResult
	for stop := time.Now().Add(w.budget); ctx.Err() == nil; {
		removed, rest, err := w.step(ctx, now)
		res.due += removed
		res.done += removed
		if isNotLeader(err) {
			// The next leader does its own rounds. This node goes on from here when
			// it leads again.
			break
		}
		if err != nil || w.next == nil || time.Now().After(stop) {
			return res, err
		}
		sleep(ctx, rest)
	}
	return res, nil
}

// step looks at the next records and removes the ones among them that nobody
// needs. It returns how many those were, and how long to rest now. When it fails the
// walk stays where it was.
func (w *keyWalk) step(ctx context.Context, now time.Time) (removed int, rest time.Duration, err error) {
	epoch, err := w.db.currentLeadership(ctx)
	if err != nil {
		return 0, 0, err
	}
	began := time.Now()
	part, err := w.db.lookAtKeys(ctx, w.next, w.scan(), now)
	if err != nil {
		return 0, 0, err
	}
	rest = w.restAfter(time.Since(began), part)
	if removed, err = w.db.forgetKeys(epoch, part.spent); err == nil {
		w.next = part.next
	}
	return removed, rest, err
}

// scan returns how many records the next step looks at.
//
// A step takes time from the creates and the claims, because it is part of a commit
// that they wait for. They do not notice a small one, and what has piled up can wait
// for hours. But the walk must not fall behind the creates, or the store grows for
// ever. So it looks at two records for each one that they have added since the last
// step, when that is more.
func (w *keyWalk) scan() int {
	added := w.db.keysAdded.Load()
	more := added - w.added
	w.added = added
	return max(keyScan, int(2*more))
}

// restAfter returns how long to rest after looks that took so long.
//
// A look at a record that stays is for nothing, and the next round repeats it. It
// can be a read from the disk, because the task lies elsewhere in the store than the
// record. So such looks take a tenth of the time at most. What is removed was worth
// its look, and only has the pause behind it.
func (w *keyWalk) restAfter(took time.Duration, part keyPart) time.Duration {
	inVain := took * time.Duration(part.looked-len(part.spent)) / time.Duration(max(part.looked, 1))
	return max(w.pause, inVain*time.Duration(w.rest))
}

// keyRecord is the record of an idempotency key as the walk has read it.
type keyRecord struct{ key, id []byte }

// keyPart is what the walk found in one part of the records.
type keyPart struct {
	looked int         // how many there are
	spent  []keyRecord // the ones that nobody needs
	next   []byte      // where the next part begins, nil after the last record
}

// lookAtKeys looks at so many records from start on, and tells which of them nobody
// needs at the given time. The part ends early when it gets too large, or ctx ends.
func (d *DB) lookAtKeys(ctx context.Context, start []byte, scan int, at time.Time) (part keyPart, err error) {
	it, err := d.Iter(start, prefixUpper([]byte(pIdempo)))
	if err != nil {
		return part, err
	}
	defer it.Close()
	slots, task, size := d.slotsAt(at), []byte(pTasks), 0
	for valid := it.First(); valid; valid = it.Next() {
		if part.looked >= scan || size >= keyScanBytes || ctx.Err() != nil {
			part.next = bytes.Clone(it.Key())
			return part, nil
		}
		part.looked++
		size += len(it.Key()) + len(it.Value())
		if isSlot, over := slots.look(string(it.Key()[len(pIdempo):])); isSlot && !over {
			continue
		}
		task = append(task[:len(pTasks)], it.Value()...)
		stored, err := d.Has(task)
		if err != nil {
			return part, err
		}
		if !stored {
			part.spent = append(part.spent, keyRecord{key: bytes.Clone(it.Key()), id: bytes.Clone(it.Value())})
		}
	}
	return part, it.Error()
}

// forgetKeys removes records whose task was gone when they were read, in the
// leadership of epoch. It does so in one commit, and returns how many it removed.
//
// Only a create changes a record, and it holds the stripe of its key meanwhile. So
// forgetKeys holds the stripes from its own look at the records to the commit. A
// create that comes later waits for the commit and finds no record.
func (d *DB) forgetKeys(epoch uint64, records []keyRecord) (removed int, err error) {
	stripes := d.freeKeys()
	defer stripes.Unlock()
	b := d.Batch()
	defer b.Close()
	for _, r := range records {
		staged, err := d.stageForget(b, stripes, r)
		if err != nil {
			return 0, err
		}
		if staged {
			removed++
		}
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

// stageForget adds the removal of a record to b, and reports false when the record
// stays. It does if it names another task by now, because the key is in use again. It
// also does, until the next round, if somebody has the stripe: the create that has it
// may well be about to write the record.
func (d *DB) stageForget(b *pebbledb.Batch, stripes *freeStripes, r keyRecord) (bool, error) {
	if !stripes.take(string(r.key)) {
		return false, nil
	}
	id, err := d.Get(r.key)
	if errors.Is(err, ErrNotFound) || err == nil && !bytes.Equal(id, r.id) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, b.Delete(r.key, nil)
}

// sleep waits for d, or until ctx ends.
func sleep(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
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
