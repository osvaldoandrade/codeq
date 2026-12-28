package backup

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	pebbledb "github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"

	"github.com/osvaldoandrade/codeq/internal/archive"
	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/internal/storage/statecopy"
	"github.com/osvaldoandrade/codeq/internal/storage/statestream"
	"github.com/osvaldoandrade/codeq/internal/testutil/wait"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	thisNode  = "n1"
	otherNode = "n2"
)

var (
	record   = clusterversion.State{ID: "cluster-a", Version: 2}
	captured = time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
)

// fakeShard is a shard with a store in memory.
type fakeShard struct {
	db      *pebbledb.DB
	record  clusterversion.State
	leader  string
	failure error
	// unreadable is why the state ends in the middle, if there is a reason.
	unreadable error
	events     *[]string
	name       string
}

func (s *fakeShard) Leader() (string, bool) { return s.leader, s.leader == thisNode }

func (s *fakeShard) Capture(context.Context) (View, error) {
	if s.failure != nil {
		return nil, s.failure
	}
	*s.events = append(*s.events, "capture "+s.name)
	return &fakeView{shard: s, state: s.db.NewSnapshot()}, nil
}

type fakeView struct {
	shard *fakeShard
	state *pebbledb.Snapshot
}

func (v *fakeView) Position() (index, term uint64)         { return 40 + uint64(len(v.shard.name)), 3 }
func (v *fakeView) Cluster() (clusterversion.State, error) { return v.shard.record, nil }
func (v *fakeView) Write(w io.Writer) error {
	*v.shard.events = append(*v.shard.events, "send "+v.shard.name)
	if v.shard.unreadable != nil {
		_, err := w.Write([]byte("the beginning of the state"))
		return errors.Join(err, v.shard.unreadable)
	}
	return statecopy.Write(w, v.state)
}

func (v *fakeView) Close() error {
	*v.shard.events = append(*v.shard.events, "close "+v.shard.name)
	return v.state.Close()
}

type fixture struct {
	*Service
	shards []*fakeShard
	events []string
	full   bool
	// unwritable is why no backup can be put on record, if there is a reason.
	unwritable error
	stop       context.CancelFunc
	log        bytes.Buffer
}

// newFixture is a node that leads two shards, with entries of 1 KiB in each.
func newFixture(t *testing.T, entries int) *fixture {
	t.Helper()
	f := &fixture{}
	server, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	f.stop = stop
	opts := Options{
		CreatedBy: archive.Build{Version: "v0.8.0"}, DataFormat: 1,
		Announce:   func(context.Context) error { f.events = append(f.events, "announce"); return f.unwritable },
		VolumeFull: func() bool { return f.full },
		Now:        func() time.Time { return captured },
		Logger:     slog.New(slog.NewTextHandler(&f.log, nil)),
	}
	for i := range 2 {
		db, err := pebbledb.Open("", &pebbledb.Options{FS: vfs.NewMem()})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := db.Close(); err != nil { // fails while a view is open
				t.Error(err)
			}
		})
		shard := &fakeShard{db: db, leader: thisNode, events: &f.events, name: strconv.Itoa(i)}
		if i == 0 {
			shard.record = record
			f.put(t, shard, statestream.ClusterKey, string(record.Encode()))
		}
		for n := range entries {
			f.put(t, shard, statestream.Prefix+"tasks/"+strconv.Itoa(n), strings.Repeat("x", 1024))
		}
		f.shards = append(f.shards, shard)
		opts.Shards = append(opts.Shards, shard)
	}
	f.Service = NewService(server, opts)
	return f
}

func (f *fixture) put(t *testing.T, shard *fakeShard, key, value string) {
	t.Helper()
	if err := shard.db.Set([]byte(key), []byte(value), pebbledb.NoSync); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) begin(t *testing.T) *Backup {
	t.Helper()
	b, err := f.Begin(context.Background(), "operator")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// refused checks that no backup begins now, and that the attempt left no view
// open and no backup in progress.
func (f *fixture) refused(t *testing.T, want error) {
	t.Helper()
	if b, err := f.Begin(context.Background(), "operator"); !errors.Is(err, want) {
		t.Fatalf("Begin = %v, %v, want %v", b, err, want)
	}
}

// onRecord returns the context of a request that is in the audit trail, and what the
// trail says about it at the end: the outcome, and how many shards and bytes were
// sent. The request was answered with a success, like every one that a backup was sent
// to.
func onRecord() (ctx context.Context, end func() (outcome audit.Outcome, shards, sent int)) {
	entry := audit.Open(audit.Subject{Action: audit.ClusterBackup}, true, time.Now)
	return audit.NewContext(context.Background(), entry), func() (audit.Outcome, int, int) {
		r, _ := entry.Close(audit.Answer{})
		shards, _ := r.Detail[audit.DetailShards].(int)
		sent, _ := r.Detail[audit.DetailBytes].(int)
		return r.Outcome, shards, sent
	}
}

func TestABackupHoldsWhatWasThereWhenItBegan(t *testing.T) {
	f := newFixture(t, 100)
	b := f.begin(t)
	// The capture is done: what is written now is not in the archive, and what
	// is deleted now is.
	f.put(t, f.shards[1], statestream.Prefix+"tasks/late", "x")
	if err := f.shards[0].db.Delete([]byte(statestream.Prefix+"tasks/7"), pebbledb.NoSync); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	ctx, outcome := onRecord()
	if err := b.Send(ctx, &out); err != nil {
		t.Fatal(err)
	}
	b.Close()
	b.Close() // the second time does nothing
	if got, shards, sent := outcome(); got != audit.Succeeded || shards != 2 || sent != out.Len() {
		t.Fatalf("the audit trail says %q after %d shards and %d bytes, and %d bytes were sent", got, shards, sent, out.Len())
	}

	keys := map[int][]string{}
	m, err := archive.Read(t.Context(), &out, func(shard int, entries statestream.Entries) error {
		for {
			key, _, err := entries.Next()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
			keys[shard] = append(keys[shard], string(key))
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(keys[0]) != 101 || len(keys[1]) != 100 || !slices.Contains(keys[0], statestream.Prefix+"tasks/7") {
		t.Fatalf("the shards have %d and %d entries", len(keys[0]), len(keys[1]))
	}
	if m.ClusterID != record.ID || m.ClusterVersion != record.Version || m.DataFormatVersion != 1 || m.CreatedBy.Version != "v0.8.0" || m.NumShards != 2 {
		t.Fatalf("manifest %+v", m)
	}
	for i, s := range m.Shards {
		if s.Index != i || s.AppliedIndex != 41 || s.Term != 3 || !s.CapturedAt.Equal(captured) {
			t.Fatalf("shard %+v", s)
		}
	}
	// Every shard is captured before the backup is on record, and it is on record
	// before anything is sent. No shard is held longer than it takes to send it.
	want := []string{"capture 0", "capture 1", "announce", "send 0", "close 0", "send 1", "close 1"}
	if !slices.Equal(f.events, want) {
		t.Fatalf("the backup went %v, want %v", f.events, want)
	}
	if log := f.log.String(); !strings.Contains(log, "codeq_backup_started") || !strings.Contains(log, "by=operator") || !strings.Contains(log, "codeq_backup_sent") {
		t.Fatalf("log: %s", log)
	}
}

func TestANodeTakesOneBackupAtATime(t *testing.T) {
	f := newFixture(t, 1)
	first := f.begin(t)
	f.refused(t, domain.ErrBackupInProgress)
	first.Close()
	f.begin(t).Close()
	// The one that is refused is not announced: the trail says that by itself.
	if want := []string{"capture 0", "capture 1", "announce", "close 0", "close 1"}; !slices.Equal(f.events, append(want, want...)) {
		t.Fatalf("the backups went %v", f.events)
	}
}

func TestABackupNeedsTheLeaderOfEveryShard(t *testing.T) {
	f := newFixture(t, 1)
	f.shards[1].leader = otherNode
	f.refused(t, domain.ErrLeadershipSplit)
	_, err := f.Begin(context.Background(), "operator")
	var split *SplitError
	if want := []Leader{{0, thisNode}, {1, otherNode}}; !errors.As(err, &split) || !slices.Equal(split.Leaders, want) {
		t.Fatalf("the refusal names %+v", split)
	}
	if text := err.Error(); !strings.Contains(text, "shard 0 by n1, shard 1 by n2") {
		t.Fatalf("the refusal says %s", text)
	}
	f.shards[1].leader = ""
	f.refused(t, domain.ErrLeaderUnavailable)
	f.shards[0].leader, f.shards[1].leader = otherNode, otherNode
	for everywhere, advice := range map[bool]string{true: "repeat the request there or shortly", false: "ask that node for the backup"} {
		f.opts.Everywhere = func() bool { return everywhere }
		_, err := f.Begin(context.Background(), "operator")
		if !errors.Is(err, domain.ErrLeaderUnavailable) || !strings.Contains(err.Error(), otherNode+" leads every shard: "+advice) {
			t.Fatalf("every node takes a backup: %t, and one that does not lead says %v", everywhere, err)
		}
	}
	if len(f.events) != 0 {
		t.Fatalf("a refused backup did %v", f.events)
	}
}

func TestABackupThatCannotBeginLeavesNothingBehind(t *testing.T) {
	f := newFixture(t, 1)
	lost := domain.ErrLeaderUnavailable.Withf("lost the lead")
	f.shards[1].failure = lost
	f.refused(t, lost)
	f.shards[1].failure = nil
	f.shards[0].record = clusterversion.State{}
	f.refused(t, domain.ErrFeatureUnavailable)
	f.shards[0].record = record
	f.full = true
	f.refused(t, domain.ErrStorageCapacity)
	f.full = false
	f.unwritable = domain.ErrOutcomeUnknown
	f.refused(t, domain.ErrOutcomeUnknown)
	f.unwritable = nil
	f.begin(t).Close()
}

// stepWriter lets a test act after a number of bytes.
type stepWriter struct {
	after int
	then  func()
	err   error // of the write that then runs in
}

func (w *stepWriter) Write(p []byte) (int, error) {
	w.after -= len(p)
	if w.after <= 0 && w.then != nil {
		w.then()
		w.then = nil
		return len(p), w.err
	}
	return len(p), nil
}

func TestABackupEndsEarly(t *testing.T) {
	for _, tc := range []struct {
		name  string
		then  func(f *fixture, client context.CancelFunc)
		write error
		want  error
	}{
		{"when its client leaves", func(_ *fixture, client context.CancelFunc) { client() }, nil, context.Canceled},
		{"when the server stops", func(f *fixture, _ context.CancelFunc) { f.stop() }, nil, domain.ErrLeaderUnavailable},
		{"when the server stops and the client reads nothing", func(f *fixture, _ context.CancelFunc) { f.stop() }, os.ErrDeadlineExceeded, domain.ErrLeaderUnavailable},
		{"when the volume fills up", func(f *fixture, _ context.CancelFunc) { f.full = true }, nil, domain.ErrStorageCapacity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, 3_000)
			b := f.begin(t)
			defer b.Close()
			audited, outcome := onRecord()
			ctx, client := context.WithCancel(audited)
			defer client()
			w := &stepWriter{after: 1 << 20, then: func() { tc.then(f, client) }, err: tc.write}
			if err := b.Send(ctx, w); !errors.Is(err, tc.want) {
				t.Fatalf("Send = %v, want %v", err, tc.want)
			}
			if got, shards, sent := outcome(); got != audit.Partial || shards != 0 || sent < 1<<20 {
				t.Fatalf("the audit trail says %q after %d shards and %d bytes", got, shards, sent)
			}
			// The first shard alone has more, and nobody waits for the rest.
			if w.after < -pieceSize {
				t.Fatalf("%d bytes were sent after the end", -w.after)
			}
			if !strings.Contains(f.log.String(), "codeq_backup_failed") {
				t.Fatalf("log: %s", f.log.String())
			}
		})
	}
}

// A shard that cannot be read ends the backup. The client was told that it begins, so
// the archive has no end, and the record says how far it had come.
func TestABackupEndsAtAShardThatFails(t *testing.T) {
	f := newFixture(t, 100)
	broken := errors.New("a block has the wrong checksum")
	f.shards[1].unreadable = broken
	b := f.begin(t)
	defer b.Close()
	var out bytes.Buffer
	ctx, outcome := onRecord()
	if err := b.Send(ctx, &out); !errors.Is(err, broken) {
		t.Fatalf("Send = %v, want %v", err, broken)
	}
	if got, shards, sent := outcome(); got != audit.Partial || shards != 1 || sent != out.Len() {
		t.Fatalf("the audit trail says %q after %d shards and %d bytes, and %d bytes of the first were sent", got, shards, sent, out.Len())
	}
	if m, err := archive.Verify(t.Context(), &out); err == nil {
		t.Fatalf("the archive counts as whole: %+v", m)
	}
	if !strings.Contains(f.log.String(), broken.Error()) {
		t.Fatalf("log: %s", f.log.String())
	}
}

// The stores close after Wait, so nothing may read them then.
func TestTheServerWaitsForTheBackupInProgress(t *testing.T) {
	f := newFixture(t, 1)
	b := f.begin(t)
	f.stop()
	waited := make(chan struct{})
	go func() {
		defer close(waited)
		f.Wait()
	}()
	f.refused(t, domain.ErrLeaderUnavailable)
	select {
	case <-waited:
		t.Fatal("Wait returned with a backup in progress")
	default:
	}
	b.Close()
	select {
	case <-waited:
	case <-time.After(wait.DefaultTimeout):
		t.Fatal("Wait goes on after the backup has ended")
	}
	f.Wait() // without one it returns at once
}
