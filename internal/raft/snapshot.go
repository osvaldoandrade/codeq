package raft

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	hraft "github.com/hashicorp/raft"
)

// newSnapshotStore wraps hashicorp/raft's FileSnapshotStore for the
// SnapshotStore role. The interesting bits (capturing and restoring
// Pebble state) live in the FSM (see fsmSnapshot + fsm.Restore in
// fsm.go), and the format of a snapshot in internal/storage/statestream.
//
// retain bounds how many snapshots stay on disk; older ones are purged
// automatically after each new snapshot. Values below 1 select
// DefaultSnapshotRetain (hashicorp/raft rejects retain < 1). Snapshots
// abandoned mid-write are swept while the voter runs (see
// sweepingSnapshotStore).
func newSnapshotStore(dir string, retain int, logger *slog.Logger) (*sweepingSnapshotStore, error) {
	if retain < 1 {
		retain = DefaultSnapshotRetain
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("snapshot dir %s: %w", dir, err)
	}
	files, err := hraft.NewFileSnapshotStoreWithLogger(dir, retain, raftLogger(logger))
	if err != nil {
		return nil, err
	}
	store := newSweepingSnapshotStore(files, filepath.Join(dir, "snapshots"), logger)
	found, err := MeasureSnapshotDir(store.dir)
	if err != nil {
		return nil, err
	}
	store.latest.Store(&found.latest)
	return store, nil
}
