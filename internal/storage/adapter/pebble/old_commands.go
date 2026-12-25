package pebble

import (
	"bytes"
	"maps"
	"slices"
	"sync"
	"time"

	coretask "github.com/osvaldoandrade/codeq/internal/core/task"
	"github.com/osvaldoandrade/codeq/internal/storage/queuekey"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// oldCommandsFor is how long a list of old commands is used.
const oldCommandsFor = time.Minute

// oldCommandList holds the commands in the queue index whose name has a slash.
// Only a command stored before v0.6.0 can have one. Whoever lists the queues of
// a tenant has to know these names: every other queue of the tenant is found
// by a seek to "<first segment>/<tenant>/".
//
// Finding them takes a look at every queue of every tenant. No new ones come
// up, except when a schedule stored under such a name creates tasks again, so
// a list is good for a while.
type oldCommandList struct {
	mu    sync.Mutex
	asOf  time.Time
	names []domain.Command
}

// oldCommands returns the commands with a slash that had an entry in the
// index less than oldCommandsFor ago. The caller must not change the list.
func (d *DB) oldCommands() ([]domain.Command, error) {
	d.old.mu.Lock()
	defer d.old.mu.Unlock()
	if !d.old.asOf.IsZero() && time.Since(d.old.asOf) < oldCommandsFor {
		return d.old.names, nil
	}
	now := time.Now()
	names, err := d.findOldCommands()
	if err != nil {
		return nil, err
	}
	d.old.asOf, d.old.names = now, names
	return names, nil
}

// findOldCommands walks the index for the names of old commands. It jumps over
// the ready and the delayed tasks of a queue, and reads the leased tasks and
// the dead letters one by one.
func (d *DB) findOldCommands() ([]domain.Command, error) {
	lower := []byte(pQueue)
	it, err := d.Iter(lower, prefixUpper(lower))
	if err != nil {
		return nil, err
	}
	defer it.Close()
	names := map[domain.Command]struct{}{}
	for valid := it.First(); valid; {
		entry, ok := d.entryOf(it.Key())
		if ok && bytes.IndexByte(entry.Command, '/') >= 0 {
			names[domain.Command(entry.Command)] = struct{}{}
		}
		// A score that is no time can lie behind the target of the jump, and
		// the walk must not go back.
		if next := d.behindOrdered(entry); bytes.Compare(next, it.Key()) > 0 {
			valid = it.SeekGE(next)
		} else {
			valid = it.Next()
		}
	}
	if err := it.Error(); err != nil {
		return nil, err
	}
	return slices.Sorted(maps.Keys(names)), nil
}

// behindOrdered returns a key behind the ready or the delayed tasks of the
// queue that entry is in, and before the names of old commands that lie below
// the same prefix. A priority and a score start with a byte below ten, and
// only a name with a control character there does too. For a leased task and a
// dead letter it returns nil: their IDs sort among such names.
func (d *DB) behindOrdered(entry queuekey.Entry) []byte {
	if entry.State != domain.QueueStateReady && entry.State != domain.QueueStateDelayed {
		return nil
	}
	prefix, _ := d.entriesOf(domain.Command(entry.Command), string(entry.Tenant), entry.State).bounds()
	return append(prefix, coretask.MaxPriority+1)
}
