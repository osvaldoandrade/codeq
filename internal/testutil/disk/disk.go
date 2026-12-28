// Package disk is a disk for tests of what a store keeps when its process or its
// machine ends. It is in memory, it forgets what was not synced when the power fails,
// and a test can hold back what a store waits for: a sync of its log, and the tables
// that its flushes and compactions write.
package disk

import (
	"errors"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/vfs"
)

// Disk is a file system for Pebble stores.
type Disk struct {
	vfs.FS
	strict *vfs.MemFS
	// OnLogSync runs before each sync of a write-ahead log, and an error fails the
	// sync.
	OnLogSync func() error
	// OnTable runs before Pebble creates a table.
	OnTable func()
}

// New returns a disk with one directory for each store.
func New(tb testing.TB, stores ...string) *Disk {
	tb.Helper()
	strict := vfs.NewStrictMem()
	root, err := strict.OpenDir("")
	if err != nil {
		tb.Fatal(err)
	}
	for _, dir := range stores {
		err = errors.Join(err, strict.MkdirAll(dir, 0o755))
	}
	if err := errors.Join(err, root.Sync(), root.Close()); err != nil {
		tb.Fatal(err)
	}
	return &Disk{FS: strict, strict: strict}
}

// FailPower has nothing reach the disk from now on. Whoever uses it does not notice, so
// a test can close its stores.
func (d *Disk) FailPower() { d.strict.SetIgnoreSyncs(true) }

// RestorePower brings back what was on the disk when the power failed. The stores have
// to be closed.
func (d *Disk) RestorePower() {
	d.strict.ResetToSyncedState()
	d.strict.SetIgnoreSyncs(false)
}

// Create implements vfs.FS.
func (d *Disk) Create(name string) (vfs.File, error) {
	if d.OnTable != nil && strings.HasSuffix(name, ".sst") {
		d.OnTable()
	}
	f, err := d.FS.Create(name)
	return d.file(f, err, name)
}

// ReuseForWrite implements vfs.FS.
func (d *Disk) ReuseForWrite(oldName, newName string) (vfs.File, error) {
	f, err := d.FS.ReuseForWrite(oldName, newName)
	return d.file(f, err, newName)
}

func (d *Disk) file(f vfs.File, err error, name string) (vfs.File, error) {
	if err != nil || !strings.HasSuffix(name, ".log") {
		return f, err
	}
	return &logFile{f, d}, nil
}

type logFile struct {
	vfs.File
	disk *Disk
}

// SyncData implements vfs.File.
func (f *logFile) SyncData() error {
	if f.disk.OnLogSync != nil {
		if err := f.disk.OnLogSync(); err != nil {
			return err
		}
	}
	return f.File.SyncData()
}
