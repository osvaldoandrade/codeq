package pebble

import (
	"bytes"
	"context"
	"slices"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/storage/queuekey"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// entryOf reads a key of the queue index back to what it was written for, and
// reports false for any other key. The entry points into key.
func (d *DB) entryOf(key []byte) (queuekey.Entry, bool) { return queuekey.Read(key, d.Get) }

// eachEntry calls visit with every entry of the queue index in one of states, and
// with its value. Both are valid until visit returns.
func (d *DB) eachEntry(visit func(entry queuekey.Entry, value []byte), states ...domain.QueueState) error {
	lower := []byte(pQueue)
	it, err := d.Iter(lower, prefixUpper(lower))
	if err != nil {
		return err
	}
	defer it.Close()
	var entry queuekey.Entry
	for valid := it.First(); valid; valid = past(it, entry) {
		var ok bool
		if entry, ok = d.entryOf(it.Key()); ok && slices.Contains(states, entry.State) {
			visit(entry, it.Value())
		}
	}
	return it.Error()
}

// eachPlainCommand calls visit with the entries of a tenant whose command has no
// slash, command by command. When visit returns false it goes on with the next
// command.
func (d *DB) eachPlainCommand(ctx context.Context, tenantID string, visit func(entry queuekey.Entry) bool) error {
	lower := []byte(pQueue)
	it, err := d.Iter(lower, prefixUpper(lower))
	if err != nil {
		return err
	}
	defer it.Close()

	tenant := tenantSeg(tenantID) + "/"
	for valid := it.First(); valid; {
		if err := ctx.Err(); err != nil {
			return err
		}
		first, ok := firstSegment(it.Key())
		if !ok {
			valid = it.Next()
			continue
		}
		prefix := append(append([]byte(nil), first...), tenant...)
		var entry queuekey.Entry
		for valid = it.SeekGE(prefix); valid && bytes.HasPrefix(it.Key(), prefix); valid = past(it, entry) {
			// An old command can start with these two segments.
			if entry, ok = d.entryOf(it.Key()); ok && bytes.IndexByte(entry.Command, '/') < 0 && !visit(entry) {
				break
			}
		}
		valid = it.SeekGE(prefixUpper(first))
	}
	return it.Error()
}

// firstSegment returns the "codeq/q/<segment>/" a queue key starts with, as a
// copy the caller may keep while the iterator moves. For a command without a
// slash the segment is the command.
func firstSegment(key []byte) ([]byte, bool) {
	rest, ok := bytes.CutPrefix(key, []byte(pQueue))
	end := bytes.IndexByte(rest, '/')
	if !ok || end <= 0 {
		return nil, false
	}
	return bytes.Clone(key[:len(pQueue)+end+1]), true
}

// eachQueue calls visit with an entry, or more, of every queue in each of its states,
// until visit fails. It jumps over the ready, the delayed and the finished tasks of a
// queue, and reads the leased tasks and the dead letters one by one.
func (d *DB) eachQueue(visit func(entry queuekey.Entry) error) error {
	lower := []byte(pQueue)
	it, err := d.Iter(lower, prefixUpper(lower))
	if err != nil {
		return err
	}
	defer it.Close()
	for valid := it.First(); valid; {
		entry, ok := d.entryOf(it.Key())
		if ok {
			if err := visit(entry); err != nil {
				return err
			}
		}
		// A score that is no time can lie behind the target of the jump, and
		// the walk must not go back.
		if next := entry.Behind(); bytes.Compare(next, it.Key()) > 0 {
			valid = it.SeekGE(next)
		} else {
			valid = it.Next()
		}
	}
	return it.Error()
}

// readReady calls visit with the ready entries of a bucket and their values, in
// order, from the sequence from on. It ends before the sequence to, unless that
// is 0, after entriesPerRead entries, or before the one for which visit returns
// false. It returns the sequence of the next entry, and 0 when there is none.
func (d *DB) readReady(b bucketRef, from, to uint64, visit func(entry queuekey.Entry, value []byte) bool) (uint64, error) {
	bucket, upper := PrefixPendingPrio(b.cmd, b.tenantID, b.prio)
	if to != 0 {
		upper = append(bytes.Clone(bucket), be8(to)...)
	}
	it, err := d.Iter(append(bytes.Clone(bucket), be8(from)...), upper)
	if err != nil {
		return 0, err
	}
	defer it.Close()
	ready := d.entriesOf(b.cmd, b.tenantID, domain.QueueStateReady)
	last, read := uint64(0), 0
	for valid := it.First(); valid; valid = it.Next() {
		// Some keys here can belong to an old command with a slash. They count,
		// and what they have in the place of the sequence is as good to go on
		// from.
		seq := beUint64(it.Key()[len(bucket):])
		if read >= entriesPerRead && seq != last {
			return seq, nil
		}
		last, read = seq, read+1
		if entry, ok := ready.find(it.Key()); ok && !visit(entry, it.Value()) {
			return seq, nil
		}
	}
	return 0, it.Error()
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

// queueStates are the states of a queued task.
var queueStates = [...]domain.QueueState{domain.QueueStateReady, domain.QueueStateDelayed, domain.QueueStateInProgress, domain.QueueStateDLQ}

// eachQueued calls visit with every entry of a queue, whatever its state is. The
// entry is valid until visit returns. All of them are read at one moment: a task
// that goes from one state to another meanwhile is met exactly once.
func (d *DB) eachQueued(cmd domain.Command, tenantID string, visit func(entry queuekey.Entry)) error {
	it, err := d.Iter(nil, nil)
	if err != nil {
		return err
	}
	defer it.Close()
	return d.eachQueuedBy(it, cmd, tenantID, visit)
}

// eachQueuedBy does the same with an iterator of the caller, which can go from one
// queue to the next and sees all of them as they were when it was opened.
func (d *DB) eachQueuedBy(it *pebbledb.Iterator, cmd domain.Command, tenantID string, visit func(entry queuekey.Entry)) error {
	for _, state := range queueStates {
		queue := d.entriesOf(cmd, tenantID, state)
		it.SetBounds(queue.bounds()) // it still sees the store as it was at first
		for valid := it.First(); valid; valid = it.Next() {
			if entry, ok := queue.find(it.Key()); ok {
				visit(entry)
			}
		}
		if err := it.Error(); err != nil {
			return err // the next state would hide it
		}
	}
	return nil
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
