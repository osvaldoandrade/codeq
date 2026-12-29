package raft

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/storage/storeopen"
	"github.com/osvaldoandrade/codeq/internal/storage/walsync"
	"github.com/osvaldoandrade/codeq/internal/testutil/hold"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
)

// raftVoter is one voter with Raft running, which a test can stop and start
// again on the same directory and address. The store is opened first and Raft
// attached to it, as the server does.
type raftVoter struct {
	*DB
	cfg     Config
	network *memoryNetwork
	disk    vfs.FS // of the store; nil is the one of the machine
	files   *storeopen.Store
	// idle, when set, runs once on the open store before the group opens.
	idle func(cfg Config, w *walsync.Writer) error
	// apply holds the state machine back while it is closed.
	apply hold.Gate

	mu sync.Mutex
	// applied lists the entries the state machine wrote since the last start.
	applied []uint64
	// seen holds what a reader finds in the store before each of them: with
	// the state after the last one, every state a read can return.
	seen []int
}

func (v *raftVoter) start(t *testing.T) {
	t.Helper()
	var err error
	if v.files, err = storeopen.Open(v.statePath(), &pebbledb.Options{FS: v.disk, Logger: quiet{}}); err != nil {
		t.Fatalf("open the store of %s: %v", v.cfg.SelfID, err)
	}
	db := v.files.DB()
	v.applied, v.seen = nil, nil
	v.cfg.StoreMarks = v.files.Marks()
	v.cfg.StreamLayer = v.network.join(v.cfg.BindAddr)
	v.cfg.BeforeApply = func(index uint64) {
		v.apply.Wait()
		now := counter(db)
		v.mu.Lock()
		defer v.mu.Unlock()
		v.applied = append(v.applied, index)
		v.seen = append(v.seen, now)
	}
	w := walsync.NewWriter(db, v.cfg.FsyncOnCommit)
	if idle := v.idle; idle != nil {
		v.idle = nil
		if err := idle(v.cfg, w); err != nil {
			t.Fatalf("before the start of %s: %v", v.cfg.SelfID, err)
		}
	}
	if v.DB, err = OpenWithPebble(context.Background(), v.cfg, w); err != nil {
		t.Fatalf("start %s: %v", v.cfg.SelfID, err)
	}
}

func (v *raftVoter) stop(t *testing.T) {
	t.Helper()
	if v.DB == nil {
		return
	}
	if err := errors.Join(v.Close(), v.files.Close()); err != nil {
		t.Fatalf("stop %s: %v", v.cfg.SelfID, err)
	}
	v.DB = nil
}

func (v *raftVoter) statePath() string { return filepath.Join(v.cfg.Path, "state") }

// sinceStart returns the entries applied since the last start and what a
// reader found before each of them.
func (v *raftVoter) sinceStart() (applied []uint64, seen []int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return slices.Clone(v.applied), slices.Clone(v.seen)
}

// lastApplied is the last entry the voter applied since its start.
func (v *raftVoter) lastApplied(t *testing.T) uint64 {
	t.Helper()
	applied, _ := v.sinceStart()
	if len(applied) == 0 {
		t.Fatalf("%s applied nothing since its start", v.cfg.SelfID)
	}
	return applied[len(applied)-1]
}

// startVoters starts a group of n voters, and waits until all of them follow a leader.
// A majority elects one, and confirms writes, before the last voter has begun. A test
// that takes away one of that majority would leave a leader that has reached nobody.
func startVoters(t *testing.T, n int, durable bool) []*raftVoter {
	t.Helper()
	timeout := 200 // ms, enough for an election on a busy machine
	if n == 1 {
		timeout = 50 // nobody to compete with
	}
	peers, network := map[string]string{}, &memoryNetwork{}
	for i := range n {
		peers[fmt.Sprintf("n%d", i+1)] = fmt.Sprintf("voter-%d", i+1)
	}
	voters := make([]*raftVoter, n)
	for i := range voters {
		id := fmt.Sprintf("n%d", i+1)
		voters[i] = &raftVoter{network: network, cfg: Config{
			Path: t.TempDir(), FsyncOnCommit: durable, SelfID: id, BindAddr: peers[id], PeerAddrs: peers, Bootstrap: true,
			HeartbeatMS: timeout, ElectionMS: timeout, LeaderLeaseMS: timeout / 2, CommitMS: 5, ApplyTimeout: 10 * time.Second,
		}}
		t.Cleanup(func() { voters[i].stop(t) })
		voters[i].start(t)
	}
	for _, v := range voters {
		wait.Until(t, wait.DefaultTimeout, v.cfg.SelfID+" to follow a leader", func() bool {
			leader, _ := v.LeaderInfo()
			return leader != ""
		})
	}
	return voters
}

// leaderOf waits until one of the running voters leads.
func leaderOf(t *testing.T, voters []*raftVoter) *raftVoter {
	t.Helper()
	var leader *raftVoter
	wait.Until(t, wait.DefaultTimeout, "a leader", func() bool {
		i := slices.IndexFunc(voters, (*raftVoter).leads)
		if i >= 0 {
			leader = voters[i]
		}
		return i >= 0
	})
	return leader
}

func (v *raftVoter) leads() bool { return v.DB != nil && v.IsLeader() }

// write commits one entry per number, in order, through whichever voter leads.
// When the leadership is lost under a write, the write is made again and may
// be in the log twice, before the next.
func write(t *testing.T, voters []*raftVoter, from, to int) {
	t.Helper()
	for i := from; i <= to; i++ {
		wait.Until(t, wait.DefaultTimeout, fmt.Sprintf("write %d", i), func() bool {
			return slices.ContainsFunc(voters, func(v *raftVoter) bool {
				if !v.leads() {
					return false
				}
				b := v.Batch()
				defer b.Close()
				return errors.Join(numbered(b, i), v.Replicate(b.Repr())) == nil
			})
		})
	}
}

// numbered puts write i into the batch: a counter every write overwrites, a
// key the write leaves for a while, which shows a state that went back, and
// one it leaves for good, which shows a write that was lost.
func numbered(b pebbledb.Writer, i int) error {
	return errors.Join(
		b.Set(fmt.Appendf(nil, "codeq/own/%04d", i), strconv.AppendInt(nil, int64(i), 10), nil),
		b.Set(fmt.Appendf(nil, "codeq/trace/%04d", i), strconv.AppendInt(nil, int64(i), 10), nil),
		b.Set([]byte("codeq/counter"), strconv.AppendInt(nil, int64(i), 10), nil),
		b.Delete(fmt.Appendf(nil, "codeq/own/%04d", i-50), nil),
	)
}

// counter is the last write a reader finds in the store, 0 when none.
func counter(db pebbledb.Reader) int {
	value, closer, err := db.Get([]byte("codeq/counter"))
	if err != nil {
		return 0
	}
	defer closer.Close()
	n, _ := strconv.Atoi(string(value))
	return n
}

// written is the state after write(1, n).
func written(n int) state {
	out := state{"codeq/counter": strconv.Itoa(n)}
	for i := 1; i <= n; i++ {
		out[fmt.Sprintf("codeq/trace/%04d", i)] = strconv.Itoa(i)
		if i > n-50 {
			out[fmt.Sprintf("codeq/own/%04d", i)] = strconv.Itoa(i)
		}
	}
	return out
}

func (v *raftVoter) awaitState(t *testing.T, want state) {
	t.Helper()
	if !wait.Poll(wait.DefaultTimeout, func() bool { return maps.Equal(dump(t, v.pebble), want) }) {
		requireState(t, v.pebble, want, v.cfg.SelfID)
	}
}

// A voter that stops and starts has its whole state before Raft has done
// anything, and leads without applying a single entry again, with a snapshot
// and without one.
func TestRestartAppliesNothingAgain(t *testing.T) {
	for _, withSnapshot := range []bool{false, true} {
		t.Run(fmt.Sprintf("snapshot=%v", withSnapshot), func(t *testing.T) {
			voters := startVoters(t, 1, false)
			v := voters[0]
			if v.StartPoint() != (StartPoint{}) {
				t.Fatalf("a new voter started at %+v", v.StartPoint())
			}
			write(t, voters, 1, 60)
			if withSnapshot {
				if err := v.raft.Snapshot().Error(); err != nil {
					t.Fatal(err)
				}
			}
			write(t, voters, 61, 120)
			last := v.lastApplied(t)
			v.stop(t)

			v.start(t)
			requireState(t, v.pebble, written(120), "at the start")
			if at := v.StartPoint(); at.Resumed != last || (at.Snapshot != 0) != withSnapshot || at.Replay != "" {
				t.Fatalf("started at %+v, want entry %d", at, last)
			}
			leaderOf(t, voters)
			if err := v.Barrier(context.Background()); err != nil {
				t.Fatalf("a leader that has applied everything is not ready: %v", err)
			}
			if again, _ := v.sinceStart(); len(again) != 0 {
				t.Fatalf("entries %v were applied again", again)
			}
			write(t, voters, 121, 130)
			if applied, _ := v.sinceStart(); len(applied) != 10 || applied[0] <= last {
				t.Fatalf("entries %v applied for 10 writes after entry %d", applied, last)
			}
			requireState(t, v.pebble, written(130), "after new writes")
		})
	}
}

// oldVoter runs the state machine of an older release under Raft: no record,
// a replay on every start. After keep entries it drops the rest, as if the
// process had been killed at that point of the replay.
type oldVoter struct {
	oldBuild
	mu      sync.Mutex
	applied int
	keep    int
}

func (o *oldVoter) Apply(entry *hraft.Log) any {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !hasWrites(entry) || o.applied == o.keep {
		return nil
	}
	o.applied++
	b := o.db.NewBatch()
	defer b.Close()
	return errors.Join(b.SetRepr(append([]byte(nil), entry.Data...)), b.Commit(pebbledb.NoSync))
}

func (o *oldVoter) Snapshot() (hraft.FSMSnapshot, error) {
	return &fsmSnapshot{snap: o.db.NewSnapshot()}, nil
}

func (o *oldVoter) Restore(rc io.ReadCloser) error {
	defer rc.Close()
	return restoreInto(o.db, rc)
}

// runOldRelease runs the voter's directory with an older release until fn
// returns: Pebble opened directly, the same log, stable and snapshot stores,
// and Raft restoring the snapshot on start.
func (v *raftVoter) runOldRelease(t *testing.T, keep int, fn func(o *oldVoter, r *hraft.Raft)) {
	t.Helper()
	db, err := pebbledb.Open(v.statePath(), &pebbledb.Options{Logger: quiet{}})
	if err != nil {
		t.Fatal(err)
	}
	snaps, err := newSnapshotStore(snapshotDirName(v.cfg.Path), v.cfg.snapshotRetain(), slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	trans := hraft.NewNetworkTransport(v.network.join(v.cfg.BindAddr), 3, time.Second, io.Discard)
	cfg := hraft.DefaultConfig()
	cfg.LocalID = hraft.ServerID(v.cfg.SelfID)
	cfg.HeartbeatTimeout, cfg.ElectionTimeout, cfg.LeaderLeaseTimeout = v.cfg.heartbeat(), v.cfg.election(), v.cfg.leaderLease()
	cfg.LogOutput = io.Discard
	o := &oldVoter{oldBuild: oldBuild{db}, keep: keep}
	w := walsync.NewWriter(db, false)
	r, err := hraft.NewRaft(cfg, o, newLogStore(w), newStableStore(w), snaps, trans)
	if err != nil {
		t.Fatal(err)
	}
	fn(o, r)
	if err := errors.Join(r.Shutdown().Error(), trans.Close(), db.Close()); err != nil {
		t.Fatal(err)
	}
}

// TestRollbackWithRaftRunning takes one directory through the releases an
// operator may run over it: this build, an older one killed somewhere in its
// replay, this build, the older one long enough to write, and this build again.
// Nothing a client was told is written may be missing at the end of any step.
func TestRollbackWithRaftRunning(t *testing.T) {
	for _, tc := range []struct {
		withSnapshot, durable bool
		keep                  int // entries the older release applies before it is killed
	}{
		{withSnapshot: true, keep: 0},
		{withSnapshot: true, keep: 25},
		{withSnapshot: false, keep: 70},
		{withSnapshot: true, durable: true, keep: 40},
		{withSnapshot: false, durable: true, keep: 10},
	} {
		t.Run(fmt.Sprintf("snapshot=%v,fsyncOnCommit=%v,keep=%d", tc.withSnapshot, tc.durable, tc.keep), func(t *testing.T) {
			t.Parallel()
			voters := startVoters(t, 1, tc.durable)
			v := voters[0]
			write(t, voters, 1, 40)
			if tc.withSnapshot {
				if err := v.raft.Snapshot().Error(); err != nil {
					t.Fatal(err)
				}
			}
			write(t, voters, 41, 100)
			v.stop(t)

			v.runOldRelease(t, tc.keep, func(o *oldVoter, _ *hraft.Raft) {
				wait.Until(t, wait.DefaultTimeout, "the old release to be stopped in its replay", func() bool {
					o.mu.Lock()
					defer o.mu.Unlock()
					return o.applied == tc.keep
				})
				if maps.Equal(dump(t, o.db), written(100)) {
					t.Fatal("the old release left the store as it was; the test proves nothing")
				}
			})

			v.start(t)
			if at := v.StartPoint(); at.Resumed != 0 || at.Replay != replayReopened {
				t.Fatalf("started at %+v after another release ran", at)
			}
			leaderOf(t, voters)
			if err := v.Barrier(context.Background()); err != nil {
				t.Fatal(err)
			}
			requireState(t, v.pebble, written(100), "after coming forward")
			write(t, voters, 101, 110)
			v.stop(t)

			v.runOldRelease(t, -1, func(o *oldVoter, r *hraft.Raft) {
				wait.Until(t, wait.DefaultTimeout, "the old release to lead", func() bool { return r.State() == hraft.Leader })
				for i := 111; i <= 120; i++ {
					b := o.db.NewBatch()
					err := numbered(b, i)
					if err := errors.Join(err, r.Apply(slices.Clone(b.Repr()), time.Second).Error(), b.Close()); err != nil {
						t.Fatal(err)
					}
				}
				requireState(t, o.db, written(120), "in the old release")
			})

			v.start(t)
			leaderOf(t, voters)
			if err := v.Barrier(context.Background()); err != nil {
				t.Fatal(err)
			}
			requireState(t, v.pebble, written(120), "after coming forward again")
			v.stop(t)
			v.start(t)
			if at := v.StartPoint(); at.Resumed == 0 {
				t.Fatalf("started at %+v after a run of this build", at)
			}
			requireState(t, v.pebble, written(120), "after a restart of this build")
		})
	}
}

// A voter with a long log is restarted and made the leader at once. What it
// applies before it is ready to serve is what was written while it was down,
// however long its log is.
func TestRestartedVoterLeadsWithoutApplyingItsLog(t *testing.T) {
	voters := startVoters(t, 3, false)
	back := voters[0]
	write(t, voters, 1, 400)
	back.awaitState(t, written(400))
	held := back.lastApplied(t)
	back.stop(t)
	write(t, voters, 401, 410)

	back.start(t)
	if at := back.StartPoint(); at.Resumed != held {
		t.Fatalf("started at %+v, the store holds entry %d", at, held)
	}
	// It may win an election by itself on its way back; otherwise whoever
	// leads hands the leadership over.
	wait.Until(t, wait.DefaultTimeout, "the restarted voter to lead", func() bool {
		if back.IsLeader() {
			return true
		}
		_ = leaderOf(t, voters).raft.LeadershipTransferToServer(hraft.ServerID(back.cfg.SelfID), hraft.ServerAddress(back.cfg.BindAddr)).Error()
		return false
	})
	if err := back.Barrier(context.Background()); err != nil {
		t.Fatalf("the restarted voter is not ready to lead: %v", err)
	}
	applied, _ := back.sinceStart()
	if missed := back.raft.LastIndex() - held; len(applied) < 10 || uint64(len(applied)) > missed || applied[0] <= held {
		t.Fatalf("entries %v applied since the restart; the voter had %d and missed the %d after it", applied, held, missed)
	}
	requireState(t, back.pebble, written(410), "as the leader")
	write(t, voters, 411, 420)
	for _, v := range voters {
		v.awaitState(t, written(420))
	}
}

// The leader can have a voter cut its log while NewRaft has not returned yet. A
// cut of entries the state does not hold leaves the record alone, however early
// it comes, so the next start resumes.
func TestLogCutDuringTheStartKeepsTheRecord(t *testing.T) {
	voters := startVoters(t, 1, false)
	v := voters[0]
	write(t, voters, 1, 20)
	last := v.lastApplied(t)

	early, cut := &DB{raft: v.raft, fsm: v.fsm, started: make(chan struct{})}, make(chan error, 1)
	go func() { cut <- early.cutOnceStarted(last + 1) }()
	select {
	case err := <-cut:
		t.Fatalf("the log was cut (%v) before anybody could know what Raft had handed over", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(early.started)
	if err := <-cut; err != nil {
		t.Fatal(err)
	}
	v.stop(t)
	v.start(t)
	if at := v.StartPoint(); at.Resumed != last {
		t.Fatalf("started at %+v, want entry %d", at, last)
	}
}

// While a voter restarts, its reads never show a state older than the one it
// had before.
func TestReadsNeverGoBackAcrossARestart(t *testing.T) {
	voters := startVoters(t, 3, false)
	v := voters[1]
	write(t, voters, 1, 200)
	v.awaitState(t, written(200))
	for done := 200; done < 260; done += 20 {
		held := v.lastApplied(t)
		v.stop(t)
		write(t, voters, done+1, done+20)
		v.start(t)
		if now := counter(v.pebble); now < done {
			t.Fatalf("the voter came up with write %d, it had %d before", now, done)
		}
		v.awaitState(t, written(done+20))
		applied, seen := v.sinceStart()
		if applied[0] <= held {
			t.Fatalf("entry %d was applied again, the voter had %d", applied[0], held)
		}
		if seen[0] != done || !slices.IsSorted(seen) {
			t.Fatalf("readers saw the writes %v after the restart, the voter had %d before", seen, done)
		}
	}
}

// reopened has another build open the store of a voter that is stopped, so the next
// start applies the log again.
func (v *raftVoter) reopened(t *testing.T) {
	t.Helper()
	db, err := pebbledb.Open(v.statePath(), &pebbledb.Options{FS: v.disk, Logger: quiet{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

// A voter that applies its log again has every state in its store once more that it had
// before, and answers no read from one of them. That does not depend on whether it
// follows, leads, or has a snapshot to begin with, and it ends without a new write.
func TestReadsNeverGoBackWhileTheLogIsAppliedAgain(t *testing.T) {
	for _, group := range []int{3, 1} {
		for _, withSnapshot := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d voters, snapshot=%v", group, withSnapshot), func(t *testing.T) {
				voters := startVoters(t, group, false)
				v := voters[group/2]
				write(t, voters, 1, 80)
				v.awaitState(t, written(80))
				if withSnapshot {
					if err := v.raft.Snapshot().Error(); err != nil {
						t.Fatal(err)
					}
				}
				write(t, voters, 81, 200)
				v.awaitState(t, written(200))
				v.stop(t)
				v.reopened(t)

				v.apply.Close()
				t.Cleanup(v.apply.Open)
				v.start(t)
				if at := v.StartPoint(); at.Replay != replayReopened {
					t.Fatalf("started at %+v, want a replay", at)
				}
				var refused, past int
				read := func() bool {
					before, err := v.View()
					now := counter(v.pebble)
					if now < 200 {
						past++
					}
					if err != nil {
						refused++
						if unfinished := (*UnfinishedError)(nil); !errors.As(err, &unfinished) || !unfinished.Replaying {
							t.Fatalf("a read is refused with %v", err)
						}
						return false
					}
					if after, err := v.View(); err == nil && after == before && now < 200 {
						t.Fatalf("a read found write %d, and the voter had 200", now)
					}
					return true
				}
				wait.Until(t, wait.DefaultTimeout, "the first entry to be applied again", func() bool { return !read() && v.apply.Waiting() == 1 })
				v.apply.Open()
				wait.Until(t, wait.DefaultTimeout, "the voter to answer reads", read)
				if refused == 0 || withSnapshot && past == 0 {
					t.Errorf("%d reads were refused, and %d found an old state; the test proves nothing", refused, past)
				}
				v.awaitState(t, written(200))

				// The next start has nothing to apply again.
				v.stop(t)
				v.start(t)
				if _, err := v.View(); err != nil || v.StartPoint().Resumed == 0 {
					t.Errorf("started at %+v: %v", v.StartPoint(), err)
				}
			})
		}
	}
}

// Without fsyncOnCommit a power failure takes the end of what a node had
// written. Here two of three nodes lose their last entries, which the group
// had committed and all three had applied. They elect a leader and go on
// without them. The third node kept everything and comes back last: it
// resumes from a state that holds writes the group no longer has. It must end
// with the state of the others, which means it neither keeps those writes nor
// skips the ones that took their places in the log.
func TestVoterThatKeptLostEntriesFollowsTheGroup(t *testing.T) {
	for _, withSnapshot := range []bool{false, true} {
		t.Run(fmt.Sprintf("snapshot=%v", withSnapshot), func(t *testing.T) {
			voters := startVoters(t, 3, false)
			lossy, kept := voters[:2], voters[2]
			write(t, voters, 1, 60)
			for _, v := range voters {
				v.awaitState(t, written(60))
			}
			if withSnapshot {
				if err := kept.raft.Snapshot().Error(); err != nil {
					t.Fatal(err)
				}
			}
			// What the two nodes have on disk when power goes.
			onDisk := map[*raftVoter]string{}
			for _, v := range lossy {
				onDisk[v] = filepath.Join(t.TempDir(), "state")
				if err := v.pebble.Checkpoint(onDisk[v], pebbledb.WithFlushedWAL()); err != nil {
					t.Fatal(err)
				}
			}
			write(t, voters, 61, 100)
			for _, v := range voters {
				v.awaitState(t, written(100))
			}
			for _, v := range voters {
				v.stop(t)
			}
			for v, state := range onDisk {
				if err := errors.Join(os.RemoveAll(v.statePath()), os.Rename(state, v.statePath())); err != nil {
					t.Fatal(err)
				}
				v.start(t)
				requireState(t, v.pebble, written(60), v.cfg.SelfID+" after the power failure")
			}
			write(t, lossy, 201, 215)

			kept.start(t)
			if at := kept.StartPoint(); at.Resumed == 0 {
				t.Fatalf("started at %+v; the test needs a node that trusts its store", at)
			}
			write(t, lossy, 216, 220)
			want := dump(t, leaderOf(t, voters).pebble)
			if want["codeq/counter"] != "220" || want["codeq/trace/0099"] != "" {
				t.Fatalf("the group went on with %v", want)
			}
			for _, v := range voters {
				v.awaitState(t, want)
			}

			// The state it built is recorded, and it goes on from there.
			kept.stop(t)
			kept.start(t)
			if at := kept.StartPoint(); at.Resumed == 0 {
				t.Fatalf("started at %+v after the state was built again", at)
			}
			requireState(t, kept.pebble, want, "after another restart")
		})
	}
}
