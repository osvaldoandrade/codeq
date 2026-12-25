package pebble

import (
	"bytes"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/storage/queuekey"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// entryOf reads a key of the queue index back to what it was written for, and
// reports false for any other key. The entry points into key.
func (d *DB) entryOf(key []byte) (queuekey.Entry, bool) { return queuekey.Read(key, d.Get) }

// eachEntry calls visit with every entry of the queue index in state. The
// entry is valid until visit returns.
func (d *DB) eachEntry(state domain.QueueState, visit func(entry queuekey.Entry)) error {
	lower := []byte(pQueue)
	it, err := d.Iter(lower, prefixUpper(lower))
	if err != nil {
		return err
	}
	defer it.Close()
	var entry queuekey.Entry
	for valid := it.First(); valid; valid = past(it, entry) {
		var ok bool
		if entry, ok = d.entryOf(it.Key()); ok && entry.State == state {
			visit(entry)
		}
	}
	return it.Error()
}

// past moves it from entry to the next one, and from a finished task to what
// comes behind all finished tasks of its queue. The index has a key for every
// task that finished and is still kept, which can be millions, and whoever goes
// through all queues for work must not walk over them.
func past(it *pebbledb.Iterator, entry queuekey.Entry) bool {
	if entry.State == queuekey.Finished {
		return it.SeekGE(entry.Behind())
	}
	return it.Next()
}

// queueEntries are the entries of one queue in one state. They share a
// prefix, and entries of another queue may lie below it too: "a/b/dlq/" starts
// the dead letters of command a and tenant b, and also every key of an old
// command "a/b/dlq/c". So whoever walks the prefix reads each key with find.
type queueEntries struct {
	db       *DB
	command  string // as the keys spell it
	tenantID string
	state    domain.QueueState
}

// entriesOf takes the command and the tenant as a client or as a key spells
// them.
func (d *DB) entriesOf(cmd domain.Command, tenantID string, state domain.QueueState) queueEntries {
	if tenantID == emptyTenant {
		tenantID = ""
	}
	return queueEntries{db: d, command: cmdSeg(cmd), tenantID: tenantID, state: state}
}

// find returns the entry at key, and false when key is no entry of q.
func (q queueEntries) find(key []byte) (queuekey.Entry, bool) {
	entry, ok := q.db.entryOf(key)
	return entry, ok && entry.State == q.state && string(entry.Command) == q.command && string(entry.Tenant) == q.tenantID
}

// bounds returns the range of keys the entries of q lie in.
func (q queueEntries) bounds() (lower, upper []byte) {
	cmd := domain.Command(q.command)
	switch q.state {
	case domain.QueueStateReady:
		return PrefixPendingAllPrios(cmd, q.tenantID)
	case domain.QueueStateDelayed:
		return PrefixDelayed(cmd, q.tenantID)
	case domain.QueueStateInProgress:
		return PrefixInprog(cmd, q.tenantID)
	case domain.QueueStateDLQ:
		return PrefixDLQ(cmd, q.tenantID)
	case queuekey.Finished:
		return PrefixDone(cmd, q.tenantID)
	default:
		return nil, nil
	}
}

// each calls visit with every entry of q in [lower, upper), in key order, until
// visit returns false. The entry is valid until then.
func (q queueEntries) each(lower, upper []byte, visit func(entry queuekey.Entry) bool) error {
	it, err := q.db.Iter(lower, upper)
	if err != nil {
		return err
	}
	defer it.Close()
	for valid := it.First(); valid; valid = it.Next() {
		if entry, ok := q.find(it.Key()); ok && !visit(entry) {
			break
		}
	}
	return it.Error()
}

// keysAfter returns up to want keys of entries of q in span that sort after the
// key after, from the start of span when it is nil.
func (q queueEntries) keysAfter(span keyRange, after []byte, want int) ([][]byte, error) {
	lower := span.lower
	if after != nil {
		lower = append(bytes.Clone(after), 0) // the smallest key past after
	}
	it, err := q.db.Iter(lower, span.upper)
	if err != nil {
		return nil, err
	}
	defer it.Close()
	keys := make([][]byte, 0, want)
	for valid := it.First(); valid && len(keys) < want; valid = it.Next() {
		if _, ok := q.find(it.Key()); ok {
			keys = append(keys, bytes.Clone(it.Key()))
		}
	}
	return keys, it.Error()
}

// count returns how many entries q has.
func (q queueEntries) count() (int64, error) {
	var n int64
	lower, upper := q.bounds()
	err := q.each(lower, upper, func(queuekey.Entry) bool { n++; return true })
	return n, err
}

// exist reports whether q has an entry.
func (q queueEntries) exist() (bool, error) { return q.existBetween(q.bounds()) }

func (q queueEntries) existBetween(lower, upper []byte) (bool, error) {
	found := false
	err := q.each(lower, upper, func(queuekey.Entry) bool { found = true; return false })
	return found, err
}
