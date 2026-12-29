package raft

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"
	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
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
// nothing of Raft. The group begins in the term that its cluster would get now.
func (v *raftVoter) restore(t *testing.T, content state) {
	t.Helper()
	v.cfg.Since = membership.Begin(time.Now(), captured.Term).Since()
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

// add makes v a voter of a group that its first voter leads, and returns when all of them
// know each other. The entries that name the voters come after a snapshot, so the state can
// be complete before. A voter that stops then refuses the ones it does not know when it is
// back.
func (v *raftVoter) add(t *testing.T, group ...*raftVoter) {
	t.Helper()
	leader := group[0]
	err := leader.raft.AddVoter(hraft.ServerID(v.cfg.SelfID), hraft.ServerAddress(v.cfg.BindAddr), 0, wait.DefaultTimeout).Error()
	if err != nil {
		t.Fatalf("add %s: %v", v.cfg.SelfID, err)
	}
	for _, voter := range slices.Concat(group, []*raftVoter{v}) {
		voter.awaitVotes(t, votes(t, leader.DB))
	}
}

// The state of a backup is the beginning of a group. Whoever is added gets it,
// and the group goes on when the node it was restored on is gone.
func TestMembersOfARestoredNodeGetTheBackup(t *testing.T) {
	network := &memoryNetwork{}
	first := memberAt(t, network, 1, 1)
	first.restore(t, written(120))
	first.start(t)
	at := first.StartPoint()
	if at.BackupOf != captured.ClusterID || at.Resumed != at.Snapshot || at.Replay != "" || at.Resumed != first.cfg.Since {
		t.Fatalf("the node started at %+v, want it at %d", at, first.cfg.Since)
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
		added.add(t, group...)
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

// A shard that nobody has written to, before the backup or since, says that it holds
// its log, on the restored node and on one that is added (docs/observability.md).
func TestARestoredGroupWithoutAWriteLacksNothing(t *testing.T) {
	network := &memoryNetwork{}
	first, added := memberAt(t, network, 1, 1), memberAt(t, network, 2)
	first.restore(t, state{})
	first.start(t)
	leaderOf(t, []*raftVoter{first})
	added.start(t)
	added.add(t, first)
	for _, v := range []*raftVoter{first, added} {
		wait.Until(t, wait.DefaultTimeout, v.cfg.SelfID+" to say that it holds its log", func() bool {
			return v.GroupState().AppliedIndex > first.cfg.Since && v.caughtUp()
		})
	}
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
		"a cluster without a first term":         {func(cfg *Config) { cfg.Since = 0 }, "first term"},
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
		return newStableStore(walsync.NewWriter(files.DB(), true)).SetUint64(termKey, 7)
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

// The log begins behind the one of the old cluster, also when the clock of the node
// was so wrong that the term of its cluster is no time at all.
func TestTheLogOfARestoredStateBeginsBehindTheOldOne(t *testing.T) {
	v := memberAt(t, &memoryNetwork{}, 1, 1)
	v.restore(t, written(5))
	v.cfg.Since = captured.Term + 1
	v.start(t)
	leaderOf(t, []*raftVoter{v})
	if at := v.StartPoint(); at.Resumed != captured.Index+1 || v.LeadershipEpoch() <= captured.Term {
		t.Errorf("the log begins with entry %d and the node leads in term %d, and the backup is from entry %d of term %d", at.Resumed, v.LeadershipEpoch(), captured.Index, captured.Term)
	}
}

// Three of five members of the old cluster still run, or are back with their
// machines. They take the restored node, and one that was added to it, for those
// they knew under the same addresses. The two do not hear them: they go on without
// a break, and neither side gets anything of the other, by an entry of the log or
// by the snapshot that a leader sends when its log no longer begins with entry 1.
func TestTheOldClusterAndARestoredNodeDoNotMix(t *testing.T) {
	for name, wholeLog := range map[string]bool{"with its whole log": true, "with a snapshot": false} {
		t.Run(name, func(t *testing.T) {
			network := &memoryNetwork{}
			old := oldCluster(t, network, wholeLog)
			restored := memberAt(t, network, 1, 1)
			restored.restore(t, written(100))
			restored.start(t)
			leaderOf(t, []*raftVoter{restored})
			restored.requireUndisturbed(t, old, restored.cfg.Since)

			added := memberAt(t, network, 2)
			added.cfg.Waiting = true
			added.start(t)
			added.Admit(restored.LeadershipEpoch())
			// Without a vote, so that the lead does not change when it stops.
			if _, err := restored.AddNonvoter(testContext(t), added.cfg.SelfID, added.cfg.BindAddr, 0); err != nil {
				t.Fatal(err)
			}
			added.awaitState(t, dump(t, restored.pebble))
			if err := added.Arrive(); err != nil {
				t.Fatal(err)
			}
			added.requireUndisturbed(t, old, restored.cfg.Since)
			added.stop(t)
			added.cfg.Waiting, added.cfg.Since = false, restored.cfg.Since // what its directory says by now
			added.start(t)
			added.awaitState(t, dump(t, restored.pebble))
			added.requireUndisturbed(t, old, restored.cfg.Since)
			restored.requireUndisturbed(t, old, restored.cfg.Since)
		})
	}
}

// oldCluster returns the three members of a group of five that still run.
func oldCluster(t *testing.T, network *memoryNetwork, wholeLog bool) []*raftVoter {
	t.Helper()
	old := make([]*raftVoter, 5)
	for i := range old {
		old[i] = memberAt(t, network, i+1, 1, 2, 3, 4, 5)
		old[i].cfg.TrailingLogs = 1
		old[i].start(t)
	}
	write(t, old, 1, 100)
	for _, v := range old {
		v.awaitState(t, written(100))
		if wholeLog {
			continue
		}
		if err := v.Snapshot(); err != nil {
			t.Fatal(err)
		}
	}
	old[0].stop(t)
	old[1].stop(t)
	return old[2:]
}

// requireUndisturbed checks that a member of a restored group stays in it, with n1
// as the leader and in the term it is in, while the members of another group send
// it requests. They must not learn that term. since is the first one of the group.
func (v *raftVoter) requireUndisturbed(t *testing.T, others []*raftVoter, since uint64) {
	t.Helper()
	leaderOf(t, others)
	wait.Until(t, wait.DefaultTimeout, v.cfg.SelfID+" to know its leader", func() bool {
		id, _ := v.LeaderInfo()
		return id == "n1"
	})
	before, term := dump(t, v.pebble), v.Progress().Term
	v.awaitAsked(t, func() bool { return false })
	requireState(t, v.pebble, before, "with another group around")
	if id, _ := v.LeaderInfo(); id != "n1" || v.Progress().Term != term {
		t.Fatalf("%s follows %q in term %d, want n1 in term %d", v.cfg.SelfID, id, v.Progress().Term, term)
	}
	for _, other := range others {
		if at := other.Progress(); at.Term >= since {
			t.Fatalf("%s of the other group is in term %d, and this one began in term %d", other.cfg.SelfID, at.Term, since)
		}
	}
}

// A restored group loses two of its three members for good, goes on without them,
// and they come back. They are in the terms of a restored group as well.
func TestARestoredGroupDoesNotHearThoseItLost(t *testing.T) {
	network := &memoryNetwork{}
	voters := []*raftVoter{memberAt(t, network, 1, 1), memberAt(t, network, 2), memberAt(t, network, 3)}
	left, lost := voters[0], voters[1:]
	left.restore(t, written(20))
	history := membership.History{Began: left.cfg.Since}
	left.start(t)
	leaderOf(t, voters[:1])
	for i, v := range lost {
		v.cfg.Since = left.cfg.Since
		v.start(t)
		v.add(t, voters[:i+1]...)
		v.awaitState(t, written(20))
	}
	loseTheOthers(t, voters, left)
	left.stop(t)
	left.idle = left.goOnWith(left)
	history.Losses = []string{"n2", "n3"}
	left.cfg.Since = history.Since()
	left.start(t)
	write(t, []*raftVoter{left}, 21, 30)

	for _, v := range lost {
		v.start(t)
	}
	write(t, lost, 101, 120)
	left.requireUndisturbed(t, lost, history.Since())
	requireState(t, left.pebble, written(30), "after the lost have come back")
}
