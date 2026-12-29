// Package storeopen opens a Pebble directory and names the open that came
// before.
//
// A build may keep a note in the store that is only true while every writer
// maintains it, such as the last Raft entry the state holds. An operator can
// run another build over the same directory, one that writes the state and
// knows nothing of the note, and come back. The note is then still there and
// no longer true. Comparing two opens shows it: the note carries the mark of
// the open that wrote it, and holds only if that is the open right before
// this one.
package storeopen

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/bloom"
	"github.com/cockroachdb/pebble/vfs"
)

// Marks name two consecutive read-write opens of one directory, each by the
// number of the OPTIONS file Pebble wrote in it. Zero means unknown: there
// was no earlier open, or the opens cannot be told apart.
//
// Previous names the last open in which anybody can have written the store:
//
//   - pebble.Open writes its OPTIONS file before it returns, so before its
//     caller writes anything. The file is synced, renamed into place and the
//     directory is synced, all before the first write of that open reaches
//     the log: no crash keeps a write and loses the mark. An open that dies
//     earlier has changed no content; it only replayed the write-ahead log.
//   - The number is above that of every file in the directory, and the newest
//     OPTIONS file is removed only by a later open that has written its own.
//     So the numbers grow with every open and none returns.
//   - The directory lock is taken before Previous is read and held until the
//     store is closed: no open fits between Previous and Current.
//
// This is behavior of Pebble v1.1.5, the version of every codeQ release that
// stores in Pebble. Should a later Pebble stop writing the file, Current would
// not grow, and Open reports both marks as unknown.
type Marks struct {
	Previous uint64
	Current  uint64
}

// Store is a Pebble store opened by Open.
type Store struct {
	db    *pebble.DB
	marks Marks
	lock  *pebble.Lock
}

// Open opens or creates the store in dir. The caller closes it with Close,
// never by closing the Pebble store itself, and leaves the levels to Open: they
// are the same in every store.
func Open(dir string, opts *pebble.Options) (*Store, error) {
	options := opts.Clone()
	options.Levels = levels()
	fs := options.FS
	if fs == nil {
		fs = vfs.Default
	}
	if err := fs.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create store directory: %w", err)
	}
	lock, err := pebble.LockDirectory(dir, fs)
	if err != nil {
		return nil, fmt.Errorf("lock store directory: %w", err)
	}
	options.Lock = lock
	s := &Store{lock: lock}
	if err := s.open(dir, fs, options); err != nil {
		_ = lock.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) open(dir string, fs vfs.FS, options *pebble.Options) error {
	previous, err := newestOptions(fs, dir)
	if err != nil {
		return err
	}
	if s.db, err = pebble.Open(dir, options); err != nil {
		return err
	}
	current, err := newestOptions(fs, dir)
	if err != nil {
		_ = s.db.Close()
		return err
	}
	if current > previous {
		s.marks = Marks{Previous: previous, Current: current}
	}
	return nil
}

// filterBits is how many bits a bloom filter has for a key. With ten it is wrong
// about one key in a hundred.
const filterBits = 10

// levels returns the options of the levels: what Pebble takes by itself, and bloom
// filters.
//
// To look up a key, Pebble goes from level to level until it finds it, and reads a
// block in each table that can have it. A filter says of nearly every other table
// that it does not have the key. The last level gets no filters. It holds most of
// the keys, so they would take the most room there, and Pebble does not use them
// when it looks up a key (IterOptions.UseL6Filters).
func levels() []pebble.LevelOptions {
	levels := make([]pebble.LevelOptions, len(pebble.Metrics{}.Levels))
	for i := range levels {
		// Pebble doubles the size from level to level only while it has no list.
		levels[i].TargetFileSize = 2 << 20 << i
		if i < len(levels)-1 {
			levels[i].FilterPolicy = bloom.FilterPolicy(filterBits)
		}
	}
	return levels
}

// Last returns the mark of the last read-write open of the store in dir, or
// zero when there was none, without opening it. A read-only open leaves no
// mark.
func Last(dir string) (uint64, error) { return newestOptions(vfs.Default, dir) }

// newestOptions returns the highest number of an OPTIONS file in dir, or zero
// when there is none.
func newestOptions(fs vfs.FS, dir string) (uint64, error) {
	names, err := fs.List(dir)
	if err != nil {
		return 0, fmt.Errorf("list store directory: %w", err)
	}
	newest := uint64(0)
	for _, name := range names {
		number, isOptions := strings.CutPrefix(name, "OPTIONS-")
		if !isOptions {
			continue
		}
		if n, err := strconv.ParseUint(number, 10, 64); err == nil {
			newest = max(newest, n)
		}
	}
	return newest, nil
}

// DB is the open Pebble store.
func (s *Store) DB() *pebble.DB { return s.db }

// Marks names this open and the one before it.
func (s *Store) Marks() Marks { return s.marks }

// Close closes the store and then releases the directory.
func (s *Store) Close() error {
	err := s.db.Close()
	if lockErr := s.lock.Close(); err == nil {
		err = lockErr
	}
	return err
}
