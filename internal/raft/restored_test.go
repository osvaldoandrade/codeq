package raft

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"
	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
	"github.com/osvaldoandrade/codeq/internal/storage/storeopen"
	"github.com/osvaldoandrade/codeq/internal/storage/walsync"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

var captured = datadir.Restored{ClusterID: "old", Index: 812, Term: 3}

// memberAt prepares the voter n<i>, which a test starts. It forms a group with
// the given members, or waits until it is added when there are none.
func memberAt(t *testing.T, network *memoryNetwork, i int, members ...int) *raftVoter {
	t.Helper()
	address := func(i int) string { return fmt.Sprintf("voter-%d:7000", i) }
	peers := map[string]string{}
	for _, m := range members {
		peers[fmt.Sprintf("n%d", m)] = address(m)
	}
	v := &raftVoter{network: network, cfg: Config{
		Path: t.TempDir(), SelfID: fmt.Sprintf("n%d", i), BindAddr: address(i), PeerAddrs: peers, Bootstrap: len(members) > 0,
		HeartbeatMS: 200, ElectionMS: 200, LeaderLeaseMS: 100, CommitMS: 5, ApplyTimeout: 10 * time.Second,
	}}
	t.Cleanup(func() { v.stop(t) })
	return v
}

// edit changes the store of a voter that does not run.
func (v *raftVoter) edit(t *testing.T, change func(files *storeopen.Store) error) {
	t.Helper()
	files, err := storeopen.Open(v.statePath(), &pebbledb.Options{Logger: quiet{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(change(files), files.Close()); err != nil {
		t.Fatal(err)
	}
}

// restore leaves the store of a voter as a restore does: with a state, and
// nothing of Raft.
func (v *raftVoter) restore(t *testing.T, content state) {
	t.Helper()
	v.edit(t, func(files *storeopen.Store) error {
		b := files.DB().NewBatch()
		for key, value := range content {
			if err := b.Set([]byte(key), []byte(value), nil); err != nil {
				return err
			}
		}
		marker := datadir.Marker{NumShards: 1, ClusterID: "new", CreatedBy: "test"}
		return errors.Join(b.Commit(pebbledb.Sync), b.Close(), datadir.MarkRestored(walsync.NewWriter(files.DB(), true), files.Marks(), marker, captured))
	})
}

// waits reports whether the store still holds a restored state that is in no
// log.
func (v *raftVoter) waits(t *testing.T) bool {
	t.Helper()
	waits := false
	v.edit(t, func(files *storeopen.Store) error {
		marker, _, err := datadir.ReadMarker(files.DB())
		member, stateErr := HasState(files.DB())
		if waits = marker.Restored != nil; waits == member || waits != (marker.FormatVersion == datadir.RestoredFormatVersion) {
			t.Errorf("the marker is %+v, and the store is a member: %v", marker, member)
		}
		return errors.Join(err, stateErr)
	})
	return waits
}

func (v *raftVoter) snapshotNames(t *testing.T) []string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(snapshotDirName(v.cfg.Path), "snapshots", "*"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range found {
		found[i] = filepath.Base(found[i])
	}
	return found
}

// add makes v a voter of the group that leader leads.
func (v *raftVoter) add(t *testing.T, leader *raftVoter) {
	t.Helper()
	err := leader.raft.AddVoter(hraft.ServerID(v.cfg.SelfID), hraft.ServerAddress(v.cfg.BindAddr), 0, wait.DefaultTimeout).Error()
	if err != nil {
		t.Fatalf("add %s: %v", v.cfg.SelfID, err)
	}
}

// The state of a backup is the beginning of a group. Whoever is added gets it,
// and the group goes on when the node it was restored on is gone.
func TestMembersOfARestoredNodeGetTheBackup(t *testing.T) {
	network := &memoryNetwork{}
	first := memberAt(t, network, 1, 1)
	first.restore(t, written(120))
	before := time.Now()
	first.start(t)
	at := first.StartPoint()
	if at.BackupOf != captured.ClusterID || at.Resumed != at.Snapshot || at.Replay != "" ||
		at.Resumed < uint64(before.UnixMicro()) || at.Resumed > uint64(time.Now().UnixMicro()) {
		t.Fatalf("the node started at %+v", at)
	}
	requireState(t, first.pebble, written(120), "at the start")
	group := []*raftVoter{first}
	leaderOf(t, group)
	if term := first.LeadershipEpoch(); term < at.Resumed || term > at.Resumed+100 {
		t.Errorf("the node leads in term %d, and its log begins with entry %d", term, at.Resumed)
	}
	write(t, group, 121, 130)
	if applied, _ := first.sinceStart(); len(applied) != 10 || applied[0] <= at.Resumed {
		t.Fatalf("the entries %v were applied for 10 writes", applied)
	}
	// The log is there from its first entry on, which the snapshot covers: Raft
	// would take a snapshot every time it looks if it were empty.
	logs := newLogStore(walsync.NewWriter(first.pebble, false))
	var entry hraft.Log
	if index, err := logs.FirstIndex(); err != nil || index != at.Resumed {
		t.Fatalf("the log begins with %d, %v, want %d", index, err, at.Resumed)
	}
	if err := logs.GetLog(at.Resumed, &entry); err != nil || entry.Type != hraft.LogConfiguration {
		t.Fatalf("the first entry is %+v, %v", entry, err)
	}

	for i := 2; i <= 3; i++ {
		added := memberAt(t, network, i)
		added.start(t)
		added.add(t, first)
		added.awaitState(t, written(130))
		group = append(group, added)
	}
	first.stop(t)
	leaderOf(t, group)
	write(t, group, 131, 140)
	for _, v := range group[1:] {
		v.awaitState(t, written(140))
	}

	// It is a member like any other when it comes back.
	first.start(t)
	if at := first.StartPoint(); at.BackupOf != "" || at.Resumed == 0 {
		t.Errorf("the second start was at %+v", at)
	}
	first.awaitState(t, written(140))
}

var errStopped = errors.New("the process has stopped")

// stoppingSnapshots end the process at one step of a snapshot, as far as the
// rest can tell: nothing is cleaned up.
type stoppingSnapshots struct {
	hraft.SnapshotStore
	at string
}

const (
	stopInTheState   = "in the middle of the state"
	stopBeforeItsEnd = "before the snapshot has its name"
	stopAfterIt      = "after the snapshot"
)

func (s stoppingSnapshots) Create(version hraft.SnapshotVersion, index, term uint64, members hraft.Configuration, at uint64, trans hraft.Transport) (hraft.SnapshotSink, error) {
	sink, err := s.SnapshotStore.Create(version, index, term, members, at, trans)
	return stoppingSink{SnapshotSink: sink, at: s.at}, err
}

type stoppingSink struct {
	hraft.SnapshotSink
	at string
}

func (s stoppingSink) Write(p []byte) (int, error) {
	if s.at == stopInTheState {
		n, _ := s.SnapshotSink.Write(p[:len(p)/2])
		return n, errStopped
	}
	return s.SnapshotSink.Write(p)
}

func (s stoppingSink) Cancel() error { return nil }

func (s stoppingSink) Close() error {
	if s.at == stopAfterIt {
		return errors.Join(s.SnapshotSink.Close(), errStopped)
	}
	return errStopped
}

// The first start can end at any point. The next one begins again with the state
// that the store has by then, and nothing of the attempt is left.
func TestAGroupIsFormedAgainAfterAnInterruptedStart(t *testing.T) {
	for _, at := range []string{stopInTheState, stopBeforeItsEnd, stopAfterIt} {
		t.Run(at, func(t *testing.T) {
			network := &memoryNetwork{}
			first := memberAt(t, network, 1, 1)
			first.restore(t, written(60))
			first.edit(t, func(files *storeopen.Store) error {
				snapshots, err := newSnapshotStore(snapshotDirName(first.cfg.Path), 1, slog.Default())
				if err != nil {
					return err
				}
				d := &DB{pebble: files.DB(), cfg: first.cfg, fsm: newFSM(walsync.NewWriter(files.DB(), false))}
				if err := d.formGroup(stoppingSnapshots{SnapshotStore: snapshots, at: at}, captured); !errors.Is(err, errStopped) {
					return fmt.Errorf("the group was formed: %w", err)
				}
				return nil
			})
			if left := first.snapshotNames(t); len(left) != 1 || strings.HasSuffix(left[0], snapshotTmpSuffix) == (at == stopAfterIt) {
				t.Fatalf("the attempt left the snapshots %v", left)
			}
			if !first.waits(t) {
				t.Fatal("the store counts as a member")
			}

			// It serves without Raft for a while.
			first.edit(t, func(files *storeopen.Store) error {
				b := files.DB().NewBatch()
				return errors.Join(numbered(b, 61), b.Commit(pebbledb.Sync), b.Close())
			})
			first.start(t)
			if found := first.snapshotNames(t); len(found) != 1 || strings.HasSuffix(found[0], snapshotTmpSuffix) {
				t.Errorf("there are the snapshots %v", found)
			}
			leaderOf(t, []*raftVoter{first})
			added := memberAt(t, network, 2)
			added.start(t)
			added.add(t, first)
			added.awaitState(t, written(61))
			first.stop(t)
			if first.waits(t) {
				t.Error("the store still waits to enter a log")
			}
		})
	}
}

// Nothing is written when the node cannot be the beginning of a group.
func TestARestoredStateNeedsTheNodeThatFormsTheGroup(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(cfg *Config)
		says   string
	}{
		"a node that waits to be added":          {func(cfg *Config) { cfg.Bootstrap = false }, "raft.bootstrap"},
		"an address nobody can reach it at":      {func(cfg *Config) { cfg.PeerAddrs, cfg.BindAddr = nil, "[::]:7000" }, "raft.peers"},
		"an entry without an address of its own": {func(cfg *Config) { cfg.PeerAddrs = map[string]string{"n1": ":7000"} }, "raft.peers"},
	} {
		t.Run(name, func(t *testing.T) {
			v := memberAt(t, &memoryNetwork{}, 1, 1)
			v.restore(t, written(5))
			cfg := v.cfg
			tc.change(&cfg)
			v.edit(t, func(files *storeopen.Store) error {
				cfg.StoreMarks, cfg.StreamLayer = files.Marks(), v.network.join(cfg.BindAddr)
				_, err := OpenWithPebble(context.Background(), cfg, walsync.NewWriter(files.DB(), false))
				if err == nil || !strings.Contains(err.Error(), tc.says) || errors.As(err, new(*RestoredError)) == cfg.Bootstrap {
					t.Errorf("the start: %v, want an error that names %s", err, tc.says)
				}
				return nil
			})
			if found := v.snapshotNames(t); len(found) != 0 || !v.waits(t) {
				t.Errorf("the refused start has written the snapshots %v", found)
			}
			v.start(t)
			requireState(t, v.pebble, written(5), "after the settings were corrected")
		})
	}
}

func TestAStoreWithALogAndTheMarkOfARestoreIsRefused(t *testing.T) {
	v := memberAt(t, &memoryNetwork{}, 1, 1)
	v.restore(t, written(5))
	v.edit(t, func(files *storeopen.Store) error {
		return newStableStore(walsync.NewWriter(files.DB(), true)).SetUint64(currentTermKey, 7)
	})
	v.edit(t, func(files *storeopen.Store) error {
		cfg := v.cfg
		cfg.StoreMarks, cfg.StreamLayer = files.Marks(), v.network.join(cfg.BindAddr)
		if _, err := OpenWithPebble(context.Background(), cfg, walsync.NewWriter(files.DB(), false)); err == nil || !strings.Contains(err.Error(), "has a Raft log as well") {
			t.Errorf("the start: %v", err)
		}
		return nil
	})
}

func TestTheLogOfARestoredStateBeginsWhereNoOtherOneIs(t *testing.T) {
	now := time.Date(2026, 12, 25, 20, 0, 0, 0, time.UTC)
	micro := uint64(now.UnixMicro())
	for name, tc := range map[string]struct {
		now      time.Time
		captured datadir.Restored
		want     entryID
	}{
		"a node without Raft":    {now, datadir.Restored{}, entryID{index: micro, term: micro}},
		"a cluster":              {now, datadir.Restored{Index: 812, Term: 3}, entryID{index: micro, term: micro}},
		"a clock that is behind": {now, datadir.Restored{Index: micro + 5, Term: micro + 2}, entryID{index: micro + 6, term: micro + 3}},
		"a clock before 1970":    {time.Unix(-5, 0), datadir.Restored{Index: 812, Term: 3}, entryID{index: 813, term: 4}},
	} {
		if got := firstEntry(tc.now, tc.captured); got != tc.want {
			t.Errorf("%s: the log begins with %+v, want %+v", name, got, tc.want)
		}
	}
	if micro >= 1<<53 {
		t.Error("the position does not fit into a number of JSON")
	}
}

// Members of the old cluster that still run take the restored node for the one
// they knew under its address. They keep it from leading as long as they do, and
// neither side gets a write of the other.
func TestTheOldClusterAndARestoredNodeDoNotMix(t *testing.T) {
	network := &memoryNetwork{}
	old := make([]*raftVoter, 3)
	for i := range old {
		old[i] = memberAt(t, network, i+1, 1, 2, 3)
		old[i].start(t)
	}
	write(t, old, 1, 100)
	old[0].stop(t)

	restored := memberAt(t, network, 1, 1)
	restored.restore(t, written(100))
	restored.start(t)
	rest := old[1:]
	wait.Until(t, wait.DefaultTimeout, "the restored node to hear from the old cluster", func() bool {
		id, _ := restored.LeaderInfo()
		return id == "n2" || id == "n3"
	})
	write(t, rest, 101, 130)
	for _, v := range rest {
		v.awaitState(t, written(130))
	}
	requireState(t, restored.pebble, written(100), "with the old cluster around")
	if applied, _ := restored.sinceStart(); len(applied) != 0 {
		t.Fatalf("the restored node has applied the entries %v of the old cluster", applied)
	}
	for _, v := range rest {
		v.stop(t)
	}

	// Without them it goes on by itself.
	leaderOf(t, []*raftVoter{restored})
	b := restored.Batch()
	if err := errors.Join(b.Set([]byte("codeq/new"), []byte("1"), nil), restored.Replicate(b.Repr()), b.Close()); err != nil {
		t.Fatal(err)
	}
	want := maps.Clone(written(100))
	want["codeq/new"] = "1"
	requireState(t, restored.pebble, want, "on its own")
	for i, v := range slices.Clone(rest) {
		v.start(t)
		if _, mixed := dump(t, v.pebble)["codeq/new"]; mixed {
			t.Errorf("member %d of the old cluster has a write of the new one", i+2)
		}
	}
}
