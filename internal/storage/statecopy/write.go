// Package statecopy moves the replicated state of a shard from a store into a
// stream (package statestream) and back.
package statecopy

import (
	"errors"
	"io"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/storage/statestream"
)

// perIterator is how much of the state one iterator reads. An open iterator
// keeps every table and memtable the store had when it was opened. A client can
// take hours for a large backup, and what compactions replace in that time would
// all stay on the disk.
const perIterator = 64 << 20

// Write writes the replicated range of a store, as state shows it, to w.
func Write(w io.Writer, state *pebbledb.Snapshot) error {
	stream, err := statestream.NewWriter(w)
	if err != nil {
		return err
	}
	for next := []byte(statestream.Prefix); next != nil; {
		if next, err = writeRange(stream, state, next, perIterator); err != nil {
			return err
		}
	}
	return stream.End()
}

// writeRange writes the entries from the key from on, until it has written
// limit bytes. It returns the key to go on from, or nil at the end of the
// range.
func writeRange(stream *statestream.Writer, state *pebbledb.Snapshot, from []byte, limit int) (next []byte, err error) {
	it, err := state.NewIter(&pebbledb.IterOptions{LowerBound: from, UpperBound: []byte(statestream.End)})
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, it.Close()) }()
	written := 0
	for ok := it.First(); ok; ok = it.Next() {
		if written >= limit {
			return append([]byte(nil), it.Key()...), nil
		}
		value, err := it.ValueAndErr()
		if err != nil {
			return nil, err
		}
		if err := stream.Add(it.Key(), value); err != nil {
			return nil, err
		}
		written += len(it.Key()) + len(value)
	}
	return nil, it.Error()
}
