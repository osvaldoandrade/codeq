package raft

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	pebbledb "github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/cockroachdb/pebble/vfs/errorfs"
	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/storage/statecopy"
	"github.com/osvaldoandrade/codeq/internal/storage/statestream"
	"github.com/osvaldoandrade/codeq/internal/storage/storeopen"
	"github.com/osvaldoandrade/codeq/internal/storage/walsync"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// The tests in this file drive what one voter keeps on disk (the log, the
// snapshots and the state) step by step, without Raft, so that they can stop
// at every step. resume_test.go repeats the main ones with Raft running.

const nodeDir = "store"

// history is a Raft log, entry 1 first, as the cluster agreed on it.
type history []*hraft.Log

// extend appends n entries of term. Each entry overwrites keys earlier ones
// wrote, deletes some, and leaves a key of its own for a while, so that the
// states after two different entries always differ. It also leaves one key for
// good, so that every state tells which entries it is made of: an entry that
// was lost, or came from another log, shows however much was written since.
// Every sixth entry carries no writes, like the ones Raft adds itself.
func (h history) extend(term uint64, n int) history { return h.extendBy(term, n, 0) }

// extendBy is extend with pad bytes of extra content per entry.
func (h history) extendBy(term uint64, n, pad int) history {
	out := slices.Clone(h)
	for range n {
		index := uint64(len(out) + 1)
		entry := &hraft.Log{Index: index, Term: term, Type: hraft.LogNoop}
		if index%6 != 5 {
			entry.Type, entry.Data = hraft.LogCommand, entryBatch(index, term, pad)
		}
		out = append(out, entry)
	}
	return out
}

func entryBatch(index, term uint64, pad int) []byte {
	b := new(pebbledb.Batch)
	value := fmt.Appendf(nil, "%d@%d", index, term)
	key := func(kind string, n uint64) []byte { return fmt.Appendf(nil, "codeq/%s/%04d", kind, n) }
	_ = b.Set([]byte("codeq/last"), value, nil)
	_ = b.Set(key("mod", index%5), value, nil)
	_ = b.Set(key("own", index), value, nil)
	_ = b.Set(key("trace", index), value, nil)
	_ = b.Set([]byte("codeq/pad"), append(bytes.Repeat([]byte{'.'}, pad), value...), nil)
	if index > 4 {
		_ = b.Delete(key("own", index-4), nil)
	}
	if index%4 == 0 {
		_ = b.Delete(key("mod", (index+2)%5), nil)
	}
	if index%7 == 0 {
		_ = b.DeleteRange(key("mod", 0), key("mod", 2), nil)
	}
	return bytes.Clone(b.Repr())
}

// state is the content of the replicated range.
type state map[string]string

// after returns the state a store has once it applied h up to and including
// entry index, computed on a store of its own.
func (h history) after(t *testing.T, index uint64) state {
	t.Helper()
	db, err := pebbledb.Open("model", &pebbledb.Options{FS: vfs.NewMem()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	oldBuild{db}.apply(t, h[:index]...)
	return dump(t, db)
}

func dump(t *testing.T, db pebbledb.Reader) state {
	t.Helper()
	it, err := db.NewIter(&pebbledb.IterOptions{LowerBound: []byte(statestream.Prefix), UpperBound: []byte(statestream.End)})
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	out := state{}
	for ok := it.First(); ok; ok = it.Next() {
		out[string(it.Key())] = strings.TrimLeft(string(it.Value()), ".")
	}
	if err := it.Error(); err != nil {
		t.Fatal(err)
	}
	return out
}

func requireState(t *testing.T, db pebbledb.Reader, want state, when string) {
	t.Helper()
	if got := dump(t, db); !maps.Equal(got, want) {
		t.Fatalf("%s: state\n %v\nwant\n %v", when, got, want)
	}
}

// oldBuild writes a store the way releases before v0.6.0 do: it opens Pebble
// directly, applies entries without a record and restores a snapshot over
// whatever is there (internal/raft/fsm.go and snapshot.go at v0.5.15).
type oldBuild struct{ db *pebbledb.DB }

func (o oldBuild) apply(t *testing.T, entries ...*hraft.Log) {
	t.Helper()
	for _, entry := range entries {
		if !hasWrites(entry) {
			continue
		}
		b := o.db.NewBatch()
		if err := errors.Join(b.SetRepr(bytes.Clone(entry.Data)), b.Commit(pebbledb.NoSync), b.Close()); err != nil {
			t.Fatal(err)
		}
	}
}

// restoreInto replaces the state of a store with a snapshot and leaves
// everything else in it alone.
func restoreInto(db *pebbledb.DB, snapshot io.Reader) error {
	entries, err := statestream.NewReader(snapshot)
	if err != nil {
		return err
	}
	return errors.Join(
		db.DeleteRange([]byte(statestream.Prefix), []byte(statestream.End), pebbledb.NoSync),
		statecopy.Load(entries, walsync.NewWriter(db, false), nil),
	)
}

func (o oldBuild) restore(t *testing.T, content []byte) {
	t.Helper()
	if err := restoreInto(o.db, bytes.NewReader(content)); err != nil {
		t.Fatal(err)
	}
}

// memSnapshots is a snapshot store in memory. Like the one on disk it shows a
// snapshot only once it is complete, and keeps it whatever happens to the
// Pebble store.
type memSnapshots struct {
	mu   sync.Mutex
	done []*memSnapshot
}

type memSnapshot struct {
	meta    hraft.SnapshotMeta
	content bytes.Buffer
	store   *memSnapshots
}

func (s *memSnapshots) Create(version hraft.SnapshotVersion, index, term uint64, conf hraft.Configuration, confIndex uint64, _ hraft.Transport) (hraft.SnapshotSink, error) {
	return &memSnapshot{store: s, meta: hraft.SnapshotMeta{
		Version: version, ID: fmt.Sprintf("%d-%d", term, index), Index: index, Term: term, Configuration: conf, ConfigurationIndex: confIndex,
	}}, nil
}

func (s *memSnapshots) List() ([]*hraft.SnapshotMeta, error) {
	var metas []*hraft.SnapshotMeta
	for _, snap := range slices.Backward(s.done) {
		metas = append(metas, &snap.meta)
	}
	return metas, nil
}

func (s *memSnapshots) Open(id string) (*hraft.SnapshotMeta, io.ReadCloser, error) {
	for _, snap := range s.done {
		if snap.meta.ID == id {
			return &snap.meta, io.NopCloser(bytes.NewReader(snap.content.Bytes())), nil
		}
	}
	return nil, nil, errors.New("no such snapshot")
}

func (s *memSnapshots) clone() *memSnapshots {
	s.mu.Lock()
	defer s.mu.Unlock()
	return &memSnapshots{done: slices.Clone(s.done)}
}

func (s *memSnapshot) Write(p []byte) (int, error) { return s.content.Write(p) }
func (s *memSnapshot) ID() string                  { return s.meta.ID }
func (s *memSnapshot) Cancel() error               { return nil }
func (s *memSnapshot) Close() error {
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	s.store.done = append(s.store.done, s)
	return nil
}

// diskNode is one voter on disk.
type diskNode struct {
	fs       vfs.FS
	durable  bool
	memTable uint64
	snaps    *memSnapshots
	// together is how many entries the state machine gets at once, at most. 0
	// is 64, as with Raft.
	together int

	store   *storeopen.Store
	logs    *logStore
	fsm     *fsm
	at      StartPoint
	applied []uint64 // entries written to the state since the last open
	handed  uint64   // the last entry handed to the state machine since then
}

func newDiskNode(t *testing.T, durable bool) *diskNode {
	t.Helper()
	n := &diskNode{fs: vfs.NewMem(), durable: durable, snaps: &memSnapshots{}}
	n.open(t)
	return n
}

// open starts the node the way openInternal does, up to where Raft takes over.
func (n *diskNode) open(t *testing.T) {
	t.Helper()
	n.openWith(t, func(marks storeopen.Marks) storeopen.Marks { return marks })
}

func (n *diskNode) openWith(t *testing.T, marks func(storeopen.Marks) storeopen.Marks) {
	t.Helper()
	store, err := storeopen.Open(nodeDir, &pebbledb.Options{FS: n.fs, MemTableSize: n.memTable, Logger: quiet{}})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	n.store, n.applied, n.handed = store, nil, 0
	db := store.DB()
	w := walsync.NewWriter(db, n.durable)
	n.logs, n.fsm = newLogStore(w), newFSM(w)
	n.fsm.logger = slog.New(slog.DiscardHandler)
	n.fsm.log, n.fsm.snapshots = n.logs, n.snaps
	n.fsm.beforeApply = func(index uint64) { n.applied = append(n.applied, index) }
	n.logs.cut = func(from uint64) error { return n.fsm.cutLog(from, n.handed) }
	if n.at, err = n.fsm.start(marks(store.Marks())); err != nil {
		t.Fatalf("start: %v", err)
	}
}

func (n *diskNode) close(t *testing.T) {
	t.Helper()
	if err := n.store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func (n *diskNode) reopen(t *testing.T) {
	t.Helper()
	n.close(t)
	n.open(t)
}

// append stores entries in the log, replacing a tail that contradicts them,
// as a follower does.
func (n *diskNode) append(t *testing.T, entries ...*hraft.Log) {
	t.Helper()
	last, err := n.logs.LastIndex()
	if err != nil {
		t.Fatal(err)
	}
	for i, entry := range entries {
		if entry.Index <= last {
			var have hraft.Log
			if err := n.logs.GetLog(entry.Index, &have); err != nil {
				t.Fatal(err)
			}
			if have.Term == entry.Term {
				continue
			}
			if err := n.logs.DeleteRange(entry.Index, last); err != nil {
				t.Fatal(err)
			}
		}
		if err := n.logs.StoreLogs(entries[i:]); err != nil {
			t.Fatal(err)
		}
		return
	}
}

// commit hands the state machine every entry after the last one it got, from
// the log, up to and including index.
func (n *diskNode) commit(t *testing.T, index uint64) {
	t.Helper()
	for n.handed < index {
		var entries []*hraft.Log
		for n.handed < index && len(entries) < cmp.Or(n.together, 64) {
			n.handed++
			entry := new(hraft.Log)
			if err := n.logs.GetLog(n.handed, entry); err != nil {
				t.Fatalf("log entry %d: %v", n.handed, err)
			}
			if entry.Type == hraft.LogCommand { // Raft keeps the others from the state machine
				entries = append(entries, entry)
			}
		}
		for i, response := range n.fsm.ApplyBatch(entries) {
			if response != nil {
				t.Fatalf("apply %d: %v", entries[i].Index, response)
			}
		}
	}
	n.requireHolds(t, n.handed)
}

// requireHolds checks how far the state machine says that it is, now that Raft
// has handed over every entry up to the last one it got.
func (n *diskNode) requireHolds(t *testing.T, want uint64) {
	t.Helper()
	if got := n.fsm.holdsUpTo(n.handed); got != want {
		t.Fatalf("the state machine holds the entries up to %d of %d, want %d", got, n.handed, want)
	}
}

// begin does what Raft does before it runs: it restores the newest snapshot,
// unless the start resumed, and takes its position from it.
func (n *diskNode) begin(t *testing.T) {
	t.Helper()
	if n.at.Resumed != 0 {
		n.handed = n.at.Snapshot
	} else if n.at.Snapshot != 0 {
		n.install(t)
	}
}

// install restores the newest snapshot.
func (n *diskNode) install(t *testing.T) {
	t.Helper()
	metas, _ := n.snaps.List()
	meta, rc, err := n.snaps.Open(metas[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := n.fsm.Restore(rc); err != nil {
		t.Fatalf("restore: %v", err)
	}
	n.handed = meta.Index
	n.requireHolds(t, meta.Index)
}

// snapshot takes a snapshot of the state at the last entry handed over.
func (n *diskNode) snapshot(t *testing.T, term uint64) {
	t.Helper()
	snap, err := n.fsm.Snapshot()
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	defer snap.Release()
	if err := n.keepSnapshot(n.handed, term, snap); err != nil {
		t.Fatal(err)
	}
}

// keepSnapshot stores a snapshot, taken here or received from a leader.
func (n *diskNode) keepSnapshot(index, term uint64, snap hraft.FSMSnapshot) error {
	sink, err := n.snaps.Create(hraft.SnapshotVersionMax, index, term, hraft.Configuration{}, 1, nil)
	if err != nil {
		return err
	}
	return snap.Persist(sink)
}

func (n *diskNode) record(t *testing.T) (appliedRecord, bool) {
	t.Helper()
	r, ok, err := readRecord(n.fsm.pebble)
	if err != nil {
		t.Fatal(err)
	}
	return r, ok
}

// ranNode is a node that applied the first 20 entries of a longer history,
// with a snapshot at entry 10, and stopped cleanly.
func ranNode(t *testing.T, durable, withSnapshot bool) (*diskNode, history) {
	t.Helper()
	h := history{}.extend(1, 12).extend(2, 16)
	n := newDiskNode(t, durable)
	n.append(t, h[:10]...)
	n.commit(t, 10)
	if withSnapshot {
		n.snapshot(t, h[9].Term)
	}
	n.append(t, h[10:20]...)
	n.commit(t, 20)
	return n, h
}

// quiet drops Pebble's log lines.
type quiet struct{}

func (quiet) Infof(string, ...any)           {}
func (quiet) Fatalf(format string, a ...any) { panic(fmt.Sprintf(format, a...)) }

// snapshotAt is a snapshot a leader took after it applied h.
func (h history) snapshotAt(t *testing.T) hraft.FSMSnapshot {
	t.Helper()
	leader := newDiskNode(t, false)
	leader.append(t, h...)
	leader.commit(t, uint64(len(h)))
	snap, err := leader.fsm.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { snap.Release(); leader.close(t) })
	return snap
}

func TestAppliedRecordEncoding(t *testing.T) {
	whole := appliedRecord{last: entryID{index: 1<<40 + 7, term: 9}, opener: 42}
	replaying := whole
	replaying.through = 1<<40 + 12
	for _, want := range []appliedRecord{whole, replaying} {
		encoded := want.encode()
		if got, ok := decodeAppliedRecord(encoded); !ok || got != want {
			t.Fatalf("decoded %+v (%v), want %+v", got, ok, want)
		}
		if room := len(appliedKey) + len(encoded) + 11; room > appliedRecordRoom {
			t.Fatalf("a record takes up to %d bytes of a batch, %d are reserved", room, appliedRecordRoom)
		}
		another := bytes.Clone(encoded)
		another[0] ^= 3 // the other of the two formats, whose length it does not have
		newer := bytes.Clone(encoded)
		newer[0] = 3
		for name, value := range map[string][]byte{
			"empty": nil, "short": encoded[:len(encoded)-1], "long": append(bytes.Clone(encoded), 0),
			"another format": another, "a newer format": newer, "no entry": appliedRecord{opener: 1, through: want.through}.encode(),
		} {
			if got, ok := decodeAppliedRecord(value); ok {
				t.Errorf("%s: decoded as %+v", name, got)
			}
		}
	}
	// Releases before v0.9.0 know the first format only, and take the record of a
	// state that is not whole for none.
	if got := whole.encode(); got[0] != 1 || len(got) != 25 {
		t.Errorf("the record of a whole state is %v", got)
	}
}

// A restarted voter has its state from the first instant, skips exactly the
// entries it holds when Raft hands out the log again, and applies the rest.
func TestStartResumesAfterTheLastAppliedEntry(t *testing.T) {
	for _, withSnapshot := range []bool{true, false} {
		t.Run(fmt.Sprintf("snapshot=%v", withSnapshot), func(t *testing.T) {
			n, h := ranNode(t, false, withSnapshot)
			n.reopen(t)
			defer n.close(t)
			wantSnapshot := uint64(0)
			if withSnapshot {
				wantSnapshot = 10
			}
			if n.at != (StartPoint{Resumed: 20, Snapshot: wantSnapshot}) {
				t.Fatalf("start = %+v", n.at)
			}
			n.begin(t)
			requireState(t, n.store.DB(), h.after(t, 20), "after the start")
			n.commit(t, 15)
			requireState(t, n.store.DB(), h.after(t, 20), "while Raft hands out the log again")
			n.append(t, h[20:]...)
			n.commit(t, 28)
			requireState(t, n.store.DB(), h.after(t, 28), "after new entries")
			// 23 carries no writes.
			if want := []uint64{21, 22, 24, 25, 26, 27, 28}; !slices.Equal(n.applied, want) {
				t.Fatalf("applied entries %v, want only the new ones %v", n.applied, want)
			}
		})
	}
}

// Raft counts an entry as applied once it is in the queue of the state machine.
// What the store holds ends before the first write that is still in there: 5 and
// 11 carry no writes, and count as soon as everything before them is held.
func TestTheStateMachineTellsWhatItHolds(t *testing.T) {
	h := history{}.extend(1, 13)
	n := newDiskNode(t, false)
	defer n.close(t)
	n.append(t, h...)
	for _, at := range []struct{ applied, queued, holds uint64 }{
		{0, 0, 0}, {0, 13, 0}, {3, 13, 3}, {4, 4, 4}, {4, 5, 5}, {4, 13, 5}, {10, 11, 11}, {12, 13, 12}, {13, 13, 13},
	} {
		n.commit(t, at.applied)
		if got := n.fsm.holdsUpTo(at.queued); got != at.holds {
			t.Errorf("with %d entries applied of the %d in the queue it holds %d, want %d", at.applied, at.queued, got, at.holds)
		}
	}
	// The store closes after Raft, and somebody may still ask.
	n.fsm.close()
	if got := n.fsm.holdsUpTo(20); got != 13 {
		t.Errorf("after Raft has closed it holds %d, want 13", got)
	}
}

// A node that was away for long gets a snapshot. Its log keeps the old entries
// and has a gap after them, and while the snapshot replaces the state the store
// holds nothing.
func TestTheStateMachineTellsWhatItHoldsAfterASnapshot(t *testing.T) {
	h := history{}.extend(1, 30)
	n := newDiskNode(t, false)
	defer n.close(t)
	n.append(t, h[:4]...)
	n.commit(t, 4)
	if err := n.keepSnapshot(20, 1, h[:20].snapshotAt(t)); err != nil {
		t.Fatal(err)
	}
	empty := false
	n.fsm.beforeLoad = func() {
		empty = true
		n.requireHolds(t, 0)
	}
	n.install(t)
	if !empty {
		t.Fatal("the snapshot was put over the old state")
	}
	if err := n.logs.StoreLogs(h[20:]); err != nil {
		t.Fatal(err)
	}
	if got := n.fsm.holdsUpTo(30); got != 20 {
		t.Fatalf("after the snapshot it holds %d, want 20", got)
	}
	n.commit(t, 30)
}

// The record follows every write of a run and carries the mark of the open
// that made it, so a second and a third restart resume as well, also when
// nothing was written in between.
func TestEveryRunVouchesForItsRecord(t *testing.T) {
	n, h := ranNode(t, false, true)
	for run := range 3 {
		n.reopen(t)
		if n.at.Resumed != 20 {
			t.Fatalf("run %d: start = %+v", run, n.at)
		}
		if r, ok := n.record(t); !ok || r.opener != n.store.Marks().Current {
			t.Fatalf("run %d: record %+v (%v), want the mark %d", run, r, ok, n.store.Marks().Current)
		}
	}
	n.begin(t)
	n.append(t, h[20:]...)
	for index := uint64(21); index <= 28; index++ {
		n.commit(t, index)
		want := index
		if !hasWrites(h[index-1]) {
			want-- // no batch, no record
		}
		if r, ok := n.record(t); !ok || r.last != (entryID{index: want, term: 2}) {
			t.Fatalf("record after entry %d: %+v (%v)", index, r, ok)
		}
	}
	n.close(t)
}

// Everything that can make the record untrue sends the start back to the
// newest snapshot and the log, and the state comes out right.
func TestStartReplaysWhenTheRecordCannotBeTrusted(t *testing.T) {
	for _, tc := range []struct {
		name string
		// spoil changes the node before it stops, stopped the store while it
		// is closed, and marks what the start is told about the opens.
		spoil   func(n *diskNode, h history) error
		stopped func(t *testing.T, n *diskNode)
		marks   storeopen.Marks
		reason  string
		// agreed is the history the node must end with; its own by default.
		agreed func(h history) history
	}{
		{name: "no record, as after an upgrade", reason: replayNoRecord, spoil: func(n *diskNode, _ history) error {
			return n.store.DB().Delete(appliedKey, nil)
		}},
		{name: "a record of another format", reason: replayNoRecord, spoil: func(n *diskNode, _ history) error {
			return n.store.DB().Set(appliedKey, []byte("?"), nil)
		}},
		{name: "another build opened the store", reason: replayReopened, stopped: func(t *testing.T, n *diskNode) {
			t.Helper()
			n.runOldBuild(t, func(oldBuild) {})
		}},
		{name: "the opens cannot be told apart", reason: replayReopened, marks: storeopen.Marks{Current: 1 << 20}},
		{
			name: "a snapshot arrived and was not restored", reason: replaySnapshot,
			spoil:  func(n *diskNode, h history) error { return n.keepSnapshot(22, 2, h[:22].snapshotAt(t)) },
			agreed: func(h history) history { return h[:22] },
		},
		{
			name: "a snapshot of another history at the same entry", reason: replayLogDiffer,
			spoil:  func(n *diskNode, h history) error { return n.keepSnapshot(20, 3, h[:19].extend(3, 1).snapshotAt(t)) },
			agreed: func(h history) history { return h[:19].extend(3, 1) },
		},
		{
			name: "the log ends before the recorded entry", reason: replayLogDiffer,
			spoil: func(n *diskNode, _ history) error {
				n.logs.cut = nil // the entries are lost, not replaced
				return n.logs.DeleteRange(17, 20)
			},
			agreed: func(h history) history { return h[:16] },
		},
		{
			name: "the log holds another entry in its place", reason: replayLogDiffer,
			spoil: func(n *diskNode, h history) error {
				n.logs.cut = nil
				return errors.Join(n.logs.DeleteRange(20, 20), n.logs.StoreLogs(h[:19].extend(3, 1)[19:]))
			},
			agreed: func(h history) history { return h[:19].extend(3, 1) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, h := ranNode(t, false, true)
			if tc.spoil != nil {
				if err := tc.spoil(n, h); err != nil {
					t.Fatal(err)
				}
			}
			n.close(t)
			if tc.stopped != nil {
				tc.stopped(t, n)
			}
			n.openWith(t, func(marks storeopen.Marks) storeopen.Marks {
				if tc.marks != (storeopen.Marks{}) {
					return tc.marks
				}
				return marks
			})
			defer n.close(t)
			if n.at.Resumed != 0 || n.at.Replay != tc.reason {
				t.Fatalf("start = %+v, want a replay because %q", n.at, tc.reason)
			}
			if r, ok := n.record(t); ok {
				t.Fatalf("a record nobody vouches for is still there: %+v", r)
			}
			agreed := h[:20]
			if tc.agreed != nil {
				agreed = tc.agreed(h)
			}
			n.begin(t)
			n.commit(t, uint64(len(agreed)))
			requireState(t, n.store.DB(), agreed.after(t, uint64(len(agreed))), "after the replay")
		})
	}
}

// A voter that is not told which open came before, like one over a store its
// caller opened, works as before the record existed: it records nothing and
// builds its state again on every start.
func TestWithoutMarksNothingIsRecorded(t *testing.T) {
	n, h := ranNode(t, false, true)
	n.close(t)
	unknown := func(storeopen.Marks) storeopen.Marks { return storeopen.Marks{} }
	for range 2 {
		n.openWith(t, unknown)
		if n.at.Resumed != 0 || n.at.Replay == "" {
			t.Fatalf("start = %+v, want a replay", n.at)
		}
		n.begin(t)
		n.commit(t, 20)
		if r, ok := n.record(t); ok {
			t.Fatalf("record %+v", r)
		}
		requireState(t, n.store.DB(), h.after(t, 20), "after the replay")
		n.close(t)
	}
}

// A new voter has nothing to resume and nothing to replay.
func TestStartOfANewVoter(t *testing.T) {
	n := newDiskNode(t, false)
	if n.at != (StartPoint{}) {
		t.Fatalf("start = %+v", n.at)
	}
	n.reopen(t)
	if n.at != (StartPoint{}) {
		t.Fatalf("second start = %+v", n.at)
	}
	n.expectReadable(t, "a new voter")
	n.close(t)
}

// A process can be killed when it has opened the store and not come to the group yet.
// The record holds all the same, however often that happens, if the process has renewed
// it. One that does not count is not brought back that way.
func TestAStartThatIsKilledEarlyCostsNoReplay(t *testing.T) {
	early := func(t *testing.T, n *diskNode, keep bool) {
		t.Helper()
		store, err := storeopen.Open(nodeDir, &pebbledb.Options{FS: n.fs, Logger: quiet{}})
		if err != nil {
			t.Fatal(err)
		}
		if keep {
			if err := KeepRecord(store.DB(), store.Marks()); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name   string
		starts []bool // whether each of them has renewed the record
		old    bool   // an older release has run before them
		replay string
	}{
		{"once", []bool{true}, false, ""},
		{"three times", []bool{true, true, true}, false, ""},
		{"before it could renew the record", []bool{true, false}, false, replayReopened},
		{"and the one after such a one", []bool{false, true}, false, replayReopened},
		{"after an older release", []bool{true}, true, replayReopened},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, h := ranNode(t, false, true)
			n.close(t)
			if tc.old {
				n.runOldBuild(t, func(oldBuild) {})
			}
			for _, keep := range tc.starts {
				early(t, n, keep)
			}
			n.open(t)
			defer n.close(t)
			if resumed := n.at.Resumed == 20; n.at.Replay != tc.replay || resumed != (tc.replay == "") {
				t.Fatalf("start = %+v, want the reason %q", n.at, tc.replay)
			}
			n.begin(t)
			n.commit(t, 20)
			requireState(t, n.store.DB(), h.after(t, 20), "after the start")
			n.expectReadable(t, "after the start")
		})
	}
}

// expectReadable fails unless the state can be read.
func (n *diskNode) expectReadable(t *testing.T, when string) {
	t.Helper()
	if _, err := (&DB{fsm: n.fsm}).View(); err != nil {
		t.Errorf("%s: %v", when, err)
	}
}

// expectReplaying fails unless reads are refused because the log is applied again.
func (n *diskNode) expectReplaying(t *testing.T, when string) {
	t.Helper()
	unfinished := (*UnfinishedError)(nil)
	view, err := (&DB{fsm: n.fsm}).View()
	if !errors.As(err, &unfinished) || !unfinished.Replaying || !errors.Is(err, domain.ErrLeaderUnavailable) {
		t.Errorf("%s: view %d, %v; want that the log is applied again", when, view, err)
	}
}

// openAnew starts the node in a way that has it apply its log again.
func (n *diskNode) openAnew(t *testing.T) {
	t.Helper()
	n.close(t)
	n.runOldBuild(t, func(oldBuild) {})
	n.open(t)
	if n.at.Replay != replayReopened {
		t.Fatalf("start = %+v, want a replay", n.at)
	}
}

// A node that applies its log again goes through states that are older than what it has
// answered before. It answers no reads until it has everything again, also when it is
// stopped on the way, however far it has come. Nobody is told of a change meanwhile, and
// of all of them at once in the end.
func TestNothingIsReadWhileTheLogIsAppliedAgain(t *testing.T) {
	for _, withSnapshot := range []bool{true, false} {
		first := uint64(0)
		if withSnapshot {
			first = 10
		}
		for stop := first; stop < 20; stop++ {
			name := fmt.Sprintf("snapshot=%v, stopped after entry %d", withSnapshot, stop)
			t.Run(name, func(t *testing.T) {
				n, h := ranNode(t, false, withSnapshot)
				defer func() { n.close(t) }()
				n.openAnew(t)
				n.begin(t)
				n.expectReplaying(t, "after the start")
				for i := n.handed + 1; i <= stop; i++ {
					n.commit(t, i)
					n.expectReplaying(t, fmt.Sprintf("after entry %d", i))
				}
				if _, err := n.fsm.Snapshot(); !errors.Is(err, errReplaying) {
					t.Errorf("a snapshot of a mix of two states: %v", err)
				}

				n.reopen(t)
				if built := h.lastWrite(stop); built > first && (n.at.Resumed != built || n.at.Replay != "") {
					t.Fatalf("start = %+v, want that it goes on after entry %d", n.at, built)
				}
				told := 0
				n.fsm.applied = func(writes []byte) {
					if told++; writes != nil {
						t.Errorf("a change was told while the log is applied again")
					}
				}
				n.begin(t)
				for i := n.handed + 1; i < 20; i++ {
					n.expectReplaying(t, fmt.Sprintf("in the next run, before entry %d", i))
					n.commit(t, i)
				}
				n.commit(t, 20)
				n.expectReadable(t, "with everything it had")
				requireState(t, n.store.DB(), h.after(t, 20), "with everything it had")
				if told != 1 {
					t.Errorf("%d changes were told, want one for everything", told)
				}
				n.fsm.applied = nil
				n.snapshot(t, 2)

				// From here on it is a node like any other.
				n.append(t, h[20:]...)
				n.commit(t, 24)
				if r, ok := n.record(t); !ok || r.last.index != 24 || r.through != 0 {
					t.Errorf("record = %+v (%v)", r, ok)
				}
				n.reopen(t)
				n.expectReadable(t, "after a start that goes on")
			})
		}
	}
}

// The end of the log need not be committed. If the leader replaces it, a node that
// applies its log again does not wait for what is gone.
func TestAReplayDoesNotWaitForEntriesThatWereReplaced(t *testing.T) {
	for _, tc := range []struct {
		name string
		// reached is how far the replay has come when the log is replaced from entry
		// from on, and then the state is whole after entry whole.
		reached, from, whole uint64
	}{
		{"after everything before them", 20, 21, 20},
		{"when it has yet to come there", 13, 21, 20},
		{"behind an entry without writes", 16, 18, 16}, // 17 has none
		{"and further on in what is left", 12, 27, 26},
	} {
		for _, stopped := range []string{"never", "before that", "before that, and Raft has handed over nothing since", "after that"} {
			t.Run(fmt.Sprintf("%s, stopped %s", tc.name, stopped), func(t *testing.T) {
				n, h := ranNode(t, false, true)
				defer func() { n.close(t) }()
				n.append(t, h[20:]...) // the last one is 28
				n.openAnew(t)
				n.begin(t)
				n.commit(t, tc.reached)
				if strings.HasPrefix(stopped, "before that") {
					n.reopen(t)
					n.begin(t)
				}
				if stopped == "before that" {
					n.commit(t, tc.reached)
				}
				n.expectReplaying(t, "before the log is replaced")
				agreed := h[:tc.from-1].extend(5, 1)
				last := uint64(len(agreed))
				n.append(t, agreed[10:]...)
				if stopped == "after that" {
					// The record names an entry that the log has no more. The start
					// cannot tell which of the entries that are left the state had, so
					// it waits for the last of them.
					n.reopen(t)
					n.begin(t)
					n.expectReplaying(t, "after a start that finds the end of the log replaced")
				} else {
					for i := tc.reached + 1; i <= tc.whole; i++ {
						n.expectReplaying(t, fmt.Sprintf("before entry %d", i))
						n.commit(t, i)
					}
					n.expectReadable(t, "with all that is left of its log")
					requireState(t, n.store.DB(), agreed.after(t, tc.whole), "with all that is left of its log")
				}
				n.commit(t, last)
				n.expectReadable(t, "after the new end")
				requireState(t, n.store.DB(), agreed.after(t, last), "after the new end")
			})
		}
	}
}

// A snapshot of the leader has everything that the node had, and more. If the log of the
// node contradicts it, nothing behind it in that log is worth waiting for.
func TestASnapshotOfTheLeaderEndsAReplay(t *testing.T) {
	for _, tc := range []struct {
		name   string
		at     uint64
		agreed func(h history) history
	}{
		{"ahead of the log", 26, func(h history) history { return h }},
		{"of a log that replaced the end of this one", 18, func(h history) history { return h[:13].extend(5, 12) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, h := ranNode(t, false, true)
			defer n.close(t)
			n.openAnew(t)
			n.begin(t)
			n.commit(t, 12)
			n.expectReplaying(t, "before the snapshot")
			agreed := tc.agreed(h)
			if err := n.keepSnapshot(tc.at, agreed[tc.at-1].Term, agreed[:tc.at].snapshotAt(t)); err != nil {
				t.Fatal(err)
			}
			n.install(t)
			n.expectReadable(t, "with the snapshot")
			requireState(t, n.store.DB(), agreed.after(t, tc.at), "with the snapshot")
		})
	}
}

// runOldBuild runs fn as a build that knows nothing of the record over the
// closed store.
func (n *diskNode) runOldBuild(t *testing.T, fn func(oldBuild)) {
	t.Helper()
	db, err := pebbledb.Open(nodeDir, &pebbledb.Options{FS: n.fs, Logger: quiet{}})
	if err != nil {
		t.Fatal(err)
	}
	fn(oldBuild{db})
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

// The hard case. An operator goes back to an older release, which restores the
// snapshot and applies the log over the store, or applies the whole log when
// there is no snapshot, and stops after any number of entries. Then this
// build comes back. The store is older than the record says; trusting the
// record would lose the writes in between without a trace. For every point
// where the old build can stop, this build must end with the whole state.
func TestRollbackToABuildWithoutTheRecord(t *testing.T) {
	for _, withSnapshot := range []bool{true, false} {
		first := uint64(1)
		if withSnapshot {
			first = 11
		}
		older := 0
		for stop := first - 1; stop <= 20; stop++ {
			n, h := ranNode(t, false, withSnapshot)
			n.close(t)
			n.runOldBuild(t, func(old oldBuild) {
				if withSnapshot {
					old.restore(t, n.snaps.done[0].content.Bytes())
				}
				old.apply(t, h[first-1:stop]...)
				if !maps.Equal(dump(t, old.db), h.after(t, 20)) {
					older++
				}
			})
			n.open(t)
			if n.at.Resumed != 0 || n.at.Replay != replayReopened {
				t.Fatalf("the old build stopped after entry %d: start = %+v, want a replay", stop, n.at)
			}
			n.begin(t)
			n.commit(t, 20)
			requireState(t, n.store.DB(), h.after(t, 20), fmt.Sprintf("the old build stopped after entry %d", stop))

			// From here on the record is this build's again.
			n.append(t, h[20:]...)
			n.commit(t, 28)
			n.reopen(t)
			if n.at.Resumed != 28 {
				t.Fatalf("start after a run of this build = %+v", n.at)
			}
			n.begin(t)
			requireState(t, n.store.DB(), h.after(t, 28), "after coming forward again")
			n.close(t)
		}
		if older == 0 {
			t.Fatal("the old build never left the store behind the record; the test proves nothing")
		}
	}
}

// A snapshot replaces the state, so the record goes with the old state in one
// batch, and the next entry after the snapshot makes the new one.
func TestRestoreDropsTheRecord(t *testing.T) {
	n, h := ranNode(t, false, true)
	if err := n.keepSnapshot(26, 2, h[:26].snapshotAt(t)); err != nil {
		t.Fatal(err)
	}
	n.install(t)
	if r, ok := n.record(t); ok {
		t.Fatalf("record after a restore: %+v", r)
	}
	requireState(t, n.store.DB(), h.after(t, 26), "after the snapshot")

	// Nothing applied since: the next start restores the snapshot again.
	n.reopen(t)
	if n.at.Resumed != 0 || n.at.Snapshot != 26 {
		t.Fatalf("start after a restore = %+v", n.at)
	}
	n.begin(t)
	if err := n.logs.StoreLogs(h[26:]); err != nil { // the log starts after the snapshot
		t.Fatal(err)
	}
	n.commit(t, 27)
	n.reopen(t)
	if n.at.Resumed != 27 {
		t.Fatalf("start after a restore and an entry = %+v", n.at)
	}
	n.begin(t)
	n.commit(t, 28)
	requireState(t, n.store.DB(), h.after(t, 28), "after the snapshot and the log")
	n.close(t)
}

// The leader can send a snapshot while the voter still resumes. The state is
// the snapshot's from then on, and nothing after it is skipped, even when the
// snapshot is older than what the store held: a group that lost entries can
// be behind this voter.
func TestSnapshotInstalledWhileResuming(t *testing.T) {
	for _, tc := range []struct {
		name    string
		at      uint64
		agreed  func(h history) history
		resumes bool // whether the start after it resumes
	}{
		{"ahead of the store", 26, func(h history) history { return h }, true},
		// The log below the snapshot is cut afterwards, and the state machine
		// cannot tell that from losing what it applied: one more replay.
		{"of a log that replaced entries of the store", 18, func(h history) history { return h[:13].extend(5, 12) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, h := ranNode(t, false, true)
			n.reopen(t)
			n.begin(t)
			n.commit(t, 12)
			agreed := tc.agreed(h)
			if err := n.keepSnapshot(tc.at, agreed[tc.at-1].Term, agreed[:tc.at].snapshotAt(t)); err != nil {
				t.Fatal(err)
			}
			n.install(t)
			// Raft keeps the log it had. It goes on right after the snapshot,
			// or replaces the entries that contradict the leader's.
			if tc.at > 20 {
				if err := n.logs.StoreLogs(agreed[tc.at:]); err != nil {
					t.Fatal(err)
				}
			} else {
				n.append(t, agreed[10:]...)
			}
			last := uint64(len(agreed))
			n.commit(t, last)
			requireState(t, n.store.DB(), agreed.after(t, last), "after the snapshot and the log")
			n.reopen(t)
			if resumed := n.at.Resumed != 0; resumed != tc.resumes {
				t.Fatalf("start = %+v", n.at)
			}
			n.begin(t)
			n.commit(t, last)
			requireState(t, n.store.DB(), agreed.after(t, last), "after another start")
			n.close(t)
		})
	}
}

// A snapshot that breaks off halfway leaves a state nothing may be recorded
// about, whatever is applied on top of it. One that is refused at once
// changes nothing.
func TestAFailedRestoreIsNotRecorded(t *testing.T) {
	n, h := ranNode(t, false, true)
	n.append(t, h[20:]...)
	content := n.snaps.done[0].content.Bytes()

	before, _ := n.record(t)
	if err := n.fsm.Restore(io.NopCloser(strings.NewReader("not a snapshot"))); err == nil {
		t.Fatal("a stream that is no snapshot was restored")
	}
	if after, ok := n.record(t); !ok || after != before {
		t.Fatalf("a refused snapshot changed the record: %+v, was %+v", after, before)
	}
	requireState(t, n.store.DB(), h.after(t, 20), "after a refused snapshot")

	if err := n.fsm.Restore(io.NopCloser(bytes.NewReader(content[:len(content)-20]))); err == nil {
		t.Fatal("half a snapshot was restored")
	}
	n.commit(t, 24)
	if r, ok := n.record(t); ok {
		t.Fatalf("a record over half a state: %+v", r)
	}
	n.reopen(t)
	if n.at.Resumed != 0 {
		t.Fatalf("start = %+v, want a replay", n.at)
	}
	n.begin(t)
	n.commit(t, 28)
	requireState(t, n.store.DB(), h.after(t, 28), "after the replay")
	n.close(t)
}

// Raft labels a snapshot with the last entry it handed over. While it hands
// out the log again the state is ahead of that, so no snapshot is taken.
func TestNoSnapshotWhileResuming(t *testing.T) {
	n, _ := ranNode(t, false, true)
	n.reopen(t)
	defer n.close(t)
	n.begin(t)
	n.commit(t, 19)
	if _, err := n.fsm.Snapshot(); !errors.Is(err, errResuming) {
		t.Fatalf("snapshot while resuming: %v", err)
	}
	n.commit(t, 20)
	n.snapshot(t, 2)
	n.reopen(t)
	if n.at != (StartPoint{Resumed: 20, Snapshot: 20}) {
		t.Fatalf("start with a snapshot of the very state: %+v", n.at)
	}
	// Nothing is left to hand out again: a snapshot is possible at once.
	n.begin(t)
	n.snapshot(t, 2)
}

// An entry that could not be applied is missing from the state. The record
// stops before it, so the next start applies it and everything after it.
func TestAnEntryThatFailsStopsTheRecord(t *testing.T) {
	n, h := ranNode(t, false, true)
	n.append(t, h[20:]...)
	if res := n.fsm.Apply(&hraft.Log{Index: 21, Term: 2, Type: hraft.LogCommand, Data: []byte("broken")}); res == nil {
		t.Fatal("a broken entry was applied")
	}
	n.handed = 21
	n.commit(t, 28)
	if r, ok := n.record(t); !ok || r.last.index != 20 {
		t.Fatalf("record = %+v (%v), want entry 20", r, ok)
	}
	n.reopen(t)
	if n.at.Resumed != 20 {
		t.Fatalf("start = %+v", n.at)
	}
	n.begin(t)
	n.commit(t, 28)
	requireState(t, n.store.DB(), h.after(t, 28), "after applying the entry again")
	n.close(t)
}

// Without fsyncOnCommit a cluster can lose entries it had committed, when
// power goes on enough nodes at once. A node that kept them comes back last:
// the new leader has put other entries in their place. The node holds writes
// nobody else has, and must not skip the ones that replaced them.
func TestResumedStateFollowsALogThatWasReplaced(t *testing.T) {
	for _, tc := range []struct {
		name string
		// replaced is the log the cluster continued with after entry 15.
		replaced func(h history) history
	}{
		{"by entries of a later term", func(h history) history { return h[:15].extend(5, 10) }},
		// The new leader had an entry of an older term in its log, which it
		// could never commit before. Its term alone does not give it away.
		{"by an entry of an older term first", func(h history) history { return h[:15].extend(1, 1).extend(5, 9) }},
		{"by fewer entries than there were", func(h history) history { return h[:15].extend(5, 2) }},
	} {
		for _, withSnapshot := range []bool{true, false} {
			for _, reached := range []uint64{0, 12, 15} {
				name := fmt.Sprintf("%s, snapshot=%v, %d handed over", tc.name, withSnapshot, reached)
				t.Run(name, func(t *testing.T) {
					n, h := ranNode(t, false, withSnapshot)
					n.reopen(t)
					n.begin(t)
					if reached > n.handed {
						n.commit(t, reached)
					}
					agreed := tc.replaced(h)
					n.append(t, agreed[10:]...)
					last := uint64(len(agreed))
					n.commit(t, last)
					requireState(t, n.store.DB(), agreed.after(t, last), "after the log was replaced")

					// The rebuilt state is recorded like any other.
					n.reopen(t)
					if n.at.Resumed == 0 {
						t.Fatalf("start = %+v", n.at)
					}
					n.begin(t)
					n.commit(t, last)
					requireState(t, n.store.DB(), agreed.after(t, last), "after another start")
					n.close(t)
				})
			}
		}
	}
}

// If the entries were handed over before the log was cut, this run cannot
// take them back, as no run ever could. It must not vouch for the state: the
// next start builds it again.
func TestCutBelowWhatThisRunAppliedForgetsTheRecord(t *testing.T) {
	n, h := ranNode(t, false, true)
	agreed := h[:15].extend(5, 10)
	n.append(t, agreed...)
	if r, ok := n.record(t); ok {
		t.Fatalf("a record over a log that was cut: %+v", r)
	}
	n.commit(t, 25) // Raft goes on after entry 20
	if r, ok := n.record(t); ok {
		t.Fatalf("a record over a state that holds lost entries: %+v", r)
	}
	n.reopen(t)
	if n.at.Resumed != 0 {
		t.Fatalf("start = %+v, want a replay", n.at)
	}
	n.begin(t)
	n.commit(t, 25)
	requireState(t, n.store.DB(), agreed.after(t, 25), "after the replay")
	n.close(t)
}

// Cutting entries that were never committed is ordinary Raft: nothing was
// applied, nothing is forgotten. Neither is anything by log compaction.
func TestOrdinaryLogMaintenanceKeepsTheRecord(t *testing.T) {
	n, h := ranNode(t, false, true)
	n.append(t, h[20:]...)
	agreed := h[:22].extend(5, 4)
	n.append(t, agreed[20:]...)
	if err := n.logs.DeleteRange(1, 8); err != nil {
		t.Fatal(err)
	}
	if r, ok := n.record(t); !ok || r.last.index != 20 {
		t.Fatalf("record = %+v (%v), want entry 20", r, ok)
	}
	n.reopen(t)
	n.begin(t)
	n.commit(t, 26)
	requireState(t, n.store.DB(), agreed.after(t, 26), "after the new tail")
	n.close(t)
}

// cutLog sees every log that changes under a resumed state. Should an entry
// slip through all the same, the state machine compares it with the record
// before it skips it.
func TestAForeignEntryIsNeverSkipped(t *testing.T) {
	for _, reach := range []uint64{16, 20} {
		n, h := ranNode(t, false, true)
		n.reopen(t)
		n.begin(t)
		agreed := h[:reach-1].extend(5, 6)
		cut := n.logs.cut
		n.logs.cut = nil
		n.append(t, agreed[10:]...)
		n.logs.cut = cut
		last := uint64(len(agreed))
		for i := reach; i <= last; i++ {
			n.commit(t, i)
			n.expectReadable(t, fmt.Sprintf("log replaced from entry %d on, after entry %d", reach, i))
			requireState(t, n.store.DB(), agreed.after(t, i), fmt.Sprintf("log replaced from entry %d on, after entry %d", reach, i))
		}
		n.close(t)
	}
}

// A voter that can neither trust its state nor build it again stops. Whatever
// it had built by then is recorded truthfully, so the next start goes on.
func TestAStateThatCannotBeRebuiltStopsTheVoter(t *testing.T) {
	n, h := ranNode(t, false, true)
	n.reopen(t)
	n.begin(t)
	n.commit(t, 15)
	n.fsm.log = missingEntry{n.logs, 13}
	func() {
		defer func() {
			if r := recover(); r == nil || !strings.Contains(fmt.Sprint(r), "log entry 13") {
				t.Fatalf("recovered %v, want a panic that names the entry", r)
			}
		}()
		n.append(t, h[:15].extend(5, 1)[10:]...)
	}()
	n.reopen(t)
	if n.at.Resumed != 12 { // the state was built again up to there
		t.Fatalf("start = %+v", n.at)
	}
	n.begin(t)
	n.commit(t, 14)
	n.expectReplaying(t, "one entry before the cut")
	n.commit(t, 15)
	n.expectReadable(t, "with all that was left of its log")
	n.commit(t, 20) // the cut never happened
	requireState(t, n.store.DB(), h.after(t, 20), "after the next start")
	n.close(t)
}

// A voter may be unable to read its newest snapshot when it has to build the
// state again. It stops, and it must not trust the same state at the next
// start only to stop at the same place: that start is Raft's own, which falls
// back to an older snapshot.
func TestAnUnreadableSnapshotDoesNotTrapTheVoter(t *testing.T) {
	n, h := ranNode(t, false, true)
	n.reopen(t)
	n.begin(t)
	n.fsm.snapshots = unreadableSnapshots{n.snaps}
	func() {
		defer func() {
			if r := recover(); r == nil || !strings.Contains(fmt.Sprint(r), "crc mismatch") {
				t.Fatalf("recovered %v, want a panic that names the snapshot's fault", r)
			}
		}()
		n.append(t, h[:15].extend(5, 1)[10:]...)
	}()
	n.reopen(t)
	if n.at.Resumed != 0 || n.at.Replay != replayNoRecord {
		t.Fatalf("start = %+v, want a replay", n.at)
	}
	n.begin(t)
	n.commit(t, 20)
	requireState(t, n.store.DB(), h.after(t, 20), "after the next start")
	n.close(t)
}

type unreadableSnapshots struct{ hraft.SnapshotStore }

func (unreadableSnapshots) Open(string) (*hraft.SnapshotMeta, io.ReadCloser, error) {
	return nil, nil, errors.New("crc mismatch")
}

// missingEntry is a log that has lost one entry.
type missingEntry struct {
	*logStore
	index uint64
}

func (m missingEntry) GetLog(index uint64, entry *hraft.Log) error {
	if index == m.index {
		return hraft.ErrLogNotFound
	}
	return m.logStore.GetLog(index, entry)
}

// crashDisk is a file system that forgets, on reset, what was not synced, and
// stops syncing after a given number of syncs: the machine lost power there.
type crashDisk struct {
	vfs.FS
	mem *vfs.MemFS

	mu      sync.Mutex // Pebble also syncs from its own goroutines
	syncs   int
	stopAt  int // the sync at which power is lost; -1: never
	onStop  func()
	stopped bool
}

func newCrashDisk(t *testing.T) *crashDisk {
	t.Helper()
	d := &crashDisk{mem: vfs.NewStrictMem(), stopAt: -1}
	if err := d.mem.MkdirAll(nodeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := d.mem.OpenDir("")
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(root.Sync(), root.Close()); err != nil {
		t.Fatal(err)
	}
	d.FS = syncCountingFS{errorfs.Wrap(d.mem, errorfs.InjectorFunc(func(op errorfs.Op, _ string) error {
		if op == errorfs.OpFileSync {
			d.sync()
		}
		return nil
	}))}
	return d
}

func (d *crashDisk) sync() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.syncs == d.stopAt {
		d.mem.SetIgnoreSyncs(true)
		d.stopped = true
		d.onStop()
	}
	d.syncs++
}

// restart brings the machine back with what was synced before it stopped.
// The store is closed by then.
func (d *crashDisk) restart() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.mem.ResetToSyncedState()
	d.mem.SetIgnoreSyncs(false)
	d.stopAt = -1
}

// TestRecordIsNeverAheadOfTheState loses power at every single sync of a run
// that does all a voter does to its disk: it appends and applies entries,
// takes a snapshot and compacts the log, restarts, drops an uncommitted tail,
// and installs a snapshot from the leader. At each point the next start must
// either refuse the record, or find exactly the state the record names and
// the log up to it. Then the voter catches up and must end like one that
// never crashed. The state machine gets the entries one by one or several at
// once.
//
// With fsyncOnCommit every write is a sync. Without it the store keeps what
// Pebble flushed or rotated, a different cut of the same sequence of writes,
// while a snapshot file is synced on its own and may be ahead of the store.
func TestRecordIsNeverAheadOfTheState(t *testing.T) {
	const pad = 3 << 10 // makes a memtable of 64 KiB rotate every few entries
	h := history{}.extendBy(1, 20, pad).extendBy(2, 30, pad).extendBy(3, 20, pad)
	uncommitted := h[:28].extendBy(9, 3, pad)
	leaderSnap := h[:55].snapshotAt(t)

	run := func(t *testing.T, n *diskNode) {
		t.Helper()
		n.open(t)
		n.append(t, h[:12]...)
		n.commit(t, 12)
		n.snapshot(t, 1)
		n.append(t, h[12:25]...)
		if err := n.logs.DeleteRange(1, 6); err != nil {
			t.Fatal(err)
		}
		n.commit(t, 25)
		n.reopen(t)
		n.begin(t)
		n.commit(t, 25)
		n.append(t, h[25:28]...)
		n.append(t, uncommitted[28:]...)
		n.commit(t, 28)
		n.append(t, h[28:40]...)
		n.commit(t, 40)
		if err := n.keepSnapshot(55, 3, leaderSnap); err != nil {
			t.Fatal(err)
		}
		n.install(t)
		if err := n.logs.StoreLogs(h[55:62]); err != nil {
			t.Fatal(err)
		}
		n.commit(t, 62)
		n.close(t)
	}

	for _, tc := range []struct {
		durable  bool
		together int
		entries  int // at how many entries starts must resume for the test to mean something
	}{
		{durable: true, together: 1, entries: 15}, // power is lost at every write
		{durable: true, together: 4, entries: 5},
		// Power is lost where Pebble happens to sync: after a clean stop, and
		// when it rotates its log.
		{durable: false, together: 1, entries: 3},
		{durable: false, together: 4, entries: 3},
	} {
		t.Run(fmt.Sprintf("fsyncOnCommit=%v, %d together", tc.durable, tc.together), func(t *testing.T) {
			resumed, replayed, finished := map[uint64]int{}, 0, false
			for stopAt := 0; !finished; stopAt++ {
				disk := newCrashDisk(t)
				n := &diskNode{fs: disk, durable: tc.durable, memTable: 64 << 10, snaps: &memSnapshots{}, together: tc.together}
				kept := n.snaps
				disk.stopAt, disk.onStop = stopAt, func() { kept = n.snaps.clone() }
				run(t, n)
				finished = !disk.stopped
				disk.restart()
				if !finished {
					n.snaps = kept
				}

				n.open(t)
				when := fmt.Sprintf("power lost at sync %d", stopAt)
				if n.at.Resumed == 0 {
					replayed++
				} else {
					resumed[n.at.Resumed]++
					requireRecordHolds(t, n, h, when)
				}
				catchUp(t, n, h)
				requireState(t, n.store.DB(), h.after(t, uint64(len(h))), when+", caught up")
				n.close(t)
			}
			t.Logf("%d starts replayed; starts resumed by entry: %v", replayed, resumed)
			if len(resumed) < tc.entries || replayed == 0 {
				t.Fatalf("the test must see starts that replay, and starts that resume at %d entries or more", tc.entries)
			}
		})
	}
}

// requireRecordHolds checks what a start that resumed relies on: the state is
// exactly the one after the recorded entry, and the log or the newest snapshot
// reaches that entry, so that no new entry can get its index.
func requireRecordHolds(t *testing.T, n *diskNode, h history, when string) {
	t.Helper()
	at := n.at.Resumed
	requireState(t, n.store.DB(), h.after(t, at), fmt.Sprintf("%s, resumed after entry %d", when, at))
	if at == n.at.Snapshot {
		return
	}
	var entry hraft.Log
	if err := n.logs.GetLog(at, &entry); err != nil || entry.Term != h[at-1].Term {
		t.Fatalf("%s: the log lacks the recorded entry %d: term %d, err=%v", when, at, entry.Term, err)
	}
}

// catchUp brings a node from whatever its disk holds to the end of h, the way
// a leader does: it finds the last entry both logs agree on and sends the ones
// after it.
func catchUp(t *testing.T, n *diskNode, h history) {
	t.Helper()
	n.begin(t)
	common, err := n.logs.LastIndex()
	if err != nil {
		t.Fatal(err)
	}
	for common > n.handed {
		var entry hraft.Log
		if err := n.logs.GetLog(common, &entry); err != nil {
			t.Fatal(err)
		}
		if entry.Term == h[common-1].Term {
			break
		}
		common--
	}
	if common > n.handed {
		n.append(t, h[common:]...)
	} else if err := n.logs.StoreLogs(h[n.handed:]); err != nil { // right after the snapshot
		t.Fatal(err)
	}
	n.commit(t, uint64(len(h)))
}

// A killed process leaves the write-ahead log cut at any byte, not only at a
// sync. The record and the state are one batch there: no cut separates them,
// nor the entries that were applied together.
func TestRecordAndStateSurviveACutAtAnyByte(t *testing.T) {
	for _, together := range []uint64{1, 5} {
		t.Run(fmt.Sprintf("%d together", together), func(t *testing.T) { cutAtEveryByte(t, together) })
	}
}

func cutAtEveryByte(t *testing.T, together uint64) {
	t.Helper()
	h := history{}.extend(1, 30).extend(2, 30)
	n := newDiskNode(t, false)
	n.append(t, h[:20]...)
	n.commit(t, 20)
	n.reopen(t) // the entries after this are in the newest write-ahead log
	n.begin(t)
	n.commit(t, 20)
	commits := []uint64{0, 20} // where a start can resume
	for index := 20 + together; index <= 60; index += together {
		n.append(t, h[index-together:index]...)
		n.commit(t, index)
		commits = append(commits, h.lastWrite(index))
	}
	// Everything written so far reaches the file with the next sync.
	if err := n.store.DB().LogData([]byte("fence"), pebbledb.Sync); err != nil {
		t.Fatal(err)
	}
	wal := newestLog(t, n.fs)
	size := len(readFile(t, n.fs, wal))
	opened := map[uint64]int{}
	for cut := 0; cut <= size; cut += 61 {
		fs := vfs.NewMem()
		if _, err := vfs.Clone(n.fs, fs, nodeDir, nodeDir); err != nil {
			t.Fatal(err)
		}
		truncate(t, fs, wal, cut)
		m := &diskNode{fs: fs, snaps: n.snaps.clone()}
		m.open(t)
		when := fmt.Sprintf("log cut at byte %d of %d", cut, size)
		if m.at.Resumed != 0 {
			requireRecordHolds(t, m, h, when)
		}
		if !slices.Contains(commits, m.at.Resumed) {
			t.Fatalf("%s: resumed after entry %d, in the middle of entries applied together: %v", when, m.at.Resumed, commits)
		}
		opened[m.at.Resumed]++
		catchUp(t, m, h)
		requireState(t, m.store.DB(), h.after(t, 60), when+", caught up")
		m.close(t)
	}
	n.close(t)
	if want := int(30 / together); len(opened) < want {
		t.Fatalf("the cuts resumed at only %d different entries, want %d: %v", len(opened), want, opened)
	}
}

// lastWrite is the last entry up to index that carries writes, 0 without one.
func (h history) lastWrite(index uint64) uint64 {
	for index > 0 && !hasWrites(h[index-1]) {
		index--
	}
	return index
}

func newestLog(t *testing.T, fs vfs.FS) string {
	t.Helper()
	names, err := fs.List(nodeDir)
	if err != nil {
		t.Fatal(err)
	}
	newest := ""
	for _, name := range names {
		if strings.HasSuffix(name, ".log") && name > newest {
			newest = name
		}
	}
	return fs.PathJoin(nodeDir, newest)
}

func readFile(t *testing.T, fs vfs.FS, name string) []byte {
	t.Helper()
	f, err := fs.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	content, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	return content
}

func truncate(t *testing.T, fs vfs.FS, name string, size int) {
	t.Helper()
	content := readFile(t, fs, name)
	f, err := fs.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(content[:min(size, len(content))]); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}
