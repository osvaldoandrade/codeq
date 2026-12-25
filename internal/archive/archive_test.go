package archive

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/storage/statecopy"
	"github.com/osvaldoandrade/codeq/internal/storage/statestream"
)

type state map[string]string

var record = clusterversion.State{ID: "7d0c", Version: 2}

func withRecord(s state) state {
	s = maps.Clone(s)
	if s == nil {
		s = state{}
	}
	s[statestream.ClusterKey] = string(record.Encode())
	return s
}

func manifestOf(shards int) Manifest {
	m := Manifest{
		CreatedBy: Build{Version: "0.8.0", Commit: "abc"}, ClusterID: record.ID, ClusterVersion: record.Version, DataFormatVersion: 1,
	}
	for i := range shards {
		m.Shards = append(m.Shards, Shard{CapturedAt: time.Date(2026, 12, 25, 18, 0, i, 5, time.UTC), AppliedIndex: uint64(100 + i), Term: 3})
	}
	return m
}

// write puts the states into an archive, one shard each.
func write(t *testing.T, states ...state) ([]byte, Manifest) {
	t.Helper()
	var out bytes.Buffer
	m, err := Write(&out, manifestOf(len(states)), func(shard int, w io.Writer) error {
		db, err := pebbledb.Open("", &pebbledb.Options{FS: vfs.NewMem()})
		if err != nil {
			return err
		}
		defer func() { _ = db.Close() }()
		for key, value := range states[shard] {
			if err := db.Set([]byte(key), []byte(value), pebbledb.NoSync); err != nil {
				return err
			}
		}
		view := db.NewSnapshot()
		defer func() { _ = view.Close() }()
		return statecopy.Write(w, view)
	})
	if err != nil {
		t.Fatal(err)
	}
	return out.Bytes(), m
}

// read returns what an archive holds.
func read(t *testing.T, archive []byte) ([]state, Manifest, error) {
	t.Helper()
	var states []state
	m, err := Read(t.Context(), bytes.NewReader(archive), func(index int, entries statestream.Entries) error {
		if index != len(states) {
			return fmt.Errorf("shard %d comes after %d shards", index, len(states))
		}
		found := state{}
		states = append(states, found)
		for {
			key, value, err := entries.Next()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
			found[string(key)] = string(value)
		}
	})
	return states, m, err
}

func TestWhatWasWrittenComesBack(t *testing.T) {
	large := strings.Repeat("0123456789abcdef", PartSize/16)
	want := []state{
		withRecord(state{"codeq/tasks/a": "1", "codeq/tasks/b": large, "codeq/tasks/c": large + "x"}),
		{}, // nothing was ever written to it
		{"codeq/tasks/d": ""},
	}
	archive, m := write(t, want...)
	got, read, err := read(t, archive)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.EqualFunc(got, want, maps.Equal) {
		t.Fatalf("%d shards came back and not the ones written", len(got))
	}
	first, _ := json.Marshal(m)
	second, _ := json.Marshal(read)
	if !bytes.Equal(first, second) {
		t.Fatalf("the manifest is\n%s, want\n%s", second, first)
	}
	if verified, err := Verify(t.Context(), bytes.NewReader(archive)); err != nil || verified.NumShards != 3 {
		t.Fatalf("Verify = %+v, %v", verified, err)
	}
	if m.Shards[2].AppliedIndex != 102 || m.Bytes() != m.Shards[0].Bytes+m.Shards[1].Bytes+m.Shards[2].Bytes || !m.CapturedAt().Equal(m.Shards[0].CapturedAt) {
		t.Fatalf("the manifest is %s", first)
	}
}

// Anybody can look into an archive with tar and sha256sum, as the package says.
func TestTheArchiveIsPlainTar(t *testing.T) {
	archive, m := write(t, withRecord(state{"codeq/tasks/a": strings.Repeat("x", 2*PartSize)}), state{"codeq/tasks/b": "2"})
	var names []string
	sums := map[string]*bytes.Buffer{"shard-0": {}, "shard-1": {}}
	files := map[string][]byte{}
	for r := tar.NewReader(bytes.NewReader(archive)); ; {
		header, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if header.Mode != 0o600 || header.Size > PartSize {
			t.Errorf("%s has the mode %o and %d bytes", header.Name, header.Mode, header.Size)
		}
		names = append(names, header.Name)
		content, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		if shard, _, isPart := strings.Cut(header.Name, "."); isPart && sums[shard] != nil {
			sums[shard].Write(content)
		} else {
			files[header.Name] = content
		}
	}
	want := []string{"codeq-backup", "shard-0.snap.000000", "shard-0.snap.000001", "shard-0.snap.000002", "shard-1.snap.000000", "manifest.json"}
	if !slices.Equal(names, want) {
		t.Fatalf("the entries are %q, want %q", names, want)
	}
	if string(files["codeq-backup"]) != "1\n" {
		t.Errorf("the version is %q", files["codeq-backup"])
	}
	for i := range m.Shards {
		if sum := sha256.Sum256(sums[fmt.Sprint("shard-", i)].Bytes()); hex.EncodeToString(sum[:]) != m.Shards[i].SHA256 {
			t.Errorf("the parts of shard %d have another checksum than the manifest", i)
		}
	}
	for _, field := range []string{`"formatVersion": 1`, `"clusterId": "7d0c"`, `"clusterVersion": 2`, `"dataFormatVersion": 1`, `"numShards": 2`, `"appliedIndex": 100`, `"term": 3`, `"version": "0.8.0"`, `"commit": "abc"`} {
		if !bytes.Contains(files["manifest.json"], []byte(field)) {
			t.Errorf("the manifest has no %s:\n%s", field, files["manifest.json"])
		}
	}
}

func TestAnArchiveThatWasCutOffIsIncompleteWhereverItEnds(t *testing.T) {
	archive, _ := write(t, withRecord(state{"codeq/tasks/a": "1"}), state{"codeq/tasks/b": "2"})
	for n := 1; n < len(archive); n++ {
		_, err := Verify(t.Context(), bytes.NewReader(archive[:n]))
		var incomplete *IncompleteError
		if !errors.As(err, &incomplete) {
			t.Fatalf("the first %d of %d bytes: %v, want an IncompleteError", n, len(archive), err)
		}
	}
	if _, err := Verify(t.Context(), bytes.NewReader(archive)); err != nil {
		t.Fatalf("the whole archive: %v", err)
	}
}

// A changed byte is found, or it is one that nobody reads, such as those that
// fill up a block of the tar archive.
func TestNoChangedByteGoesUnnoticed(t *testing.T) {
	states := []state{withRecord(state{"codeq/tasks/a": "1"}), {"codeq/tasks/b": "2"}}
	archive, m := write(t, states...)
	unread := 0
	for i := range archive {
		changed := bytes.Clone(archive)
		changed[i] ^= 0x01
		got, manifest, err := read(t, changed)
		if err != nil {
			continue
		}
		unread++
		if !slices.EqualFunc(got, states, maps.Equal) || manifest.ClusterID != m.ClusterID || manifest.ClusterVersion != m.ClusterVersion {
			t.Fatalf("byte %d was changed, the archive holds %v and nobody noticed", i, got)
		}
	}
	if unread == 0 || unread > len(archive)/2+len(archive)/3 {
		t.Fatalf("%d of %d bytes are read by nobody: the test does not test what it says", unread, len(archive))
	}
}

// rebuild writes an archive again, with every entry as change returns it. An
// entry without a name is left out.
func rebuild(t *testing.T, archive []byte, change func(name string, content []byte) (string, []byte)) []byte {
	t.Helper()
	var out bytes.Buffer
	w := entryWriter{tar: tar.NewWriter(&out)}
	for r := tar.NewReader(bytes.NewReader(archive)); ; {
		header, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		content, readErr := io.ReadAll(r)
		if err := errors.Join(err, readErr); err != nil {
			t.Fatal(err)
		}
		name, content := change(header.Name, content)
		if name == "" {
			continue
		}
		if err := w.write(name, content); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.tar.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func only(entry string, change func(content []byte) (string, []byte)) func(string, []byte) (string, []byte) {
	return func(name string, content []byte) (string, []byte) {
		if name != entry {
			return name, content
		}
		return change(content)
	}
}

func replaced(entry, old, with string) func(string, []byte) (string, []byte) {
	return only(entry, func(content []byte) (string, []byte) {
		return entry, []byte(strings.Replace(string(content), old, with, 1))
	})
}

func TestAnArchiveOfAnotherKindIsRefusedWithItsReason(t *testing.T) {
	archive, _ := write(t, withRecord(state{"codeq/tasks/a": strings.Repeat("a", PartSize)}), state{"codeq/tasks/b": "2"})
	other, _ := write(t, withRecord(state{"codeq/tasks/z": strings.Repeat("a", PartSize)}), state{"codeq/tasks/b": "2"})
	const manifest, first = "manifest.json", "shard-0.snap.000000"
	drop := func([]byte) (string, []byte) { return "", nil }
	var (
		notAnArchive *NotAnArchiveError
		format       *FormatError
		incomplete   *IncompleteError
		damaged      *DamagedError
	)
	for name, tc := range map[string]struct {
		archive []byte
		want    any
		says    string
	}{
		"an empty file":                {nil, &notAnArchive, "it is empty"},
		"another file":                 {bytes.Repeat([]byte("no backup "), 200), &notAnArchive, "no tar archive"},
		"another tar archive":          {rebuild(t, archive, only("codeq-backup", func(c []byte) (string, []byte) { return "README", c })), &notAnArchive, `begins with "README"`},
		"a later format":               {rebuild(t, archive, replaced("codeq-backup", "1", "2")), &format, `format version "2" and this build knows version 1`},
		"a manifest of a later format": {rebuild(t, archive, replaced(manifest, `"formatVersion": 1`, `"formatVersion": 7`)), &format, `"7"`},
		"no version in the manifest":   {rebuild(t, archive, replaced(manifest, `"formatVersion": 1,`, ``)), &format, `"0"`},
		"no manifest":                  {rebuild(t, archive, only(manifest, drop)), &incomplete, "before its manifest"},
		"nothing but a version": {rebuild(t, archive, func(n string, c []byte) (string, []byte) {
			return strings.TrimPrefix(n, strings.TrimPrefix(n, "codeq-backup")), c
		}), &incomplete, "the state of the first shard"},
		"a manifest that is no JSON":       {rebuild(t, archive, replaced(manifest, "{", "[")), &damaged, "manifest cannot be read"},
		"the checksum of another state":    {rebuild(t, archive, replaced(manifest, `"sha256": "`, `"sha256": "00`)), &damaged, "SHA-256"},
		"another length":                   {rebuild(t, archive, replaced(manifest, `"bytes": `, `"bytes": 1`)), &damaged, "shard 0"},
		"another number of shards":         {rebuild(t, archive, replaced(manifest, `"numShards": 2`, `"numShards": 3`)), &damaged, "names 3 shards"},
		"a missing part":                   {rebuild(t, archive, only(first, drop)), &damaged, `in the place of "shard-0.snap.000000"`},
		"a missing part in the middle":     {rebuild(t, archive, only("shard-0.snap.000001", drop)), &damaged, "the state of shard 0"},
		"a missing shard":                  {rebuild(t, archive, only("shard-1.snap.000000", drop)), &damaged, "names 2 shards"},
		"another part":                     {rebuild(t, other, only(first, func([]byte) (string, []byte) { return first, entry(t, archive, first) })), &damaged, "shard 0"},
		"an unknown entry":                 {rebuild(t, archive, only("shard-1.snap.000000", func(c []byte) (string, []byte) { return "extra", c })), &damaged, `"extra"`},
		"an entry behind the manifest":     {append(rebuild(t, archive, only("none", nil))[:len(archive)-trailerSize], archive...), &damaged, "follows the manifest"},
		"the ID of another cluster":        {rebuild(t, archive, replaced(manifest, `"clusterId": "7d0c"`, `"clusterId": "beef"`)), &damaged, "of cluster 7d0c"},
		"the version of another cluster":   {rebuild(t, archive, replaced(manifest, `"clusterVersion": 2`, `"clusterVersion": 1`)), &damaged, "at version 2"},
		"a version that is far too long":   {rebuild(t, archive, replaced("codeq-backup", "1", strings.Repeat("1", 1000))), &damaged, "too large"},
		"a header that is not one of tar":  {append(bytes.Clone(archive[:1024]), bytes.Repeat([]byte("x"), 4096)...), &damaged, "no entry of the archive follows codeq-backup"},
		"a stream that is no state stream": {rebuild(t, archive, replaced(first, "CDQS", "XXXX")), &damaged, "the state of shard 0"},
	} {
		_, err := Verify(t.Context(), bytes.NewReader(tc.archive))
		if !errors.As(err, tc.want) {
			t.Errorf("%s: %v, want a %T", name, err, tc.want)
			continue
		}
		if !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: the message does not say %q: %v", name, tc.says, err)
		}
	}
}

// entry returns the content of an entry of an archive.
func entry(t *testing.T, archive []byte, name string) []byte {
	t.Helper()
	var found []byte
	rebuild(t, archive, only(name, func(content []byte) (string, []byte) { found = content; return name, content }))
	return found
}

func TestAnArchiveWithoutAClusterRecordIsRefused(t *testing.T) {
	archive, _ := write(t, state{"codeq/tasks/a": "1"})
	var damaged *DamagedError
	if _, err := Verify(t.Context(), bytes.NewReader(archive)); !errors.As(err, &damaged) || !strings.Contains(err.Error(), "no cluster record") {
		t.Fatalf("Verify = %v", err)
	}
}

func TestWhoReadsTheStateEndsItOrLeavesTheRest(t *testing.T) {
	archive, _ := write(t, withRecord(state{"codeq/tasks/a": "1", "codeq/tasks/b": "2"}), state{"codeq/tasks/c": "3"})
	var seen []int
	m, err := Read(t.Context(), bytes.NewReader(archive), func(index int, entries statestream.Entries) error {
		seen = append(seen, index)
		_, _, err := entries.Next() // and nothing more
		return err
	})
	if err != nil || m.NumShards != 2 || !slices.Equal(seen, []int{0, 1}) {
		t.Fatalf("Read = %+v, %v after the shards %v", m, err, seen)
	}
	errDisk := errors.New("no space left")
	if _, err := Read(t.Context(), bytes.NewReader(archive), func(int, statestream.Entries) error { return errDisk }); !errors.Is(err, errDisk) {
		t.Fatalf("Read = %v, want the error of its reader", err)
	}
}

// What the caller makes of a damaged stream does not hide that it is damaged.
func TestADamagedStreamIsReportedWhateverItsReaderReturns(t *testing.T) {
	archive, _ := write(t, withRecord(state{"codeq/tasks/a": "1"}))
	broken := rebuild(t, archive, only("shard-0.snap.000000", func(c []byte) (string, []byte) { return "shard-0.snap.000000", c[:len(c)-1] }))
	for _, result := range []error{nil, errors.New("something else")} {
		_, err := Read(t.Context(), bytes.NewReader(broken), func(_ int, entries statestream.Entries) error {
			for {
				if _, _, err := entries.Next(); err != nil {
					return result
				}
			}
		})
		var damaged *DamagedError
		if !errors.As(err, &damaged) || !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("Read = %v, want a DamagedError", err)
		}
	}
}

type brokenDisk struct {
	r    io.Reader
	left int
}

var errBrokenDisk = errors.New("input/output error")

func (d *brokenDisk) Read(p []byte) (int, error) {
	if d.left == 0 {
		return 0, errBrokenDisk
	}
	n, err := d.r.Read(p[:min(len(p), d.left)])
	d.left -= n
	return n, err
}

// An error of the disk is no property of the archive.
func TestAnErrorOfTheDiskIsReportedAsWhatItIs(t *testing.T) {
	archive, _ := write(t, withRecord(state{"codeq/tasks/a": "1"}))
	for n := range archive {
		if _, err := Verify(t.Context(), &brokenDisk{r: bytes.NewReader(archive), left: n}); !errors.Is(err, errBrokenDisk) {
			t.Fatalf("a disk that fails after %d bytes: %v", n, err)
		}
	}
}

// failing takes so many bytes and then fails, as a client does that goes away.
type failing struct {
	left    int
	largest int
}

var errGone = errors.New("the client is gone")

func (f *failing) Write(p []byte) (int, error) {
	f.largest = max(f.largest, len(p))
	if len(p) > f.left {
		return 0, errGone
	}
	f.left -= len(p)
	return len(p), nil
}

func TestWriteEndsWithItsDestination(t *testing.T) {
	stream := func(_ int, w io.Writer) error {
		_, err := w.Write(make([]byte, 2*PartSize+1))
		return err
	}
	var whole bytes.Buffer
	if _, err := Write(&whole, manifestOf(2), stream); err != nil {
		t.Fatal(err)
	}
	for _, room := range []int{0, 600, 1100, PartSize, 3 * PartSize, whole.Len() - 3000, whole.Len() - trailerSize} {
		if _, err := Write(&failing{left: room}, manifestOf(2), stream); !errors.Is(err, errGone) {
			t.Errorf("a client that takes %d bytes: %v", room, err)
		}
	}
	client := &failing{left: whole.Len()}
	if _, err := Write(client, manifestOf(2), stream); err != nil || client.largest > PartSize {
		t.Fatalf("Write = %v with at most %d bytes at once", err, client.largest)
	}
	errStore := errors.New("the store is broken")
	if _, err := Write(io.Discard, manifestOf(2), func(int, io.Writer) error { return errStore }); !errors.Is(err, errStore) {
		t.Fatalf("Write = %v, want the error of the store", err)
	}
}

func TestTheBuildInAMessage(t *testing.T) {
	for build, want := range map[Build]string{{Version: "0.8.0"}: "0.8.0", {Version: "0.8.0", Commit: "abc"}: "0.8.0 (abc)"} {
		if build.String() != want {
			t.Errorf("%+v is %q, want %q", build, build, want)
		}
	}
	if !(Manifest{}).CapturedAt().IsZero() {
		t.Error("a manifest without shards has a time")
	}
}
