package statestream

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
)

// VersionError reports a stream in a version of the format that this build
// does not know.
type VersionError struct {
	Found uint32
}

func (e *VersionError) Error() string {
	return fmt.Sprintf("the state stream has version %d and this build reads version %d", e.Found, version1)
}

// MalformedError reports bytes that are no state stream. A stream that ends
// before its end is an io.ErrUnexpectedEOF instead.
type MalformedError struct {
	Reason string
}

func (e *MalformedError) Error() string { return "malformed state stream: " + e.Reason }

// Reader reads a stream entry by entry.
type Reader struct {
	source     *bufio.Reader
	key, value []byte
	// previous is the key before key, whose memory the next one takes.
	previous []byte
	ended    bool
}

// NewReader returns a reader for the stream in r, behind its header.
func NewReader(r io.Reader) (*Reader, error) {
	source := bufio.NewReaderSize(r, bufferSize)
	header := make([]byte, len(magic)+4)
	if _, err := io.ReadFull(source, header); err != nil {
		return nil, fmt.Errorf("header of the state stream: %w", cutOff(err))
	}
	if found := header[:len(magic)]; string(found) != magic {
		return nil, &MalformedError{Reason: fmt.Sprintf("it begins with %q and not with %q", found, magic)}
	}
	if found := binary.BigEndian.Uint32(header[len(magic):]); found != version1 {
		return nil, &VersionError{Found: found}
	}
	return &Reader{source: source}, nil
}

// Next returns the next entry, and io.EOF behind the last one. Both slices are
// valid until the next call. It refuses a key outside the replicated range and
// one that does not come after the key before it: no store writes those, and
// they would end up where nobody looks for them.
func (r *Reader) Next() (key, value []byte, err error) {
	if r.ended {
		return nil, nil, io.EOF
	}
	tag, err := r.source.ReadByte()
	switch {
	case err != nil:
		return nil, nil, fmt.Errorf("entry of the state stream: %w", cutOff(err))
	case tag == tagEnd:
		r.ended = true
		return nil, nil, io.EOF
	case tag != tagEntry:
		return nil, nil, &MalformedError{Reason: fmt.Sprintf("unknown tag 0x%02x", tag)}
	}
	r.previous, r.key = r.key, r.previous
	if r.key, err = r.field(r.key); err != nil {
		return nil, nil, fmt.Errorf("key in the state stream: %w", err)
	}
	if err := r.checkKey(); err != nil {
		return nil, nil, err
	}
	if r.value, err = r.field(r.value); err != nil {
		return nil, nil, fmt.Errorf("value in the state stream: %w", err)
	}
	return r.key, r.value, nil
}

func (r *Reader) checkKey() error {
	if !bytes.HasPrefix(r.key, []byte(Prefix)) {
		return &MalformedError{Reason: fmt.Sprintf("key %q lies outside the replicated state", r.key)}
	}
	if bytes.Compare(r.key, r.previous) <= 0 {
		return &MalformedError{Reason: fmt.Sprintf("key %q comes after key %q", r.key, r.previous)}
	}
	return nil
}

// field reads a length and as many bytes, into the memory of buf. The length
// is only a claim, so memory is taken as the bytes arrive: a damaged one costs
// no more than the stream has.
func (r *Reader) field(buf []byte) ([]byte, error) {
	var length [4]byte
	if _, err := io.ReadFull(r.source, length[:]); err != nil {
		return buf, cutOff(err)
	}
	buf = buf[:0]
	for left := int64(binary.BigEndian.Uint32(length[:])); left > 0; {
		step := int(min(left, 1<<20))
		start := len(buf)
		buf = slices.Grow(buf, step)[:start+step]
		if _, err := io.ReadFull(r.source, buf[start:]); err != nil {
			return buf[:0], cutOff(err)
		}
		left -= int64(step)
	}
	return buf, nil
}

// cutOff keeps the end of the source apart from the end of the stream, which
// is io.EOF.
func cutOff(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}
