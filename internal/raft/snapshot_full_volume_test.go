package raft

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	hraft "github.com/hashicorp/raft"
)

// fullVolume makes the snapshot store of a voter fail as on a volume that takes
// no more. It stands between the voter and the files of hashicorp/raft, so
// what fails is the store the server runs with.
type fullVolume struct {
	hraft.SnapshotStore
	// dir is where the store keeps its snapshots, and kept where the test
	// keeps a copy of what a failed write left behind, before anything
	// removes it.
	dir, kept string
	// state refuses the state of a snapshot in the middle, and meta the
	// metadata that is written when the state is complete.
	state, meta bool
}

func (v *fullVolume) Create(version hraft.SnapshotVersion, index, term uint64, configuration hraft.Configuration,
	configurationIndex uint64, trans hraft.Transport,
) (hraft.SnapshotSink, error) {
	sink, err := v.SnapshotStore.Create(version, index, term, configuration, configurationIndex, trans)
	if err != nil {
		return nil, err
	}
	return &fullSink{SnapshotSink: sink, volume: v}, nil
}

// folder is where the files write a snapshot until it is complete.
func (v *fullVolume) folder(id string) string { return filepath.Join(v.dir, id+snapshotTmpSuffix) }

type fullSink struct {
	hraft.SnapshotSink
	volume *fullVolume
}

// Write takes half of what it is given when the state is to fail, and then
// says what a full volume says.
func (s *fullSink) Write(p []byte) (int, error) {
	if !s.volume.state {
		return s.SnapshotSink.Write(p)
	}
	n, err := s.SnapshotSink.Write(p[:len(p)/2])
	if err != nil {
		return n, err
	}
	return n, syscall.ENOSPC
}

// Cancel is what Raft calls after a write that failed.
func (s *fullSink) Cancel() error {
	s.volume.keep(s.ID())
	return s.SnapshotSink.Cancel()
}

// Close lets the files finish the state and fail at the metadata: its file
// cannot be written again, so they leave the folder as a full volume would
// leave it, with the whole state and the metadata of the beginning.
func (s *fullSink) Close() error {
	if !s.volume.meta {
		return s.SnapshotSink.Close()
	}
	if err := os.Chmod(filepath.Join(s.volume.folder(s.ID()), "meta.json"), 0o400); err != nil {
		return err
	}
	err := s.SnapshotSink.Close()
	s.volume.keep(s.ID())
	return err
}

// keep copies the folder of a snapshot that is being written, the first time
// it is asked: the state machine and Raft both cancel a snapshot that failed.
func (v *fullVolume) keep(id string) {
	if _, err := os.Stat(v.folder(id)); err != nil {
		return
	}
	if err := os.CopyFS(filepath.Join(v.kept, id+snapshotTmpSuffix), os.DirFS(v.folder(id))); err != nil {
		panic(err)
	}
}

// halfWritten returns the folders of snapshots that were begun and not
// finished.
func halfWritten(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), snapshotTmpSuffix) {
			found = append(found, e.Name())
		}
	}
	return found
}

// The volume of a voter is full while it writes a snapshot: in the middle of
// the state, or when the state is there and the metadata is written. The
// snapshot fails, and that is all. The group goes on taking writes. What was
// written of the snapshot is not offered as one, not after a restart that
// finds it either. And the next snapshot, when there is room, succeeds and has
// everything.
func TestASnapshotThatFindsTheVolumeFull(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes a file that nobody may write, so the metadata would not fail")
	}
	for _, at := range []string{"the state", "the metadata"} {
		t.Run(at, func(t *testing.T) {
			voters := startVoters(t, 1, false)
			v := voters[0]
			write(t, voters, 1, 60)

			full := &fullVolume{SnapshotStore: v.snaps.SnapshotStore, dir: v.snaps.dir, kept: t.TempDir(), state: at == "the state", meta: at == "the metadata"}
			v.snaps.SnapshotStore = full
			err := v.Snapshot()
			if err == nil {
				t.Fatal("the snapshot was written although the volume took no more")
			}
			if full.state && !strings.Contains(err.Error(), syscall.ENOSPC.Error()) {
				t.Fatalf("the snapshot failed with %v, want what the volume said", err)
			}
			left := halfWritten(t, full.kept)
			if len(left) != 1 {
				t.Fatalf("the failed snapshot left %v when it failed, want the folder it was written to", left)
			}
			if still := halfWritten(t, full.dir); len(still) != 0 {
				t.Fatalf("the voter keeps %v of a snapshot that failed", still)
			}
			if listed, err := v.snaps.List(); err != nil || len(listed) != 0 {
				t.Fatalf("the voter offers the snapshots %v (%v) after one that failed", listed, err)
			}

			// The group goes on.
			write(t, voters, 61, 80)

			// The voter ends at the worst moment: the folder is still there.
			v.stop(t)
			if err := os.CopyFS(filepath.Join(full.dir, left[0]), os.DirFS(filepath.Join(full.kept, left[0]))); err != nil {
				t.Fatal(err)
			}
			v.start(t)
			if listed, err := v.snaps.List(); err != nil || len(listed) != 0 {
				t.Fatalf("after a restart the voter offers the snapshots %v (%v), of which none was finished", listed, err)
			}
			v.awaitState(t, written(80))
			write(t, voters, 81, 100)

			// There is room again.
			if err := v.Snapshot(); err != nil {
				t.Fatalf("the next snapshot: %v", err)
			}
			listed, err := v.snaps.List()
			if err != nil || len(listed) != 1 {
				t.Fatalf("the voter has the snapshots %v (%v), want the one it has just written", listed, err)
			}
			if still := halfWritten(t, full.dir); len(still) != 0 {
				t.Fatalf("the voter still keeps %v of the snapshot that failed", still)
			}
			v.stop(t)
			v.start(t)
			v.awaitState(t, written(100))
			if got := v.raft.Stats()["last_snapshot_index"]; got == "0" {
				t.Fatal("the voter started without the snapshot it had written")
			}
			write(t, voters, 101, 110)
		})
	}
}
