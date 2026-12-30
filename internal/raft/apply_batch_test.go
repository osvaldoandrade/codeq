package raft

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/cockroachdb/pebble/vfs/errorfs"
	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/storage/statestream"
	"github.com/osvaldoandrade/codeq/internal/storage/walsync"
)

// Raft hands the state machine the entries that were committed together. The
// tests in this file are about what they share, which is a commit, and about
// everything else, which must be as if each had its own.

// random appends n entries that write to a few keys, so that most writes meet
// an earlier one: values, deletes and deletes of a range. Now and then a value
// is large, or an entry has no writes.
func (h history) random(rng *rand.Rand, term uint64, n int) history {
	key := func(i int) []byte { return fmt.Appendf(nil, "codeq/k/%02d", i) }
	out := slices.Clone(h)
	for range n {
		entry := &hraft.Log{Index: uint64(len(out) + 1), Term: term, Type: hraft.LogCommand}
		out = append(out, entry)
		switch rng.IntN(12) {
		case 0:
			entry.Type = hraft.LogNoop
			continue
		case 1:
			continue // a command without data
		}
		b := new(pebbledb.Batch)
		for op := range 1 + rng.IntN(6) {
			switch at := rng.IntN(16); rng.IntN(5) {
			case 0:
				_ = b.Delete(key(at), nil)
			case 1:
				_ = b.DeleteRange(key(at), key(at+1+rng.IntN(6)), nil)
			default:
				pad := 0
				if rng.IntN(40) == 0 {
					pad = rng.IntN(maxApplyBytes)
				}
				_ = b.Set(key(at), fmt.Appendf(bytes.Repeat([]byte{'.'}, pad), "%d@%d/%d", entry.Index, term, op), nil)
			}
		}
		entry.Data = bytes.Clone(b.Repr())
	}
	return out
}

// singleCommits is a store that applies a log with a commit for each entry.
type singleCommits struct {
	db *pebbledb.DB
	at uint64
}

// after returns the state after entry index of h. A caller that has replaced
// a part of the log, or goes back in it, sets at to 0 first.
func (s *singleCommits) after(t *testing.T, h history, index uint64) state {
	t.Helper()
	if s.at == 0 {
		if err := s.db.DeleteRange([]byte(statestream.Prefix), []byte(statestream.End), pebbledb.NoSync); err != nil {
			t.Fatal(err)
		}
	}
	unrecorded{s.db}.apply(t, h[s.at:index]...)
	s.at = index
	return dump(t, s.db)
}

// A voter that applies any number of entries at once has the state, and the
// record of it, of a store that commits each of them by itself. Its log grows
// and has its end replaced, it takes snapshots and restarts, and then gets
// entries again that it holds, together with new ones.
func TestEntriesTogetherLeadWhereEachAloneDoes(t *testing.T) {
	resumedInside := 0
	for seed := range uint64(30) {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			rng := rand.New(rand.NewPCG(seed, 903))
			db, err := pebbledb.Open("single", &pebbledb.Options{FS: vfs.NewMem(), Logger: quiet{}})
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			single := &singleCommits{db: db}
			n := newDiskNode(t, false)
			term := uint64(1)
			h := history{}.random(rng, term, 20)
			n.append(t, h...)

			for step := range 40 {
				did := "nothing else"
				switch rng.IntN(8) {
				case 0:
					did = "a restart"
					n.reopen(t)
					n.begin(t)
					single.at = 0
				case 1:
					if n.fsm.resume.index == 0 && n.handed > n.at.Snapshot {
						did = "a snapshot"
						n.snapshot(t, h[n.handed-1].Term)
						n.at.Snapshot = n.handed
					}
				case 2: // a new leader has other entries than the last ones here
					if from := max(n.handed, n.at.Snapshot); from < uint64(len(h)) {
						from += rng.Uint64N(uint64(len(h)) - from)
						did = fmt.Sprintf("a cut after entry %d", from)
						term++
						h = h[:from].random(rng, term, 1+rng.IntN(30))
						n.append(t, h[from:]...)
						single.at = 0
					}
				default:
					last := len(h)
					h = h.random(rng, term, rng.IntN(40))
					n.append(t, h[last:]...)
				}
				n.together = 1 + rng.IntN(64)
				before := n.fsm.resume.index
				n.commit(t, n.handed+rng.Uint64N(uint64(len(h))-n.handed+1))
				if before != 0 && n.fsm.resume.index == 0 && n.handed > before {
					resumedInside++
				}

				// Until Raft has handed over what the store held, it holds more.
				at := max(n.handed, n.fsm.resume.index)
				when := fmt.Sprintf("step %d: %s, then entries up to %d, %d at once", step, did, n.handed, n.together)
				requireState(t, n.store.DB(), single.after(t, h, at), when)
				switch r, ok := n.record(t); {
				case ok && r.last != h.id(h.lastWrite(at)):
					t.Fatalf("%s: record %+v, want entry %d", when, r, h.lastWrite(at))
				case !ok && len(n.applied) > 0:
					t.Fatalf("%s: no record after entries %v", when, n.applied)
				}
			}
			n.close(t)
		})
	}
	if resumedInside == 0 {
		t.Error("no run went on from the record in the middle of entries handed over together")
	}
}

// id names an entry of the history; 0 is none.
func (h history) id(index uint64) entryID {
	if index == 0 {
		return entryID{}
	}
	return entryID{index: index, term: h[index-1].Term}
}

// Any number of entries that Raft hands over at once wait for one sync of the
// write-ahead log.
func TestEntriesTogetherShareASync(t *testing.T) {
	var syncs atomic.Int64
	fs := errorfs.Wrap(vfs.NewMem(), errorfs.InjectorFunc(func(op errorfs.Op, path string) error {
		if op == errorfs.OpFileSync && strings.HasSuffix(path, ".log") {
			syncs.Add(1)
		}
		return nil
	}))
	n := &diskNode{fs: syncCountingFS{fs}, durable: true, snaps: &memSnapshots{}}
	n.open(t)
	h := history{}.extend(1, 65)
	n.append(t, h...)
	for _, index := range []uint64{1, 65} {
		before := syncs.Load()
		n.commit(t, index)
		if got := syncs.Load() - before; got != 1 {
			t.Errorf("%d syncs to apply the entries up to %d, want 1", got, index)
		}
	}
	requireState(t, n.store.DB(), h.after(t, 65), "applied together")
	n.close(t)
}

// Entries share a commit up to a size. A larger one has its own.
func TestEntriesShareACommitUpToASize(t *testing.T) {
	const kib = 1 << 10
	for name, c := range map[string]struct {
		sizes []int
		want  []int // entries of each commit
	}{
		"as many as Raft has":      {slices.Repeat([]int{100}, 64), []int{64}},
		"more than fit":            {slices.Repeat([]int{400 * kib}, 5), []int{2, 2, 1}},
		"a large one between them": {[]int{100, 100, maxApplyBytes + 1, 100, 100}, []int{2, 1, 2}},
		"each of them large":       {slices.Repeat([]int{maxApplyBytes}, 3), []int{1, 1, 1}},
	} {
		t.Run(name, func(t *testing.T) {
			var h history
			for i, size := range c.sizes {
				h = append(h, &hraft.Log{Index: uint64(i + 1), Term: 1, Type: hraft.LogCommand, Data: entryBatch(uint64(i+1), 1, size)})
			}
			last := uint64(len(h))
			n := newDiskNode(t, false)
			var commits []int
			found := "nothing yet"
			n.fsm.beforeApply = func(uint64) {
				// Entries of one commit find the same state.
				if state := dump(t, n.store.DB())["codeq/last"]; state != found {
					found, commits = state, append(commits, 0)
				}
				commits[len(commits)-1]++
			}
			n.append(t, h...)
			n.commit(t, last)
			if !slices.Equal(commits, c.want) {
				t.Errorf("commits of %v entries, want %v", commits, c.want)
			}
			requireState(t, n.store.DB(), h.after(t, last), "applied together")

			// A state that is built again takes the same way.
			commits, found = nil, "nothing yet"
			n.fsm.mu.Lock()
			err := n.fsm.replay(last, last)
			n.fsm.mu.Unlock()
			if err != nil || !slices.Equal(commits, c.want) {
				t.Errorf("built again with commits of %v entries, error %v, want %v", commits, err, c.want)
			}
			requireState(t, n.store.DB(), h.after(t, last), "built again")
			n.close(t)
		})
	}
}

// An entry that cannot be read fails, and the ones around it do not. The
// record stops before it, as when each entry is applied by itself.
func TestAnEntryThatFailsAmongOthers(t *testing.T) {
	for _, at := range []int{0, 2, 5} { // the first one, one in the middle, the last one
		t.Run(fmt.Sprintf("entry %d of 6", at+1), func(t *testing.T) {
			together, h := ranNode(t, false, true)
			alone, _ := ranNode(t, false, true)
			entries := slices.Clone(h[20:26])
			broken := *entries[at]
			broken.Type, broken.Data = hraft.LogCommand, []byte("broken, but longer than a header")
			entries[at] = &broken

			responses := together.fsm.ApplyBatch(entries)
			if len(responses) != len(entries) {
				t.Fatalf("%d responses to %d entries", len(responses), len(entries))
			}
			for i, entry := range entries {
				single := alone.fsm.Apply(entry)
				if err, failed := responses[i].(error); failed != (i == at) || fmt.Sprint(responses[i]) != fmt.Sprint(single) {
					t.Errorf("entry %d of 6: %v, alone it is %v", i+1, err, single)
				}
			}
			requireState(t, together.store.DB(), dump(t, alone.store.DB()), "with a broken entry")
			got, _ := together.record(t)
			if want, _ := alone.record(t); got.last != want.last || got.last.index >= broken.Index {
				t.Errorf("the record is at %+v, want %+v", got.last, want.last)
			}
			if !slices.Equal(together.applied, alone.applied) {
				t.Errorf("entries %v were applied, want %v", together.applied, alone.applied)
			}
			alone.close(t)

			// The next start applies it, once it can be read.
			together.append(t, h[20:]...)
			together.reopen(t)
			together.begin(t)
			together.commit(t, 28)
			requireState(t, together.store.DB(), h.after(t, 28), "after the next start")
			together.close(t)
		})
	}
}

// A commit that fails is the outcome of every entry in it.
func TestAFailedCommitFailsAllItsEntries(t *testing.T) {
	fs := vfs.NewMem()
	for _, readOnly := range []bool{false, true} {
		db, err := pebbledb.Open(nodeDir, &pebbledb.Options{FS: fs, ReadOnly: readOnly, Logger: quiet{}})
		if err != nil {
			t.Fatal(err)
		}
		if !readOnly {
			_ = db.Close() // it only had to exist
			continue
		}
		f := newFSM(walsync.NewWriter(db, false))
		f.opener = 1
		f.recording.Store(true)
		f.applied = func([]byte) { t.Error("the hook heard of an entry that is not in the store") }
		responses := f.ApplyBatch(history{}.extend(1, 4))
		if len(responses) != 4 {
			t.Fatalf("%d responses to 4 entries", len(responses))
		}
		for i, response := range responses {
			if err, _ := response.(error); !errors.Is(err, pebbledb.ErrReadOnly) {
				t.Errorf("entry %d: %v, want %v", i+1, response, pebbledb.ErrReadOnly)
			}
		}
		if f.recording.Load() {
			t.Error("the next entry would be recorded although these are missing")
		}
		_ = db.Close()
	}
}

// The hooks hear of every entry that changes the state, in order: BeforeApply
// before the commit, Applied after it.
func TestHooksHearOfEachEntry(t *testing.T) {
	n := newDiskNode(t, false)
	h := history{}.extend(1, 8) // the fifth has no writes
	var heard []string
	n.fsm.beforeApply = func(index uint64) {
		heard = append(heard, fmt.Sprintf("before %d, last is %q", index, dump(t, n.store.DB())["codeq/last"]))
	}
	n.fsm.applied = func(writes []byte) {
		i := slices.IndexFunc(h, func(entry *hraft.Log) bool { return bytes.Equal(entry.Data, writes) })
		heard = append(heard, fmt.Sprintf("applied %d, last is %q", i+1, dump(t, n.store.DB())["codeq/last"]))
	}
	n.append(t, h...)
	n.commit(t, 3)
	n.commit(t, 8)
	want := []string{
		`before 1, last is ""`, `before 2, last is ""`, `before 3, last is ""`,
		`applied 1, last is "3@1"`, `applied 2, last is "3@1"`, `applied 3, last is "3@1"`,
		`before 4, last is "3@1"`, `before 6, last is "3@1"`, `before 7, last is "3@1"`, `before 8, last is "3@1"`,
		`applied 4, last is "8@1"`, `applied 6, last is "8@1"`, `applied 7, last is "8@1"`, `applied 8, last is "8@1"`,
	}
	if !slices.Equal(heard, want) {
		t.Errorf("the hooks heard\n%s\nwant\n%s", strings.Join(heard, "\n"), strings.Join(want, "\n"))
	}
	n.close(t)
}

// The guard judges its entry after the ones before it are applied. The ones
// after a refused value are not applied, in this call and in later ones.
func TestGuardJudgesAnEntryAmongOthers(t *testing.T) {
	db, inner := openFSMTestDB(t)
	var g recordingGuard
	kv := g.guard()
	accept := kv.Accept
	kv.Accept = func(value []byte) error {
		if string(value) == "two" && stored(t, db, "codeq/b") != "b" {
			t.Error("the guard was asked before the entries before its own were applied")
		}
		return accept(value)
	}
	guarded := newGuardedFSM(inner, *kv)
	plain := func(key string) *hraft.Log { return plainEntry(t, db, "codeq/"+key, key) }

	responses := guarded.ApplyBatch([]*hraft.Log{guardedEntry(t, db, "one"), plain("a"), nil, plain("b"), guardedEntry(t, db, "two"), plain("c")})
	if len(responses) != 6 || slices.ContainsFunc(responses, func(r any) bool { return r != nil }) {
		t.Fatalf("responses %v, want six without an error", responses)
	}
	responses = guarded.ApplyBatch([]*hraft.Log{plain("d"), guardedEntry(t, db, refusedValue), plain("e"), guardedEntry(t, db, "three")})
	if len(responses) != 4 || responses[0] != nil {
		t.Fatalf("responses %v, want four and the first without an error", responses)
	}
	for i, response := range responses[1:] {
		requireRefused(t, fmt.Sprintf("entry %d of the second call", i+2), response)
	}
	requireRefused(t, "a later call", guarded.ApplyBatch([]*hraft.Log{plain("f")})[0])

	want := state{guardTestKey: "two", "codeq/a": "a", "codeq/b": "b", "codeq/c": "c", "codeq/d": "d"}
	if got := dump(t, db); !maps.Equal(got, want) {
		t.Errorf("the state is %v, want %v", got, want)
	}
	if got := g.seen(); !slices.Equal(got, []string{"one", "two"}) || g.refusals() != 1 {
		t.Errorf("the guard was told of %q applied and %d refused", got, g.refusals())
	}
}

// slowDisk runs before in front of every sync of a write-ahead log.
type slowDisk struct {
	vfs.FS
	before func()
}

type slowLog struct {
	vfs.File
	before func()
}

func (f slowLog) Sync() error     { f.before(); return f.File.Sync() }
func (f slowLog) SyncData() error { f.before(); return f.File.SyncData() }

func (d slowDisk) file(f vfs.File, name string, err error) (vfs.File, error) {
	if err != nil || !strings.HasSuffix(name, ".log") {
		return f, err
	}
	return slowLog{f, d.before}, nil
}

func (d slowDisk) Create(name string) (vfs.File, error) {
	f, err := d.FS.Create(name)
	return d.file(f, name, err)
}

func (d slowDisk) ReuseForWrite(oldName, name string) (vfs.File, error) {
	f, err := d.FS.ReuseForWrite(oldName, name)
	return d.file(f, name, err)
}

// While fsyncOnCommit is turned on node by node, one node syncs every commit
// and the others do not yet.
// They are a majority without it, so its disk can take longer for a sync than
// they take to commit. It has to keep up all the same: when it is needed for a
// majority, the cluster stands still until it has caught up.
func TestAFollowerThatSyncsKeepsUpWithVotersThatDoNot(t *testing.T) {
	const writes, during = 600, 10 // writes of the others while its disk syncs once
	voters := startVoters(t, 3, false)
	write(t, voters, 1, 1)
	leader := leaderOf(t, voters)
	slow := voters[slices.IndexFunc(voters, func(v *raftVoter) bool { return v != leader })]
	slow.stop(t)

	var done, syncs atomic.Int64
	done.Store(writes) // so that nothing waits while it starts
	slow.cfg.FsyncOnCommit = true
	slow.disk = slowDisk{vfs.Default, func() {
		syncs.Add(1)
		for until := min(done.Load()+during, writes); done.Load() < until; {
			time.Sleep(time.Millisecond)
		}
	}}
	slow.start(t)
	syncs.Store(0)

	for i := 2; i <= writes; i++ {
		done.Store(int64(i - 1))
		write(t, voters, i, i)
	}
	done.Store(writes)
	slow.awaitState(t, written(writes))
	// It can sync once for every ten of these entries, and one sync for each
	// would leave it with most of them when the others are done.
	if n := syncs.Load(); n > writes/3 {
		t.Errorf("the follower took %d syncs for %d entries", n, writes)
	}
}

// Raft hands a voter that was away what it has missed in large parts, and the
// voter applies each part with one commit.
func TestAVoterThatWasAwayAppliesManyEntriesTogether(t *testing.T) {
	voters := startVoters(t, 3, false)
	back := voters[2]
	write(t, voters, 1, 20)
	back.awaitState(t, written(20))
	back.stop(t)
	write(t, voters, 21, 420)
	back.start(t)
	back.awaitState(t, written(420))
	applied, seen := back.sinceStart()
	if len(applied) < 400 {
		t.Fatalf("%d entries applied for 400 writes", len(applied))
	}
	// Entries of one commit find the same state before them.
	if commits := len(slices.Compact(seen)); commits > 40 {
		t.Errorf("%d commits for %d entries, want a tenth or fewer", commits, len(applied))
	}
	if err := leaderOf(t, voters).Barrier(context.Background()); err != nil {
		t.Fatal(err)
	}
}
