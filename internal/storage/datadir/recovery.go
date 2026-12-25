package datadir

import (
	"encoding/json"
	"errors"
	"fmt"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
)

// recoveryKey holds, in the first store, what the node does with its groups when
// it starts the next time.
var recoveryKey = []byte("local/recovery")

// Recovery returns the recovery that waits for the next start. The zero value is
// none.
func Recovery(first *pebbledb.DB) (membership.Recovery, error) {
	value, closer, err := first.Get(recoveryKey)
	if errors.Is(err, pebbledb.ErrNotFound) {
		return membership.Recovery{}, nil
	}
	if err != nil {
		return membership.Recovery{}, fmt.Errorf("read the planned recovery: %w", err)
	}
	defer func() { _ = closer.Close() }()
	var r membership.Recovery
	if err := json.Unmarshal(value, &r); err != nil {
		return membership.Recovery{}, fmt.Errorf("read the planned recovery: %w", err)
	}
	return r, nil
}

// PlanRecovery replaces what Recovery returns. The operator restarts the node on
// the answer, so it is on disk before that.
func PlanRecovery(first *pebbledb.DB, r membership.Recovery) error {
	value, err := json.Marshal(r)
	if err == nil {
		err = first.Set(recoveryKey, value, pebbledb.Sync)
	}
	if err != nil {
		return fmt.Errorf("remember the planned recovery: %w", err)
	}
	return nil
}

// EndRecovery forgets the recovery, once it is done or void.
func EndRecovery(first *pebbledb.DB) error {
	if err := first.Delete(recoveryKey, pebbledb.Sync); err != nil {
		return fmt.Errorf("forget the planned recovery: %w", err)
	}
	return nil
}
