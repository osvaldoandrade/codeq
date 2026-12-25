package storeopen

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/cockroachdb/pebble/vfs/errorfs"
)

const testDir = "store"

func mustOpen(t *testing.T, fs vfs.FS) *Store {
	t.Helper()
	s, err := Open(testDir, &pebble.Options{FS: fs})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return s
}

func mustClose(t *testing.T, s *Store) {
	t.Helper()
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// foreignOpen opens the store as a build does that knows nothing of marks,
// runs fn on it and closes it.
func foreignOpen(t *testing.T, fs vfs.FS, fn func(db *pebble.DB)) {
	t.Helper()
	db, err := pebble.Open(testDir, &pebble.Options{FS: fs})
	if err != nil {
		t.Fatalf("foreign open: %v", err)
	}
	fn(db)
	if err := db.Close(); err != nil {
		t.Fatalf("foreign close: %v", err)
	}
}

func TestMarksNameTheOpenBefore(t *testing.T) {
	fs := vfs.NewMem()
	first := mustOpen(t, fs)
	if m := first.Marks(); m.Previous != 0 || m.Current == 0 {
		t.Fatalf("marks of a new store: %+v", m)
	}
	mustClose(t, first)

	second := mustOpen(t, fs)
	if m := second.Marks(); m.Previous != first.Marks().Current || m.Current <= m.Previous {
		t.Fatalf("marks after reopening: %+v, the first open was %+v", m, first.Marks())
	}
	mustClose(t, second)

	foreignOpen(t, fs, func(*pebble.DB) {})
	third := mustOpen(t, fs)
	defer mustClose(t, third)
	if m := third.Marks(); m.Previous <= second.Marks().Current {
		t.Fatalf("a foreign open left no mark: %+v after %+v", m, second.Marks())
	}
}

// Files take numbers all the time: a flush or a compaction between two opens
// must not look like an open.
func TestMarksIgnoreWhatAnOpenStoreWrites(t *testing.T) {
	fs := vfs.NewMem()
	first := mustOpen(t, fs)
	for i := range 20 {
		if err := first.DB().Set(fmt.Appendf(nil, "k%d", i), make([]byte, 1<<10), pebble.Sync); err != nil {
			t.Fatal(err)
		}
		if err := first.DB().Flush(); err != nil {
			t.Fatal(err)
		}
	}
	if err := first.DB().Compact([]byte("a"), []byte("z"), false); err != nil {
		t.Fatal(err)
	}
	mustClose(t, first)
	second := mustOpen(t, fs)
	defer mustClose(t, second)
	if m := second.Marks(); m.Previous != first.Marks().Current {
		t.Fatalf("marks after reopening: %+v, the first open was %+v", m, first.Marks())
	}
}

func TestOpenHoldsTheDirectoryUntilClose(t *testing.T) {
	dir := t.TempDir() + "/new/" + testDir // created on the way
	first, err := Open(dir, &pebble.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if other, err := Open(dir, &pebble.Options{}); err == nil {
		_ = other.Close()
		t.Fatal("a store was opened twice")
	}
	if db, err := pebble.Open(dir, &pebble.Options{}); err == nil {
		_ = db.Close()
		t.Fatal("a store was opened behind the holder of its directory")
	}
	mustClose(t, first)
	second, err := Open(dir, &pebble.Options{})
	if err != nil {
		t.Fatalf("open after close: %v", err)
	}
	mustClose(t, second)
}

// noOptions fails to put an OPTIONS file into place while fail is set, as a
// full disk would.
type noOptions struct {
	vfs.FS
	fail bool
}

func (f *noOptions) Rename(oldName, newName string) error {
	if f.fail && strings.Contains(newName, "OPTIONS-") {
		return errors.New("no space left")
	}
	return f.FS.Rename(oldName, newName)
}

// A failed open lets go of the directory, and the caller's options are left
// alone so they can be used again.
func TestFailedOpenReleasesTheDirectory(t *testing.T) {
	fs := &noOptions{FS: vfs.NewMem()}
	first := mustOpen(t, fs)
	mustClose(t, first)
	opts := &pebble.Options{FS: fs}
	fs.fail = true
	if s, err := Open(testDir, opts); err == nil {
		_ = s.Close()
		t.Fatal("open succeeded without its OPTIONS file")
	}
	if opts.Lock != nil {
		t.Fatal("Open changed the caller's options")
	}
	fs.fail = false
	second := mustOpen(t, fs)
	defer mustClose(t, second)
	if m := second.Marks(); m.Previous != first.Marks().Current {
		t.Fatalf("marks after a failed open: %+v; it wrote nothing, so the open before is %+v", m, first.Marks())
	}
}

// A directory whose opens cannot be told apart reports no marks, so nobody
// trusts a note by comparing them.
func TestMarksAreUnknownWhenOpensLookAlike(t *testing.T) {
	fs := vfs.NewMem()
	mustClose(t, mustOpen(t, fs))
	names, err := newestOptions(&hideOptions{FS: fs}, testDir)
	if err != nil || names != 0 {
		t.Fatalf("newest OPTIONS of a directory without one: %d, %v", names, err)
	}
	s := mustOpen(t, &hideOptions{FS: fs})
	defer mustClose(t, s)
	if m := s.Marks(); m != (Marks{}) {
		t.Fatalf("marks = %+v, want none", m)
	}
}

// hideOptions lists a directory without its OPTIONS files, like a Pebble
// that does not write them.
type hideOptions struct{ vfs.FS }

func (h *hideOptions) List(dir string) ([]string, error) {
	names, err := h.FS.List(dir)
	kept := names[:0]
	for _, name := range names {
		if !strings.HasPrefix(name, "OPTIONS-") {
			kept = append(kept, name)
		}
	}
	return kept, err
}

// syncData makes every data sync a Sync, the operation errorfs reports.
type (
	syncData     struct{ vfs.FS }
	syncDataFile struct{ vfs.File }
)

func (f syncDataFile) SyncData() error { return f.Sync() }

func (f syncData) Create(name string) (vfs.File, error) {
	file, err := f.FS.Create(name)
	if err != nil {
		return nil, err
	}
	return syncDataFile{file}, nil
}

func (f syncData) ReuseForWrite(oldName, newName string) (vfs.File, error) {
	file, err := f.FS.ReuseForWrite(oldName, newName)
	if err != nil {
		return nil, err
	}
	return syncDataFile{file}, nil
}

// makeDurableDir creates the store directory so that a crash keeps it.
func makeDurableDir(t *testing.T, fs vfs.FS) {
	t.Helper()
	err := fs.MkdirAll(testDir, 0o700)
	if err == nil {
		var root vfs.File
		if root, err = fs.OpenDir(""); err == nil {
			err = errors.Join(root.Sync(), root.Close())
		}
	}
	if err != nil {
		t.Fatal(err)
	}
}

// The claim Marks rests on, checked at every point where the machine can stop:
// a foreign open writes the store, and the disk keeps nothing it has not
// synced after its nth sync. If any write of that open survives, its mark
// does too.
func TestNoCrashKeepsAForeignWriteAndLosesItsMark(t *testing.T) {
	lost, kept := 0, 0
	for n := 0; ; n++ {
		disk := vfs.NewStrictMem()
		makeDurableDir(t, disk)
		var mu sync.Mutex // Pebble also syncs from its own goroutines
		var counting bool
		syncs := 0
		count := func(on bool) {
			mu.Lock()
			defer mu.Unlock()
			counting = on
		}
		fs := syncData{errorfs.Wrap(disk, errorfs.InjectorFunc(func(op errorfs.Op, _ string) error {
			mu.Lock()
			defer mu.Unlock()
			if counting && op == errorfs.OpFileSync {
				if syncs == n {
					disk.SetIgnoreSyncs(true)
				}
				syncs++
			}
			return nil
		}))}
		mine := mustOpen(t, fs)
		if err := mine.DB().Set([]byte("k"), []byte("mine"), pebble.Sync); err != nil {
			t.Fatal(err)
		}
		mustClose(t, mine)

		count(true)
		foreignOpen(t, fs, func(db *pebble.DB) {
			for range 3 {
				if err := db.Set([]byte("k"), []byte("foreign"), pebble.Sync); err != nil {
					t.Fatal(err)
				}
			}
		})
		count(false)
		stopped := syncs > n
		disk.ResetToSyncedState()
		disk.SetIgnoreSyncs(false)

		again := mustOpen(t, fs)
		value, closer, err := again.DB().Get([]byte("k"))
		if err != nil {
			t.Fatalf("crash after sync %d: %v", n, err)
		}
		foreign := string(value) == "foreign"
		_ = closer.Close()
		unnoticed := again.Marks().Previous == mine.Marks().Current
		mustClose(t, again)
		if foreign && unnoticed {
			t.Fatalf("crash after sync %d: the store holds a foreign write and the marks say nobody opened it", n)
		}
		if unnoticed {
			lost++
		} else {
			kept++
		}
		if !stopped {
			break // the foreign open ran to its end
		}
	}
	t.Logf("crashes that lost the mark and every write: %d; that kept the mark: %d", lost, kept)
	if lost == 0 || kept == 0 {
		t.Fatal("the test must see crashes on both sides of the mark")
	}
}
