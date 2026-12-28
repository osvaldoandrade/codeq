package datadir

import (
	"bytes"
	"errors"
	"fmt"

	pebbledb "github.com/cockroachdb/pebble"
)

// joiningKey marks, in the first store, the directory of a node that has begun empty
// and does not hold the state of its cluster yet. It waits to be added, is being added,
// or still asks the others whether it has to be.
var joiningKey = []byte("local/joining")

// joiningFormatVersion is the format of the first store while it has that mark. The
// mark is all that is different, and a release that does not know it would let the
// node take part at once: without what it has confirmed before, or with a part of the
// state. An unknown format is what every release since v0.7.0 refuses. The first release
// that knows this mark is also the first that knows a restored store.
const joiningFormatVersion = RestoredFormatVersion

// Joining reports whether a node still has to get the state of the cluster it joins, or
// has to find out whether it joins one. first is the first of its stores. While they hold
// nothing (empty), join decides, and it is remembered: what the node gets later does not
// show whether it is all. A node that held something before joins nothing.
func Joining(first *pebbledb.DB, empty, join bool) (bool, error) {
	was, err := has(first, joiningKey)
	if err != nil || !empty || was == join {
		return was, err
	}
	return join, mark(first, join)
}

// mark writes that a node joins a cluster, or that it does not any more.
func mark(first *pebbledb.DB, joining bool) error {
	m, found, err := ReadMarker(first)
	if err != nil {
		return err
	}
	b := first.NewBatch()
	defer func() { _ = b.Close() }()
	set := func(key, value []byte) error { return b.Set(key, value, nil) }
	m = m.from(m.Restored)
	if joining {
		m.FormatVersion, err = joiningFormatVersion, set(joiningKey, []byte("true"))
	} else {
		err = b.Delete(joiningKey, nil)
	}
	if err == nil && found {
		err = m.write(set)
	}
	if err == nil {
		err = b.Commit(pebbledb.Sync)
	}
	if err != nil {
		return fmt.Errorf("mark the data directory of a node that joins: %w", err)
	}
	return nil
}

// HoldsTasks reports whether a store holds more than what belongs to the node, and
// to Raft on it. Without anything of a Raft group that is what the node has stored on
// its own.
func HoldsTasks(db *pebbledb.DB) (bool, error) {
	it, err := db.NewIter(nil)
	if err != nil {
		return false, fmt.Errorf("look for tasks in a store: %w", err)
	}
	found := it.First()
	for _, others := range []struct{ start, end []byte }{{localStart, localEnd}, {raftStart, raftEnd}} {
		if found && bytes.HasPrefix(it.Key(), others.start) {
			found = it.SeekGE(others.end)
		}
	}
	if err := it.Close(); err != nil {
		return false, fmt.Errorf("look for tasks in a store: %w", err)
	}
	return found, nil
}

// raftStart and raftEnd enclose what Raft keeps in a store (internal/raft).
var raftStart, raftEnd = []byte("raft/"), []byte("raft0")

// Joined ends what Joining reports: the stores, of which it gets the first, hold
// the state of the cluster, or the node has turned out to be new.
func Joined(first *pebbledb.DB) error {
	_, err := Joining(first, true, false)
	return err
}

// Sync puts on disk what was written to a store. The mark in the first store
// speaks for the others too, so they are synced before it goes.
func Sync(db *pebbledb.DB) error {
	if err := db.LogData(nil, pebbledb.Sync); err != nil {
		return fmt.Errorf("sync the store of a node that has joined: %w", err)
	}
	return nil
}

func has(db *pebbledb.DB, key []byte) (bool, error) {
	_, closer, err := db.Get(key)
	if errors.Is(err, pebbledb.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %s: %w", key, err)
	}
	return true, closer.Close()
}
