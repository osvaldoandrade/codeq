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
//
// This package knows no store, so a program that only checks a backup does not
// carry one. Package statecopy moves a state between a store and a stream.
package statestream

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"math"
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

// bufferSize is what a stream is written and read in.
const bufferSize = 64 << 10

// Entries is where the entries of a stream come from. Next behaves as that of a
// Reader.
type Entries interface {
	Next() (key, value []byte, err error)
}

// Writer writes a stream entry by entry.
type Writer struct {
	dest *bufio.Writer
}

// NewWriter begins a stream in w.
func NewWriter(w io.Writer) (*Writer, error) {
	dest := bufio.NewWriterSize(w, bufferSize)
	header := binary.BigEndian.AppendUint32([]byte(magic), version1)
	if _, err := dest.Write(header); err != nil {
		return nil, fmt.Errorf("state stream: %w", err)
	}
	return &Writer{dest: dest}, nil
}

// Add writes the next entry. Every key comes after the one before it, and lies
// in the replicated range.
func (w *Writer) Add(key, value []byte) error {
	if err := w.dest.WriteByte(tagEntry); err != nil {
		return fmt.Errorf("state stream: %w", err)
	}
	for _, field := range [][]byte{key, value} {
		if err := w.field(field); err != nil {
			return fmt.Errorf("state stream: %w", err)
		}
	}
	return nil
}

func (w *Writer) field(field []byte) error {
	if uint64(len(field)) > math.MaxUint32 {
		return fmt.Errorf("a field of %d bytes has no place in the format", len(field))
	}
	var length [4]byte
	binary.BigEndian.PutUint32(length[:], uint32(len(field))) // #nosec G115 -- bounded above.
	if _, err := w.dest.Write(length[:]); err != nil {
		return err
	}
	_, err := w.dest.Write(field)
	return err
}

// End writes the end of the stream. Without it a reader takes the stream for one
// that was cut off.
func (w *Writer) End() error {
	if err := w.dest.WriteByte(tagEnd); err != nil {
		return fmt.Errorf("state stream: %w", err)
	}
	if err := w.dest.Flush(); err != nil {
		return fmt.Errorf("state stream: %w", err)
	}
	return nil
}
