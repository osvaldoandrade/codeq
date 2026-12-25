package pebble

import (
	"context"
	"encoding/binary"
	"errors"
	"time"

	pebbledb "github.com/cockroachdb/pebble"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// entryNote is what the index entry of a task with a concurrency key says as its
// value. The dispatch index needs no more than the entries to find the lines and
// the holds of an earlier leader again (key_lines.go). A dead letter has no
// place in its line and so no note, and the entry of a task without a key has no
// value at all.
type entryNote struct {
	// key is the concurrencyKey of the task.
	key string
	// limit is the concurrencyLimit the task was created with, in a ready entry,
	// and 0 when it has none. What the policy says is not noted: it may change
	// while the task waits.
	limit int
	// seq is the sequence of the task, in the entry of a task in progress and of
	// a delayed one. The key of a ready entry has it already. On an ordered queue
	// the task comes back with it.
	seq uint64
	// held says that the delayed task holds its key until it is due.
	held bool
}

const (
	// noteVersion starts a note. A reader takes a note that starts with anything
	// else for none.
	noteVersion = 1
	noteHeld    = 1 << 0
)

// encode returns the value of an entry with this note.
func (n entryNote) encode() []byte {
	if n.key == "" {
		return nil
	}
	flags := byte(0)
	if n.held {
		flags |= noteHeld
	}
	v := make([]byte, 0, 2+2*binary.MaxVarintLen64+len(n.key))
	v = append(v, noteVersion, flags)
	v = binary.AppendUvarint(v, uint64(max(n.limit, 0))) // #nosec G115 -- not negative.
	v = binary.AppendUvarint(v, n.seq)
	return append(v, n.key...)
}

// readNote reads the value of an entry. It returns the empty note for an entry
// without one.
func readNote(value []byte) entryNote {
	if len(value) < 2 || value[0] != noteVersion {
		return entryNote{}
	}
	n := entryNote{held: value[1]&noteHeld != 0}
	rest := value[2:]
	limit, read := binary.Uvarint(rest)
	if read <= 0 || limit > domain.MaxConcurrencyLimit {
		return entryNote{}
	}
	n.limit, rest = int(limit), rest[read:]
	if n.seq, read = binary.Uvarint(rest); read <= 0 {
		return entryNote{}
	}
	n.key = string(rest[read:])
	if n.key == "" {
		return entryNote{}
	}
	return n
}

// ---------- the entries of a task that waits or runs ----------

// setReady adds to b the entry of the ready task t with the sequence seq. Every
// way into the ready tasks of a queue leads through here, so that no entry of a
// task with a concurrency key is without its note.
func setReady(b *pebbledb.Batch, t *domain.Task, seq uint64) error {
	note := entryNote{key: t.ConcurrencyKey, limit: t.ConcurrencyLimit}
	return b.Set(KeyPending(t.Command, t.TenantID, coretask.NormalizePriority(t.Priority), seq, t.ID), note.encode(), nil)
}

// setDelayed adds to b the entry of a task that is delayed until visibleAt. seq
// and held are for a task with a concurrency key: the sequence it takes on an
// ordered queue once it is due, and whether it holds its key until then.
func setDelayed(b *pebbledb.Batch, t *domain.Task, visibleAt time.Time, seq uint64, held bool) error {
	note := entryNote{key: t.ConcurrencyKey, seq: seq, held: held}
	return b.Set(KeyDelayed(t.Command, t.TenantID, unixSeconds(visibleAt), t.ID), note.encode(), nil)
}

// setInProgress adds to b the entry of a task that a claim takes from the ready
// entry with the sequence seq.
func setInProgress(b *pebbledb.Batch, t *domain.Task, seq uint64) error {
	return b.Set(KeyInprog(t.Command, t.TenantID, t.ID), entryNote{key: t.ConcurrencyKey, seq: seq}.encode(), nil)
}

// comeback says how a task in progress gets in line again when its delivery ends
// without a result.
type comeback struct {
	// seq is the sequence the task had, and 0 for one without a concurrency key.
	seq uint64
	// inOrder says that the queue is ordered. The task keeps its sequence, and
	// its key while it is delayed.
	inOrder bool
}

// comebackOf returns the comeback of t, which is in progress. The policy of the
// queue decides as it is now, and not as it was when t was claimed.
func (d *DB) comebackOf(t *domain.Task) (comeback, error) {
	if t.ConcurrencyKey == "" {
		return comeback{}, nil
	}
	entry, err := d.Get(KeyInprog(t.Command, t.TenantID, t.ID))
	if err != nil && !errors.Is(err, ErrNotFound) {
		return comeback{}, err
	}
	lim, err := d.limitsOf(context.Background(), t.Command, t.TenantID)
	if err != nil {
		return comeback{}, err
	}
	seq := readNote(entry).seq
	return comeback{seq: seq, inOrder: lim.keys.ordered && seq != 0}, nil
}

// endDelivery drops the lease of t, which is delayed now. On an ordered queue the
// task keeps its key.
func (d *DB) endDelivery(t *domain.Task, back comeback) {
	if back.inOrder {
		d.Leases.hold(t.ID, keyOf(t))
	} else {
		d.Leases.Delete(t.ID)
	}
}
