package datadir

import (
	"encoding/json"
	"errors"
	"fmt"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
)

var (
	// recoveryKey holds, in the first store, what the node was told to do with its
	// groups when it starts the next time.
	recoveryKey = []byte("local/recovery")
	// historyKey holds, in the same one, what the cluster had been through when the
	// data was written.
	historyKey = []byte("local/history")
)

// Recovery returns the recovery that waits for the next start. The zero value is
// none.
func Recovery(first *pebbledb.DB) (r membership.Recovery, err error) {
	if err := read(first, recoveryKey, &r); err != nil {
		return membership.Recovery{}, fmt.Errorf("read the planned recovery: %w", err)
	}
	return r, nil
}

// History returns the history of the cluster that the data is from. The zero value
// is that of a cluster that has lost nobody for good.
func History(first *pebbledb.DB) (h membership.History, err error) {
	if err := read(first, historyKey, &h); err != nil {
		return membership.History{}, fmt.Errorf("read the history of the cluster: %w", err)
	}
	return h, nil
}

// read decodes what a key holds. It leaves value alone when there is no such key.
func read(db *pebbledb.DB, key []byte, value any) error {
	encoded, closer, err := db.Get(key)
	if errors.Is(err, pebbledb.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = closer.Close() }()
	return json.Unmarshal(encoded, value)
}

// PlanRecovery replaces what Recovery returns. The operator restarts the node on
// the answer, so it is on disk before that.
func PlanRecovery(first *pebbledb.DB, r membership.Recovery) error {
	if err := keep(first, recoveryKey, r); err != nil {
		return fmt.Errorf("remember the planned recovery: %w", err)
	}
	return nil
}

// BeginRecovery makes the data part of the next history, and the recovery is not to
// come any more. The groups follow one by one. Whenever the node starts before all
// of them have, the phase of the history says so, and there is no way back.
func BeginRecovery(first *pebbledb.DB, next membership.History) error {
	b := first.NewBatch()
	defer func() { _ = b.Close() }()
	if err := errors.Join(keep(b, historyKey, next), b.Delete(recoveryKey, nil), b.Commit(pebbledb.Sync)); err != nil {
		return fmt.Errorf("begin the recovery: %w", err)
	}
	return nil
}

// DropRecovery forgets the recovery, once it is void.
func DropRecovery(first *pebbledb.DB) error {
	if err := first.Delete(recoveryKey, pebbledb.Sync); err != nil {
		return fmt.Errorf("forget the planned recovery: %w", err)
	}
	return nil
}

// KeepHistory replaces what History returns.
func KeepHistory(first *pebbledb.DB, h membership.History) error {
	if err := keep(first, historyKey, h); err != nil {
		return fmt.Errorf("keep the history of the cluster: %w", err)
	}
	return nil
}

// keep is the opposite of read. What it writes to a store is on disk afterwards.
func keep(w pebbledb.Writer, key []byte, value any) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return w.Set(key, encoded, pebbledb.Sync)
}
