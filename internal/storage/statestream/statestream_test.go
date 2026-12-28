package statestream

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
)

// streamOf returns the stream of entries, given as key, value pairs.
func streamOf(t *testing.T, entries ...string) []byte {
	t.Helper()
	var stream bytes.Buffer
	w, err := NewWriter(&stream)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < len(entries); i += 2 {
		if err := w.Add([]byte(entries[i]), []byte(entries[i+1])); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.End(); err != nil {
		t.Fatal(err)
	}
	return stream.Bytes()
}

// read returns the entries of a stream, as streamOf takes them, up to the first
// error.
func read(stream []byte) ([]string, error) {
	r, err := NewReader(bytes.NewReader(stream))
	if err != nil {
		return nil, err
	}
	entries := []string{}
	for {
		key, value, err := r.Next()
		if errors.Is(err, io.EOF) {
			return entries, nil
		}
		if err != nil {
			return entries, err
		}
		entries = append(entries, string(key), string(value))
	}
}

func TestTheEntriesComeBack(t *testing.T) {
	entries := []string{
		"codeq/", "the first key of the range",
		"codeq/empty", "",
		"codeq/q/a\x00\xff", "\x00\x01",
		"codeq/tasks/large", strings.Repeat("x", 3<<20), // longer than a buffer
		"codeq/~", "the last",
	}
	if got, err := read(streamOf(t, entries...)); err != nil || !slices.Equal(got, entries) {
		t.Fatalf("%d fields came back, want %d: %v", len(got), len(entries), err)
	}
}

func TestAnEmptyStateIsAStream(t *testing.T) {
	stream := streamOf(t)
	if want := "CDQS\x00\x00\x00\x01\x00"; string(stream) != want {
		t.Fatalf("the stream of an empty state is %q, want %q", stream, want)
	}
	if got, err := read(stream); err != nil || len(got) != 0 {
		t.Fatalf("read = %v, %v", got, err)
	}
}

// Raft snapshots of every release have this form. A change here needs a new
// version of the format.
func TestTheFormatDoesNotChange(t *testing.T) {
	want := "CDQS\x00\x00\x00\x01" +
		"\x01\x00\x00\x00\x07codeq/a\x00\x00\x00\x011" +
		"\x01\x00\x00\x00\x07codeq/b\x00\x00\x00\x00" +
		"\x00"
	if stream := streamOf(t, "codeq/a", "1", "codeq/b", ""); string(stream) != want {
		t.Fatalf("the stream is\n%q, want\n%q", stream, want)
	}
}

// A stream that ends early must never look like a whole one, wherever it ends.
func TestAStreamThatEndsEarlyIsNoticedAtEveryByte(t *testing.T) {
	stream := streamOf(t, "codeq/a", "1", "codeq/bb", "22")
	for n := range stream {
		if _, err := read(stream[:n]); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("the first %d of %d bytes: %v, want io.ErrUnexpectedEOF", n, len(stream), err)
		}
	}
}

func TestWhatIsNoStreamIsRefused(t *testing.T) {
	const header = "CDQS\x00\x00\x00\x01"
	var malformed *MalformedError
	var version *VersionError
	for name, tc := range map[string]struct {
		stream string
		want   any
	}{
		"another file":               {"XXXX\x00\x00\x00\x01\x00", &malformed},
		"a later version":            {"CDQS\x00\x00\x00\x63\x00", &version},
		"an unknown tag":             {header + "\x02", &malformed},
		"a key of the node":          {header + "\x01\x00\x00\x00\x0alocal/mark\x00\x00\x00\x00\x00", &malformed},
		"a key behind the range":     {header + "\x01\x00\x00\x00\x06codeq0\x00\x00\x00\x00\x00", &malformed},
		"an empty key":               {header + "\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00", &malformed},
		"the same key twice":         {header + strings.Repeat("\x01\x00\x00\x00\x07codeq/a\x00\x00\x00\x00", 2) + "\x00", &malformed},
		"keys that are not in order": {header + "\x01\x00\x00\x00\x07codeq/b\x00\x00\x00\x00\x01\x00\x00\x00\x07codeq/a\x00\x00\x00\x00\x00", &malformed},
	} {
		if _, err := read([]byte(tc.stream)); !errors.As(err, tc.want) {
			t.Errorf("%s: %v, want a %T", name, err, tc.want)
		}
	}
	if (&VersionError{Found: 99}).Error() != "the state stream has version 99 and this build reads version 1" {
		t.Errorf("the message is %q", (&VersionError{Found: 99}).Error())
	}
}

// The length of a field is only a claim. One that is damaged must not make the
// reader ask for gigabytes.
func TestADamagedLengthTakesNoMemory(t *testing.T) {
	stream := []byte("CDQS\x00\x00\x00\x01\x01\xff\xff\xff\xffcodeq/a")
	allocated := testing.Benchmark(func(b *testing.B) {
		b.Helper()
		b.ReportAllocs()
		for range b.N {
			if _, err := read(stream); !errors.Is(err, io.ErrUnexpectedEOF) {
				b.Fatalf("read = %v", err)
			}
		}
	}).AllocedBytesPerOp()
	if allocated > 16<<20 {
		t.Fatalf("a stream of %d bytes took %d bytes of memory", len(stream), allocated)
	}
}

func TestTheReaderStaysAtItsEnd(t *testing.T) {
	r, err := NewReader(bytes.NewReader(append(streamOf(t, "codeq/a", "1"), "more"...)))
	if err != nil {
		t.Fatal(err)
	}
	if key, value, err := r.Next(); err != nil || string(key) != "codeq/a" || string(value) != "1" {
		t.Fatalf("Next = %q, %q, %v", key, value, err)
	}
	for range 2 {
		if _, _, err := r.Next(); !errors.Is(err, io.EOF) || errors.Unwrap(err) != nil { // io.EOF itself, as from an io.Reader
			t.Fatalf("Next behind the last entry = %v, want io.EOF", err)
		}
	}
}

// failing takes so many bytes and then fails.
type failing struct{ left int }

var errFull = errors.New("no space left")

func (f *failing) Write(p []byte) (int, error) {
	if len(p) > f.left {
		return 0, errFull
	}
	f.left -= len(p)
	return len(p), nil
}

func TestAFailedWriteIsReported(t *testing.T) {
	large := bytes.Repeat([]byte("x"), 3*bufferSize)
	for _, room := range []int{0, bufferSize, 3 * bufferSize} {
		w, err := NewWriter(&failing{left: room})
		if err != nil {
			t.Fatal(err) // the header stays in the buffer
		}
		if err := errors.Join(w.Add([]byte("codeq/a"), large), w.End()); !errors.Is(err, errFull) {
			t.Errorf("with room for %d bytes: %v", room, err)
		}
	}
}
