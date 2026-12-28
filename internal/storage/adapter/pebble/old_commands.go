package pebble

import (
	"bytes"
	"maps"
	"slices"
	"sync"
	"time"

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

// findOldCommands walks the index for the names of old commands.
func (d *DB) findOldCommands() ([]domain.Command, error) {
	names := map[domain.Command]struct{}{}
	err := d.eachQueue(func(entry queuekey.Entry) error {
		if bytes.IndexByte(entry.Command, '/') >= 0 {
			names[domain.Command(entry.Command)] = struct{}{}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return slices.Sorted(maps.Keys(names)), nil
}
