// Package statestream is the form in which the replicated state of a shard
// leaves a store and enters another: in a Raft snapshot and in a backup.
//
// A stream holds every key of the replicated range with its value, in the order
// of the keys:
//
//	[4]  magic       "CDQS"
//	[4]  version     uint32 BE (currently 1)
//	loop:
//	  [1] tag         0x01=entry, 0x00=end
//	  if entry:
//	    [4] klen     uint32 BE
//	    [klen] key   raw bytes
//	    [4] vlen     uint32 BE
//	    [vlen] value raw bytes
//
// Every release so far writes this version, so members of different releases
// read each other's snapshots, and a backup can be read by a later release. A
// change raises the version, and then no earlier release reads the stream.
package statestream

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"

	pebbledb "github.com/cockroachdb/pebble"
)

const (
	// Prefix starts every key of the replicated range. What lies outside
	// belongs to one node and is in no stream.
	Prefix = "codeq/"
	// End is the first key behind the range: '0' follows '/'.
	End = "codeq0"

	// ClusterKey holds the record a cluster keeps about itself, in the first
	// shard. '_' sorts before the lowercase letter every other key starts
	// with, so the record is the first entry of a stream that has it.
	ClusterKey = Prefix + "_cluster"
)

const (
	magic    = "CDQS"
	version1 = uint32(1)
	tagEntry = byte(0x01)
	tagEnd   = byte(0x00)
)

const (
	// bufferSize is what a stream is written and read in.
	bufferSize = 64 << 10
	// perIterator is how much of the state one iterator reads. An open
	// iterator keeps every table and memtable the store had when it was
	// opened. A client can take hours for a large backup, and what
	// compactions replace in that time would all stay on the disk.
	perIterator = 64 << 20
)

// Write writes the replicated range of a store, as state shows it, to w.
func Write(w io.Writer, state *pebbledb.Snapshot) error {
	bw := bufio.NewWriterSize(w, bufferSize)
	header := binary.BigEndian.AppendUint32([]byte(magic), version1)
	if _, err := bw.Write(header); err != nil {
		return fmt.Errorf("state stream: %w", err)
	}
	for next := []byte(Prefix); next != nil; {
		var err error
		if next, err = writeRange(bw, state, next, perIterator); err != nil {
			return fmt.Errorf("state stream: %w", err)
		}
	}
	if err := bw.WriteByte(tagEnd); err != nil {
		return fmt.Errorf("state stream: %w", err)
	}
	if err := bw.Flush(); err != nil {
		return fmt.Errorf("state stream: %w", err)
	}
	return nil
}

// writeRange writes the entries from the key from on, until it has written
// limit bytes. It returns the key to go on from, or nil at the end of the
// range.
func writeRange(bw *bufio.Writer, state *pebbledb.Snapshot, from []byte, limit int) (next []byte, err error) {
	it, err := state.NewIter(&pebbledb.IterOptions{LowerBound: from, UpperBound: []byte(End)})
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
		if err := writeEntry(bw, it.Key(), value); err != nil {
			return nil, err
		}
		written += len(it.Key()) + len(value)
	}
	return nil, it.Error()
}

func writeEntry(bw *bufio.Writer, key, value []byte) error {
	if err := bw.WriteByte(tagEntry); err != nil {
		return err
	}
	if err := writeField(bw, key); err != nil {
		return err
	}
	return writeField(bw, value)
}

func writeField(bw *bufio.Writer, field []byte) error {
	if uint64(len(field)) > math.MaxUint32 {
		return fmt.Errorf("a field of %d bytes has no place in the format", len(field))
	}
	var length [4]byte
	binary.BigEndian.PutUint32(length[:], uint32(len(field))) // #nosec G115 -- bounded above.
	if _, err := bw.Write(length[:]); err != nil {
		return err
	}
	_, err := bw.Write(field)
	return err
}
