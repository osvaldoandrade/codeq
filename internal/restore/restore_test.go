package restore

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"

	"github.com/osvaldoandrade/codeq/internal/archive"
	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
	"github.com/osvaldoandrade/codeq/internal/storage/statecopy"
	"github.com/osvaldoandrade/codeq/internal/storage/statestream"
)

const testBuild = "0.8.0"

var versions = clusterversion.Range{Min: 1, Max: 3}

type state map[string]string

// backupOf is a backup of a cluster at version 2 with the ID "old", one state
// for each shard.
func backupOf(states ...state) archive.Manifest {
	m := archive.Manifest{
		CreatedBy: archive.Build{Version: testBuild}, ClusterID: "old", ClusterVersion: 2, DataFormatVersion: datadir.FormatVersion,
	}
	for i := range states {
		m.Shards = append(m.Shards, archive.Shard{CapturedAt: time.Date(2026, 12, 25, 18, 0, i, 0, time.UTC), AppliedIndex: uint64(100 + i), Term: 3})
	}
	return m
}

// save writes a backup to a file and returns its path.
func save(t *testing.T, m archive.Manifest, states ...state) string {
	t.Helper()
	var backup bytes.Buffer
	_, err := archive.Write(&backup, m, func(shard int, w io.Writer) error {
		stream, err := statestream.NewWriter(w)
		if err != nil {
			return err
		}
		entries := maps.Clone(states[shard])
		if shard == 0 {
			entries[statestream.ClusterKey] = string(clusterversion.State{ID: m.ClusterID, Version: m.ClusterVersion}.Encode())
		}
		for _, key := range slices.Sorted(maps.Keys(entries)) {
			if err := stream.Add([]byte(key), []byte(entries[key])); err != nil {
				return err
			}
		}
		return stream.End()
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "codeq.tar")
	if err := os.WriteFile(path, backup.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func restoring(from, into string) Options {
	return Options{From: from, DataDir: into, Build: testBuild, Versions: versions, Sizes: pebblestore.Options{CacheBytes: 1 << 20, MemTableBytes: 1 << 20}}
}

// twoShards are states of two shards, larger than a memtable of the test.
func twoShards() []state {
	states := []state{{"codeq/admin/topics/orders": "{}"}, {}}
	for i := range 4000 {
		states[i%2]["codeq/tasks/"+strconv.Itoa(i)] = strings.Repeat("x", 1000)
	}
	return states
}

// contentOf returns the replicated state of a store and its marker. It opens the
// store for reading only, so a test can look at any time.
func contentOf(t *testing.T, path string) (state, datadir.Marker) {
	t.Helper()
	db, err := pebbledb.Open(path, &pebbledb.Options{ReadOnly: true, FormatMajorVersion: datadir.PebbleFormat})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	marker, _, err := datadir.ReadMarker(db)
	if err != nil {
		t.Fatal(err)
	}
	view := db.NewSnapshot()
	defer func() { _ = view.Close() }()
	var stream bytes.Buffer
	if err := statecopy.Write(&stream, view); err != nil {
		t.Fatal(err)
	}
	entries, err := statestream.NewReader(&stream)
	if err != nil {
		t.Fatal(err)
	}
	content := state{}
	for {
		key, value, err := entries.Next()
		if errors.Is(err, io.EOF) {
			return content, marker
		}
		if err != nil {
			t.Fatal(err)
		}
		content[string(key)] = string(value)
	}
}

// requireRestored checks that a server can start with the directory and finds
// the states in it, as a cluster with the given ID.
func requireRestored(t *testing.T, path, clusterID string, states ...state) {
	t.Helper()
	if _, err := datadir.Open(path, len(states), testBuild); err != nil {
		t.Fatal(err)
	}
	for i, want := range states {
		got, marker := contentOf(t, datadir.ShardPath(path, len(states), i))
		if i == 0 {
			record, err := clusterversion.DecodeState([]byte(got[statestream.ClusterKey]))
			if err != nil || record != (clusterversion.State{ID: clusterID, Version: 2}) {
				t.Errorf("the cluster record is %+v, %v", record, err)
			}
			delete(got, statestream.ClusterKey)
		}
		if !maps.Equal(got, want) {
			t.Errorf("shard %d has %d entries, want %d", i, len(got), len(want))
		}
		if marker.NumShards != len(states) || marker.ShardIndex != i || marker.ClusterID != clusterID || marker.CreatedBy != testBuild ||
			marker.FormatVersion != datadir.RestoredFormatVersion {
			t.Errorf("the marker of shard %d is %+v", i, marker)
		}
		if from := (datadir.Restored{ClusterID: "old", Index: uint64(100 + i), Term: 3}); marker.Restored == nil || *marker.Restored != from {
			t.Errorf("shard %d comes from %+v, want %+v", i, marker.Restored, from)
		}
	}
}

func names(t *testing.T, path string) []string {
	t.Helper()
	entries, err := os.ReadDir(path)
	if err != nil {
		t.Fatal(err)
	}
	found := make([]string, len(entries))
	for i, e := range entries {
		found[i] = e.Name()
	}
	return found
}

func TestTheStateComesBackAsAnotherCluster(t *testing.T) {
	for _, states := range [][]state{twoShards(), {{"codeq/tasks/a": "1"}}, {{}}} {
		from, into := save(t, backupOf(states...), states...), filepath.Join(t.TempDir(), "not", "there")
		var steps []string
		opts := restoring(from, into)
		opts.Progress = func(step string) { steps = append(steps, step) }
		first, err := Run(t.Context(), opts)
		if err != nil {
			t.Fatal(err)
		}
		if first.ClusterID == "" || first.ClusterID == "old" || first.Backup.ClusterID != "old" || first.Backup.NumShards != len(states) {
			t.Fatalf("the restore says %+v", first)
		}
		if len(steps) != 1+len(states) {
			t.Errorf("the steps are %q", steps)
		}
		requireRestored(t, into, first.ClusterID, states...)
		for _, name := range names(t, into) {
			if strings.HasPrefix(name, "codeq-restore") {
				t.Errorf("%s stayed behind", name)
			}
		}
		// Two nodes that are restored from one backup are two clusters.
		second, err := Run(t.Context(), restoring(from, t.TempDir()))
		if err != nil || second.ClusterID == first.ClusterID {
			t.Fatalf("a second restore gave cluster %s, %v, and the first %s", second.ClusterID, err, first.ClusterID)
		}
	}
}

func TestABackupThatIsNotWholeWritesNothing(t *testing.T) {
	states := twoShards()
	from := save(t, backupOf(states...), states...)
	whole, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	damaged := bytes.Clone(whole)
	damaged[len(damaged)/2] ^= 1
	for name, tc := range map[string]struct {
		content []byte
		want    any
	}{
		"cut off":        {whole[:len(whole)-1024], new(*archive.IncompleteError)},
		"damaged":        {damaged, new(*archive.DamagedError)},
		"something else": {bytes.Repeat([]byte("x"), 4096), new(*archive.NotAnArchiveError)},
	} {
		if err := os.WriteFile(from, tc.content, 0o600); err != nil {
			t.Fatal(err)
		}
		into := t.TempDir()
		if _, err := Run(t.Context(), restoring(from, into)); !errors.As(err, tc.want) || !strings.Contains(err.Error(), from) {
			t.Errorf("%s: %v, want a %T", name, err, tc.want)
		}
		if found := names(t, into); len(found) != 0 {
			t.Errorf("%s: the restore wrote %v", name, found)
		}
	}
	if _, err := Run(t.Context(), restoring(from+".missing", t.TempDir())); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("without a backup: %v", err)
	}
}

func TestABackupThisBuildCannotRunIsRefusedWithTheReleaseThatCan(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*archive.Manifest)
		says   []string
	}{
		"a later cluster version": {
			func(m *archive.Manifest) { m.ClusterVersion = 4 },
			[]string{"at version 4 and this build supports 3 at most", "restore it with codeQ 0.9.0", "or with a later release"},
		},
		"an earlier cluster version": {
			func(m *archive.Manifest) { m.ClusterVersion = 0 },
			[]string{"at version 0 and this build needs at least 1", "restore it with codeQ 0.9.0", "one minor release at a time"},
		},
		"a later data format": {
			func(m *archive.Manifest) { m.DataFormatVersion = 7 },
			[]string{"format 7 and this build knows 1 at most", "restore it with codeQ 0.9.0", "or with a later release"},
		},
	} {
		m := backupOf(state{})
		m.CreatedBy.Version = "0.9.0"
		tc.change(&m)
		into := t.TempDir()
		_, err := Run(t.Context(), restoring(save(t, m, state{}), into))
		var unsupported *UnsupportedError
		if !errors.As(err, &unsupported) {
			t.Errorf("%s: %v, want an UnsupportedError", name, err)
			continue
		}
		for _, said := range tc.says {
			if !strings.Contains(err.Error(), said) {
				t.Errorf("%s: %q does not say %q", name, err, said)
			}
		}
		if found := names(t, into); len(found) != 0 {
			t.Errorf("%s: the restore wrote %v", name, found)
		}
	}
}

func TestOnlyAnEmptyDirectoryIsWritten(t *testing.T) {
	from := save(t, backupOf(state{}), state{})
	into := t.TempDir()
	if err := os.WriteFile(filepath.Join(into, "notes.txt"), []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Run(t.Context(), restoring(from, into))
	var occupied *NotEmptyError
	if !errors.As(err, &occupied) || occupied.Path != into || !strings.Contains(err.Error(), "notes.txt") {
		t.Fatalf("Run = %v, want a NotEmptyError", err)
	}
	if found := names(t, into); !slices.Equal(found, []string{"notes.txt"}) {
		t.Fatalf("the directory has %v", found)
	}

	// The directory of a restore, or of a server, is one that holds something.
	into = t.TempDir()
	err = errors.Join(os.Mkdir(filepath.Join(into, lostAndFound), 0o700), os.WriteFile(filepath.Join(into, placeholder), []byte("x"), 0o600))
	if err != nil {
		t.Fatal(err)
	}
	first, err := Run(t.Context(), restoring(from, into))
	if err != nil {
		t.Fatalf("a new volume: %v", err)
	}
	if _, err := Run(t.Context(), restoring(from, into)); !errors.As(err, &occupied) {
		t.Fatalf("a second restore into it: %v", err)
	}
	requireRestored(t, into, first.ClusterID, state{})

	many := &NotEmptyError{Path: "/data", Found: []string{"a", "b", "c", "d", "e", "f", "g"}}
	if want := "directory /data is not empty, it has a, b, c, d, e and 2 more: a restore writes to an empty directory only"; many.Error() != want {
		t.Errorf("the message is %q, want %q", many, want)
	}
}

// Two restores of one directory: the second must not take what the first writes
// for the rest of an interrupted one.
func TestTwoRestoresDoNotShareADirectory(t *testing.T) {
	from, into := save(t, backupOf(state{}), state{}), t.TempDir()
	dir, err := begin(into)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(into, "CURRENT"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(t.Context(), restoring(from, into)); err == nil || !strings.Contains(err.Error(), "another restore") {
		t.Fatalf("Run = %v", err)
	}
	if found := names(t, into); !slices.Contains(found, "CURRENT") {
		t.Fatalf("the directory has %v", found)
	}
	dir.release()
	if _, err := Run(t.Context(), restoring(from, into)); err != nil {
		t.Fatalf("after the first has ended: %v", err)
	}
}

// errKilled ends a restore in the middle.
var errKilled = errors.New("killed")

// A restore can end at any point. No server starts with what it has left then,
// and the same command brings it to its end.
func TestARestoreThatIsInterruptedBeginsAgain(t *testing.T) {
	states := twoShards()
	from := save(t, backupOf(states...), states...)
	for _, step := range []string{"writing shard 1 of 2", "writing shard 2 of 2"} {
		into := t.TempDir()
		ctx, kill := context.WithCancelCause(t.Context())
		opts := restoring(from, into)
		opts.Progress = func(s string) {
			if s == step {
				kill(errKilled)
			}
		}
		if _, err := Run(ctx, opts); !errors.Is(err, errKilled) {
			t.Fatalf("Run = %v", err)
		}
		if _, err := datadir.Open(into, 2, testBuild); !errors.As(err, new(*datadir.UnfinishedRestoreError)) {
			t.Fatalf("at %q, a server that starts with the directory gets %v", step, err)
		}
		again, err := Run(t.Context(), restoring(from, into))
		if err != nil {
			t.Fatalf("again, after %q: %v", step, err)
		}
		requireRestored(t, into, again.ClusterID, states...)
	}
}
