package pebble

import (
	"encoding/binary"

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
