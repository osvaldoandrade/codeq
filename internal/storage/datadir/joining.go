package datadir

import (
	"errors"
	"fmt"

	pebbledb "github.com/cockroachdb/pebble"
)

// joiningKey marks, in the first store, the directory of a node that has begun
// empty to join a cluster and does not hold the state of that cluster yet.
var joiningKey = []byte("local/joining")

// Joining reports whether the node that uses these stores still has to get the
// state of the cluster it joins. While all of them are empty, join decides, and
// it is remembered: what the node gets later does not show whether it is all.
// Stores that held something from the start belong to no such node.
func Joining(stores []*pebbledb.DB, join bool) (bool, error) {
	was, err := has(stores[0], joiningKey)
	if err != nil {
		return false, err
	}
	for _, db := range stores {
		if data, err := holdsData(db); err != nil || data {
			return was, err
		}
	}
	switch {
	case join && !was:
		err = stores[0].Set(joiningKey, []byte("true"), pebbledb.Sync)
	case !join && was:
		err = Joined(stores[0])
	}
	if err != nil {
		return false, fmt.Errorf("mark the data directory of a node that joins: %w", err)
	}
	return join, nil
}

// Joined ends what Joining reports: the stores, of which it gets the first, hold
// the state of the cluster.
func Joined(first *pebbledb.DB) error {
	if err := first.Delete(joiningKey, pebbledb.Sync); err != nil {
		return fmt.Errorf("mark the data directory of a node that has joined: %w", err)
	}
	return nil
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
