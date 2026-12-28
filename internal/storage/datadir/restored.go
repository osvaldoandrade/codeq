package datadir

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/storage/storeopen"
	"github.com/osvaldoandrade/codeq/internal/storage/walsync"
)

// RestoredFormatVersion is the layout of a directory whose state comes from a
// backup and has not entered a Raft log. It differs from FormatVersion in one
// thing, and that one is easy to miss: a node that forms a cluster with it has
// to put the state into the log first (internal/raft, restored.go), or the
// members it gets never hear of it. A release that does not know this has to
// refuse the directory, and an unknown format is what every release refuses.
const RestoredFormatVersion = 2

// newestFormat is the newest layout this build can read.
const newestFormat = RestoredFormatVersion

// Restored says where the state of a store comes from.
type Restored struct {
	// ClusterID is the cluster the backup was taken of.
	ClusterID string `json:"clusterId"`
	// Index and Term name the last entry of the Raft log of that cluster that is
	// in the state. Both are zero when it ran without Raft.
	Index uint64 `json:"index,omitempty"`
	Term  uint64 `json:"term,omitempty"`
}

// from returns the marker of a store whose state is from a backup, or of any
// other store when restored is nil.
func (m Marker) from(restored *Restored) Marker {
	m.FormatVersion, m.Restored = FormatVersion, restored
	if restored != nil {
		m.FormatVersion = RestoredFormatVersion
	}
	return m
}

// MarkRestored marks the store of w, which a restore has filled. m says which
// store of which cluster it is, and from says whose state it holds. marks are
// those of this open of the store.
func MarkRestored(w *walsync.Writer, marks storeopen.Marks, m Marker, from Restored) error {
	m.LastOpen = marks.Current
	return m.from(&from).write(w.Set)
}

// EndRestored adds to b, a batch of a store with a restored state, that the
// state is in a Raft log now. The store is like any other from then on.
func EndRestored(db *pebbledb.DB, b *pebbledb.Batch) error {
	m, _, err := ReadMarker(db)
	if err != nil {
		return err
	}
	return m.from(nil).write(func(key, value []byte) error { return b.Set(key, value, nil) })
}

// UnfinishedRestore is the name of the file that lies in a data directory for
// as long as a restore writes to it. It is there before anything else and goes
// last.
const UnfinishedRestore = "codeq-restore.incomplete"

// checkRestore returns an UnfinishedRestoreError when path holds a part of a
// backup only.
func checkRestore(path string) error {
	_, err := os.Lstat(filepath.Join(path, UnfinishedRestore))
	switch {
	case err == nil:
		return &UnfinishedRestoreError{Path: path}
	case errors.Is(err, fs.ErrNotExist):
		return nil
	default:
		return fmt.Errorf("read data directory: %w", err)
	}
}

// UnfinishedRestoreError reports a data directory that a restore is writing, or
// has begun to write and not finished.
type UnfinishedRestoreError struct {
	Path string
}

func (e *UnfinishedRestoreError) Error() string {
	return fmt.Sprintf("data directory %s holds a part of a backup only: a restore into it is running or was interrupted; "+
		"run the same codeq-server restore command again, it begins anew (docs/recovery.md)", e.Path)
}
