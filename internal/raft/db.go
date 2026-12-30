// Package raft provides a Pebble-backed, Raft-replicated KV with the
// same surface as internal/storage/adapter/pebble.DB. Writes flow through
// raft.Apply and land in the local Pebble store via the FSM; reads are
// local (and may be stale on followers).
package raft

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	pebbledb "github.com/cockroachdb/pebble"
	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
	"github.com/osvaldoandrade/codeq/internal/storage/queuekey"
	"github.com/osvaldoandrade/codeq/internal/storage/storeopen"
	"github.com/osvaldoandrade/codeq/internal/storage/walsync"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// Config configures the raft-pebble DB. PeerAddrs lists every peer in
// the cluster (including self) by stable ID and bind address. SelfID
// must appear in PeerAddrs. Bootstrap=true makes this node attempt to
// bootstrap a fresh cluster; only the first node started in a new
// deployment should do this.
type Config struct {
	Path string
	// FsyncOnCommit has Open sync every commit of the store it opens.
	// OpenWithPebble commits through the Writer it is given.
	FsyncOnCommit bool
	SelfID        string
	BindAddr      string
	Bootstrap     bool
	PeerAddrs     map[string]string // id → raft bind addr
	// HTTPAddr returns the HTTP base URL ("http://host:port") of a node by
	// its ID, or "" when it is not known. Optional. It is asked every time,
	// because members can join while the node runs. When set,
	// LeaderHTTPAddr() returns the leader's HTTP URL so the status endpoint
	// + smart clients can route writes directly to the leader.
	HTTPAddr func(id string) string
	// Waiting keeps the node out of the group. It gets no log before Admit, and
	// takes no part in elections before Arrive (hearing).
	Waiting bool
	// Since is the first term of the group after it has gone on without members
	// that were lost for good (Recover), and far above those from before. The node
	// opens the group in that term at least, and refuses a request of an earlier
	// one (hearing). So no entry from before the recovery has the term of one from
	// after it, and logs that went different ways are never taken for the same. All
	// that are left have to be given the same. Zero is a group that never did that.
	//
	// A group that begins with the state of a backup begins in this term too, far
	// above those of the cluster that the backup was taken of (restored.go).
	Since uint64
	// PeerDialAddrs maps every other peer ID to the address this node
	// dials to reach it, in place of the peer's address in the replicated
	// configuration (PeerAddrs). Optional; empty dials the configured
	// addresses. It never changes the address this node advertises.
	PeerDialAddrs   map[string]string
	HeartbeatMS     int           // raft heartbeat (default 1000)
	ElectionMS      int           // raft election (default 1000)
	LeaderLeaseMS   int           // raft leader lease (default 500)
	CommitMS        int           // raft commit timeout (default 50)
	SnapshotEntries uint64        // log entries before snapshot (default 8192)
	ApplyTimeout    time.Duration // per-write raft.Apply timeout (default 10s)
	// SnapshotRetain is how many FSM snapshots stay on disk (default 2).
	// Each one is a full copy of the queue state, so it is a direct
	// multiplier on the data volume.
	SnapshotRetain int
	// TrailingLogs is how many applied log entries survive a snapshot's
	// log compaction so a briefly lagging follower can catch up without a
	// full snapshot install (default 2048; hashicorp's default is 10240).
	TrailingLogs uint64
	// StreamLayer is an optional override for the underlying transport
	// layer. When non-nil (mux mode), Open uses
	// hraft.NewNetworkTransport on top of it instead of opening its own
	// TCP listener via NewTCPTransport. Used by the per-node
	// MuxAcceptor so every shard shares one listener.
	StreamLayer hraft.StreamLayer
	// Security is the TLS of this shard's own listener and of its
	// connections; nil is plaintext. A StreamLayer brings its own.
	Security *Security
	// DataFormat is the data format that the node says on every connection to
	// another one, and expects of it (greeting.go). Zero selects
	// datadir.FormatVersion, the one of this build. A test sets another one to
	// start a node as a build of another data format would.
	DataFormat uint32
	// Refused remembers the peers that the log has named for their data format.
	// The groups of a node share one, so that its log names a peer once and not
	// once for each group. Nil gives the group one of its own.
	Refused *RefusedPeers
	// StoreMarks names this open of the Pebble store and the one before it
	// (storeopen.Store.Marks). A voter that knows them resumes from what its
	// store holds instead of applying its log again; see appliedKey. The zero
	// value replays on every start and records nothing. Open fills it in.
	StoreMarks storeopen.Marks
	// BeforeApply, when set, runs before the state machine applies a
	// committed write to the store, with the index of its log entry. Log
	// entries can share a commit, and then it runs for each of them before the
	// commit. Tests hold a voter's state machine back with it, as a slow disk
	// would, or count what a start applies; production leaves it nil.
	BeforeApply func(index uint64)
	// BeforeLoad, when set, runs when a snapshot is about to fill the store, which
	// has been emptied for it. Tests hold a voter there; production leaves it nil.
	BeforeLoad func()
	// Applied, when set, runs after the state machine has changed the store,
	// on every node and before the one who waits for the write is answered.
	// Whoever keeps something from the store in memory brings it up to date
	// here. writes is the pebble.Batch.Repr of a log entry, which must not be
	// kept or changed. It is nil when the whole state was replaced, by a
	// snapshot for example. After a commit that log entries share it runs for
	// each of them, in the order of the log, so the store can be ahead of
	// writes. The function runs on the goroutine that applies the log, so it
	// must be quick and must not write through Raft.
	Applied func(writes []byte)
	// Guard, when set, is asked before one key of the replicated state
	// changes on this node and can stop the node from applying the log.
	Guard *KeyGuard
	// Logger gets the lines of the group, also those of hashicorp/raft. Nil is
	// the default logger of log/slog.
	Logger *slog.Logger
}

func (c Config) heartbeat() time.Duration {
	if c.HeartbeatMS > 0 {
		return time.Duration(c.HeartbeatMS) * time.Millisecond
	}
	return 1000 * time.Millisecond
}

func (c Config) election() time.Duration {
	if c.ElectionMS > 0 {
		return time.Duration(c.ElectionMS) * time.Millisecond
	}
	return 1000 * time.Millisecond
}

func (c Config) leaderLease() time.Duration {
	if c.LeaderLeaseMS > 0 {
		return time.Duration(c.LeaderLeaseMS) * time.Millisecond
	}
	return 500 * time.Millisecond
}

func (c Config) commitTimeout() time.Duration {
	if c.CommitMS > 0 {
		return time.Duration(c.CommitMS) * time.Millisecond
	}
	return 50 * time.Millisecond
}

func (c Config) snapshotInterval() time.Duration {
	return 120 * time.Second
}

func (c Config) snapshotThreshold() uint64 {
	if c.SnapshotEntries > 0 {
		return c.SnapshotEntries
	}
	return 8192
}

// DefaultSnapshotRetain and DefaultTrailingLogs bound Raft's on-disk
// footprint on small voter volumes.
const (
	DefaultSnapshotRetain = 2
	DefaultTrailingLogs   = uint64(2048)
)

func (c Config) snapshotRetain() int {
	if c.SnapshotRetain > 0 {
		return c.SnapshotRetain
	}
	return DefaultSnapshotRetain
}

func (c Config) trailingLogs() uint64 {
	if c.TrailingLogs > 0 {
		return c.TrailingLogs
	}
	return DefaultTrailingLogs
}

func (c Config) applyTimeout() time.Duration {
	if c.ApplyTimeout > 0 {
		return c.ApplyTimeout
	}
	return 10 * time.Second
}

// selfAddr is the address of this node in the configuration of its group.
func (c Config) selfAddr() string {
	if addr := c.PeerAddrs[c.SelfID]; addr != "" {
		return addr
	}
	return c.BindAddr
}

// raftConfig is the configuration of the hashicorp/raft group.
func (c Config) raftConfig() *hraft.Config {
	rcfg := hraft.DefaultConfig()
	rcfg.LocalID = hraft.ServerID(c.SelfID)
	rcfg.HeartbeatTimeout = c.heartbeat()
	rcfg.ElectionTimeout = c.election()
	rcfg.LeaderLeaseTimeout = c.leaderLease()
	rcfg.CommitTimeout = c.commitTimeout()
	rcfg.SnapshotInterval = c.snapshotInterval()
	rcfg.SnapshotThreshold = c.snapshotThreshold()
	rcfg.TrailingLogs = c.trailingLogs()
	// A node that is removed stays in the process as a follower that nobody
	// writes to, so it can be added again without a restart.
	rcfg.ShutdownOnRemove = false
	rcfg.Logger = raftLogger(c.logger())
	return rcfg
}

// Validate reports a node ID or timings that hashicorp/raft refuses, such as
// a leader lease longer than the heartbeat. Open and OpenWithPebble refuse
// them too, but only with the store open.
func (c Config) Validate() error {
	return hraft.ValidateConfig(c.raftConfig())
}

// ErrNotFound mirrors pebble.ErrNotFound so callers don't need to import
// pebbledb.
var ErrNotFound = pebbledb.ErrNotFound

// DB is a Pebble store with raft replication. Reads are local; writes
// go through the FSM. The API mirrors internal/storage/adapter/pebble.DB so
// the rest of codeq can swap one for the other.
type DB struct {
	pebble *pebbledb.DB
	store  *storeopen.Store // set when Open() opened pebble; nil when the caller did
	raft   *hraft.Raft
	// started closes once raft is set.
	started chan struct{}
	fsm     *fsm
	snaps   *sweepingSnapshotStore
	trans   hraft.Transport
	cfg     Config
	start   StartPoint
	opened  time.Time
	// contacts holds the last answer of every member while this node leads.
	contacts *contacts
	hearing  hearing

	seq atomic.Uint64

	leaderCh chan bool
	stopCh   chan struct{}

	// Apply coalescer: Replicate() submits to applyCh; a single loop
	// goroutine pops requests, merges concurrent ones into one Pebble
	// batch, and submits a single raft.Apply with the merged Repr.
	// This collapses N small log entries and N FSM Apply commits into
	// one big entry and one commit — the same trade pkg/repository
	// pebble.commitLoop makes for the non-raft path. See applyLoop.
	applyCh      chan *applyReq
	applyStopped chan struct{}
	// ended closes once hashicorp/raft has shut down. Nothing gets an answer from
	// it any more then; see answered.
	ended     chan struct{}
	endedOnce sync.Once
}

// applyReq carries a single submitter's serialized pebble batch through
// the coalescer. done is buffered so the loop never blocks fanning out.
type applyReq struct {
	repr []byte
	// term is the leadership the batch was submitted under. The batch was
	// decided from what the store held then, so it must not be proposed in a
	// later term this node may win while the request waits in the queue.
	term uint64
	done chan error
}

const (
	// raftMergeBatch caps how many concurrent Replicate calls coalesce
	// into a single raft.Apply. 128 keeps tail-latency bounded while
	// amortizing the per-Apply overhead (log append, AE round-trip,
	// FSM Apply, Pebble commit) across many submitters. Empirical sweet
	// spot — at 256 the merged batch exceeds raft's preferred entry
	// size and throughput drops back to ~10k cycles/s.
	raftMergeBatch = 128

	// raftApplyChanBuf bounds the queue between Replicate callers and
	// the apply loop. Sized for a few merge cycles of headroom under
	// burst.
	raftApplyChanBuf = 1024
)

// Open creates or opens a raft-pebble DB. The Pebble store lives under
// cfg.Path/state/; the raft FileSnapshotStore lives under
// cfg.Path/snapshots/. Log + stable state share the Pebble store with
// the FSM under separate prefixes (raft/log/, raft/stable/).
//
// Use OpenWithPebble when the calling layer already owns a *pebble.DB
// it wants to attach raft replication to (the codeq integration path —
// see internal/bootstrap/server/application_pebble.go).
func Open(ctx context.Context, cfg Config) (*DB, error) {
	if cfg.Path == "" {
		return nil, errors.New("raft: Path is required")
	}
	pOpts := &pebbledb.Options{Cache: pebbledb.NewCache(256 << 20), FormatMajorVersion: datadir.PebbleFormat}
	statePath := cfg.Path + "/state"
	if err := os.MkdirAll(statePath, 0o700); err != nil {
		return nil, fmt.Errorf("mkdir state: %w", err)
	}
	store, err := storeopen.Open(statePath, pOpts)
	if err != nil {
		return nil, fmt.Errorf("pebble open %s: %w", statePath, err)
	}
	cfg.StoreMarks = store.Marks()
	d, err := openInternal(ctx, cfg, walsync.NewWriter(store.DB(), cfg.FsyncOnCommit))
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	d.store = store
	return d, nil
}

// OpenWithPebble wires raft replication on top of a *pebble.DB the
// caller already opened. The caller keeps ownership of the store (raft.DB
// won't close it) and passes its Writer, so that whatever syncs the
// caller's commits covers Raft's too. The same pebble instance backs the
// FSM, LogStore, StableStore, and the caller's reads/writes — under distinct
// prefixes so they don't collide (codeq/* user state, raft/log/*,
// raft/stable/*).
func OpenWithPebble(ctx context.Context, cfg Config, w *walsync.Writer) (*DB, error) {
	if w == nil {
		return nil, errors.New("raft: the store's writer is required")
	}
	return openInternal(ctx, cfg, w)
}

func openInternal(ctx context.Context, cfg Config, w *walsync.Writer) (*DB, error) {
	switch {
	case cfg.SelfID == "":
		return nil, errors.New("raft: SelfID is required")
	case cfg.BindAddr == "":
		return nil, errors.New("raft: BindAddr is required")
	case cfg.Path == "":
		return nil, errors.New("raft: Path is required (for snapshot dir)")
	}
	d := &DB{
		pebble:       w.DB(),
		cfg:          cfg,
		opened:       time.Now(),
		started:      make(chan struct{}),
		leaderCh:     make(chan bool, 8),
		stopCh:       make(chan struct{}),
		applyCh:      make(chan *applyReq, raftApplyChanBuf),
		applyStopped: make(chan struct{}),
		ended:        make(chan struct{}),
		contacts:     &contacts{},
	}

	files, err := openFiles(cfg, w)
	if err != nil {
		return nil, err
	}
	d.snaps = files.snaps
	d.fsm = newMachine(cfg, w, files)
	// First thing on an open store: until the record carries the mark of this
	// open, a crash costs the next start a replay. A caller that opens the store
	// long before renews the record itself (KeepRecord).
	if d.start, err = d.comeUp(files); err != nil {
		return nil, fmt.Errorf("state machine: %w", err)
	}
	if !cfg.Waiting {
		d.hearing.arrive(cfg.Since)
	}
	d.hearing.join = d.joinSnapshot
	term, err := files.stable.GetUint64(termKey)
	if err != nil {
		return nil, fmt.Errorf("stored term: %w", err)
	}
	trans, err := openHearing(cfg, &d.hearing, term)
	if err != nil {
		return nil, err
	}
	d.trans = contactTransport{networkTransport: trans, contacts: d.contacts}
	if err := d.startRaft(files); err != nil {
		return nil, err
	}

	go d.forwardLeaderChanges()
	go d.applyLoop()
	if err := d.recoverSeq(); err != nil {
		d.shutdownRaftOnly()
		return nil, fmt.Errorf("recover seq: %w", err)
	}

	_ = ctx
	return d, nil
}

// raftFiles is what a voter keeps on disk for Raft itself.
type raftFiles struct {
	logs   *logStore
	stable *stableStore
	snaps  *sweepingSnapshotStore
}

func openFiles(cfg Config, w *walsync.Writer) (raftFiles, error) {
	snaps, err := newSnapshotStore(snapshotDirName(cfg.Path), cfg.snapshotRetain(), cfg.logger())
	if err != nil {
		return raftFiles{}, fmt.Errorf("snapshot store: %w", err)
	}
	return raftFiles{logs: newLogStore(w), stable: newStableStore(w), snaps: snaps}, nil
}

// newMachine returns the state machine of a voter, which has yet to start.
func newMachine(cfg Config, w *walsync.Writer, files raftFiles) *fsm {
	f := newFSM(w)
	f.logger, f.beforeApply, f.beforeLoad, f.applied = cfg.logger(), cfg.BeforeApply, cfg.BeforeLoad, cfg.Applied
	f.log, f.snapshots = files.logs, files.snaps
	return f
}

// startRaft runs Raft over the store the state machine has just come up from.
func (d *DB) startRaft(files raftFiles) error {
	rcfg := d.cfg.raftConfig()
	// Raft still takes its position from the newest snapshot and hands out
	// the log after it; the state machine skips what the store holds.
	rcfg.NoSnapshotRestoreOnStart = d.start.Resumed != 0
	if d.cfg.Waiting {
		// What it reads in the log can be from a time when it had a vote.
		rcfg.HeartbeatTimeout, rcfg.ElectionTimeout = never, never
	}

	if err := raiseTerm(files.stable, d.cfg.Since); err != nil {
		return err
	}
	files.logs.cut = d.cutOnceStarted
	if d.cfg.Bootstrap {
		if err := d.bootstrap(rcfg, files); err != nil {
			return err
		}
	}
	machine, guard := guardFSM(d.fsm, d.cfg.Guard)
	r, err := hraft.NewRaft(rcfg, machine, files.logs, files.stable, files.snaps, d.trans)
	if err != nil {
		return fmt.Errorf("NewRaft: %w", guard.explain(err))
	}
	guard.started()
	d.raft = r
	close(d.started)
	return nil
}

// cutOnceStarted is what the log store calls before Raft drops the end of its
// log, from an entry on. What that costs the state depends on the last entry Raft
// has handed over, which only the running Raft knows, and its main loop, the one
// place that cuts the log, runs before NewRaft has returned it. So a cut that comes
// that early waits for started. It never waits for long: NewRaft has nothing left
// to do then that could fail or needs the main loop.
func (d *DB) cutOnceStarted(from uint64) error {
	<-d.started
	return d.fsm.cutLog(from, d.raft.AppliedIndex())
}

// bootstrap writes the first configuration of the group into a voter that has
// no Raft state yet.
func (d *DB) bootstrap(rcfg *hraft.Config, files raftFiles) error {
	hasState, err := hraft.HasExistingState(files.logs, files.stable, files.snaps)
	if err != nil {
		return fmt.Errorf("HasExistingState: %w", err)
	}
	if hasState {
		return nil
	}
	if err := hraft.BootstrapCluster(rcfg, files.logs, files.stable, files.snaps, d.trans, d.cfg.founders()); err != nil {
		return fmt.Errorf("BootstrapCluster: %w", err)
	}
	return nil
}

// founders is the configuration that a new group begins with.
func (c Config) founders() hraft.Configuration {
	peers := c.PeerAddrs
	if len(peers) == 0 {
		peers = map[string]string{c.SelfID: c.selfAddr()}
	}
	var configuration hraft.Configuration
	for id, addr := range peers {
		configuration.Servers = append(configuration.Servers, hraft.Server{
			Suffrage: hraft.Voter,
			ID:       hraft.ServerID(id),
			Address:  hraft.ServerAddress(addr),
		})
	}
	return configuration
}

// Form begins the group while the node runs, as Config.Bootstrap does when it
// opens. The node waits (Config.Waiting) and has never held anything of the group,
// or this fails. It takes part once it has arrived (Arrive).
func (d *DB) Form() error {
	if err := d.raft.BootstrapCluster(d.cfg.founders()).Error(); err != nil {
		return fmt.Errorf("raft: form the group: %w", err)
	}
	return nil
}

// shutdownRaftOnly stops raft+transport without closing pebble. Used
// when openInternal needs to back out an error before the caller takes
// ownership of the DB.
func (d *DB) shutdownRaftOnly() {
	select {
	case <-d.stopCh:
	default:
		close(d.stopCh)
	}
	if d.raft != nil {
		_ = d.shutdownRaft()
	}
	if closer, ok := d.trans.(interface{ Close() error }); ok {
		_ = closer.Close()
	}
}

// shutdownRaft ends hashicorp/raft and waits until none of it runs any more.
func (d *DB) shutdownRaft() error {
	err := d.raft.Shutdown().Error()
	d.endedOnce.Do(func() { close(d.ended) })
	return err
}

// answered waits for the answer of hashicorp/raft to an entry. It returns false when
// there will be none: an entry that is committed when Raft shuts down, and that the
// state machine has not taken from its queue yet, is forgotten together with whoever
// waits for it.
func (d *DB) answered(f hraft.Future) bool {
	answer := make(chan struct{})
	// goroutine: ends with the answer. Without one it stays until the process ends.
	go func() {
		_ = f.Error()
		close(answer)
	}()
	select {
	case <-answer:
		return true
	case <-d.ended:
	}
	select {
	case <-answer:
		return true
	default:
		return false
	}
}

// propose gives an entry to Raft in the leadership of a term, and returns what became
// of it, or an ApplyError.
//
// While this node hands the leadership to another one, Raft refuses every entry and
// writes nothing of it. That lasts for some milliseconds, in which nobody else leads
// either. So the entry waits here. It is refused when the other node leads, and tried
// again when the transfer has failed.
func (d *DB) propose(entry []byte, term uint64) error {
	giveUp := time.Now().Add(d.cfg.election() + transferSlack)
	for {
		f := d.raft.Apply(entry, d.cfg.applyTimeout())
		if !d.answered(f) {
			// The quorum has it, so the next start of this node applies it.
			return outcomeUnknown(fmt.Errorf("raft apply: %w", hraft.ErrRaftShutdown))
		}
		if !errors.Is(f.Error(), hraft.ErrLeadershipTransferInProgress) || time.Now().After(giveUp) {
			return applyResult(f)
		}
		select {
		case <-d.stopCh:
			return notWritten(errClosing)
		case <-time.After(transferPoll):
		}
		if !d.leads(term) {
			return notWritten(ErrNotLeader)
		}
	}
}

const (
	// transferSlack is how much longer than an election timeout an entry waits for the
	// end of a transfer. Raft gives one up after that timeout, and goes on refusing
	// entries until the other node has answered or cannot be reached.
	transferSlack = time.Second
	// transferPoll separates two tries. A transfer takes a few of them.
	transferPoll = 2 * time.Millisecond
)

// forwardLeaderChanges relays raft's LeaderCh to our buffered chan so
// the reaper (and tests) can wait on a non-blocking signal. The latest
// value is what matters: a full buffer keeps that value and drops the
// stale one. The goroutine closes leaderCh when it exits so consumers
// unblock on DB.Close.
func (d *DB) forwardLeaderChanges() {
	defer close(d.leaderCh)
	src := d.raft.LeaderCh()
	for {
		select {
		case <-d.stopCh:
			return
		case isLeader, ok := <-src:
			if !ok {
				return
			}
			for {
				select {
				case next, still := <-src:
					if !still {
						d.deliverLeader(isLeader)
						return
					}
					isLeader = next
				default:
					d.deliverLeader(isLeader)
					goto nextEvent
				}
			}
		}
	nextEvent:
		continue
	}
}

func (d *DB) deliverLeader(isLeader bool) {
	select {
	case d.leaderCh <- isLeader:
		return
	default:
	}
	select {
	case <-d.leaderCh:
	default:
	}
	select {
	case d.leaderCh <- isLeader:
	case <-d.stopCh:
	}
}

// Snapshot writes a snapshot of what the state machine holds and compacts the
// log behind it now. Raft does it by itself once enough entries were written.
func (d *DB) Snapshot() error { return d.raft.Snapshot().Error() }

// LeadershipEpoch identifies the leadership this node holds: its current Raft
// term. A leadership lost and won back is a later term, so work prepared in
// one leadership is recognized as stale in the next. The term is read from
// Raft itself: LeaderObservation delivers an election only after IsLeader
// already answers true, too late for a request that arrives in between.
func (d *DB) LeadershipEpoch() uint64 {
	if d.raft == nil {
		return 0
	}
	return d.raft.CurrentTerm()
}

// Barrier blocks until every log entry committed before the call has
// been applied to the local FSM. A new leader calls it before scanning
// Pebble to rebuild the dispatch index. It writes nothing of the caller's, so
// a failure is an ApplyError with domain.ErrLeaderUnavailable.
func (d *DB) Barrier(ctx context.Context) error {
	if d == nil || d.raft == nil {
		return errors.New("raft: db not open")
	}
	if !d.IsLeader() {
		return notWritten(ErrNotLeader)
	}
	timeout := 2 * time.Second
	if dl, ok := ctx.Deadline(); ok {
		if remain := time.Until(dl); remain > 0 && remain < timeout {
			timeout = remain
		}
	}
	f := d.raft.Barrier(timeout)
	if !d.answered(f) {
		return notWritten(fmt.Errorf("raft barrier: %w", hraft.ErrRaftShutdown))
	}
	if err := f.Error(); err != nil {
		return notWritten(fmt.Errorf("raft barrier: %w", err))
	}
	return nil
}

// Close stops raft, closes the transport, and (if Open opened the
// pebble store) closes pebble too. Callers that used OpenWithPebble
// keep ownership of pebble and must close it themselves.
func (d *DB) Close() error {
	if d == nil {
		return nil
	}
	select {
	case <-d.stopCh:
	default:
		close(d.stopCh)
	}
	if d.raft != nil {
		if err := d.shutdownRaft(); err != nil {
			return fmt.Errorf("raft shutdown: %w", err)
		}
	}
	if closer, ok := d.trans.(interface{ Close() error }); ok {
		_ = closer.Close()
	}
	d.fsm.close()
	if d.store != nil {
		return d.store.Close()
	}
	return nil
}

// StartPoint tells how this voter's state machine came up: resumed from its
// store, or built again from the newest snapshot and the log.
func (d *DB) StartPoint() StartPoint { return d.start }

// Raw exposes the underlying *pebble.DB. Test use only.
func (d *DB) Raw() *pebbledb.DB { return d.pebble }

// LocalAddr returns the bound address of the raft transport (useful in
// tests that pass "127.0.0.1:0" to grab an ephemeral port).
func (d *DB) LocalAddr() net.Addr {
	if d.trans == nil {
		return nil
	}
	return netAddrFromString(string(d.trans.LocalAddr()))
}

// IsLeader reports whether this node is the current raft leader.
func (d *DB) IsLeader() bool {
	if d.raft == nil {
		return false
	}
	return d.raft.State() == hraft.Leader
}

// LeaderObservation returns a channel that receives true when this node
// becomes the leader, false when it loses leadership.
func (d *DB) LeaderObservation() <-chan bool { return d.leaderCh }

// LeaderInfo returns the current leader's id and bind address according
// to local state. Both are empty if no leader is known (election in
// progress). This is the local view — under network partition it can
// disagree with other nodes for a brief window. A node that is not in the
// group has no leader, whoever it heard from last: it was removed, or the list
// of the members is still on its way to it.
func (d *DB) LeaderInfo() (id, addr string) {
	if d.raft == nil {
		return "", ""
	}
	if s := d.Standing(); s == membership.Removed || s == membership.NotAdded {
		return "", ""
	}
	rawAddr, rawID := d.raft.LeaderWithID()
	return string(rawID), string(rawAddr)
}

// LeaderHTTPAddr returns the leader's HTTP base URL when cfg.HTTPAddr
// knows it, or "" otherwise. Used by the status endpoint and (future)
// smart clients to route writes directly at the leader's HTTP listener
// instead of relying on retry-on-not-leader.
func (d *DB) LeaderHTTPAddr() string {
	id, _ := d.LeaderInfo()
	if id == "" || d.cfg.HTTPAddr == nil {
		return ""
	}
	return d.cfg.HTTPAddr(id)
}

// SelfID returns the configured raft ServerID for this node.
func (d *DB) SelfID() string { return d.cfg.SelfID }

// BindAddr returns the raft bind address configured for this node.
func (d *DB) BindAddr() string { return d.cfg.BindAddr }

// AdvertiseAddr returns the address this node announces to its peers in
// Raft RPC headers (its own vote identity), or "" before the transport
// exists.
func (d *DB) AdvertiseAddr() string {
	if d.trans == nil {
		return ""
	}
	return string(d.trans.LocalAddr())
}

// WaitLeader blocks until this node IS the leader, or ctx is done.
// Useful in tests that bootstrap and then need to write.
func (d *DB) WaitLeader(ctx context.Context) error {
	for !d.IsLeader() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-d.leaderCh:
			// loop and re-check
		case <-time.After(20 * time.Millisecond):
			// poll fallback in case the buffered channel dropped our
			// transition
		}
	}
	return nil
}

// WaitFollower blocks until this node is NOT the leader, or ctx is done.
// Used in failover tests.
func (d *DB) WaitFollower(ctx context.Context) error {
	for d.IsLeader() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-d.leaderCh:
		case <-time.After(20 * time.Millisecond):
		}
	}
	return nil
}

// NextSeq returns a monotonically increasing seq for ordering pending
// entries within a priority bucket. Only the leader allocates seq —
// followers receive the value embedded in the replicated batch.
func (d *DB) NextSeq() uint64 { return d.seq.Add(1) }

// recoverSeq goes through the queue index for the highest sequence in use, as
// the storage adapter does. It steps over the finished tasks of a queue, which
// have none and can be millions.
func (d *DB) recoverSeq() error {
	iter, err := d.pebble.NewIter(&pebbledb.IterOptions{
		LowerBound: []byte(queuekey.Prefix),
		UpperBound: []byte("codeq/q0"), // '0' follows '/'
	})
	if err != nil {
		return err
	}
	defer iter.Close()
	d.seq.Store(highestSeq(iter))
	return iter.Error()
}

// highestSeq walks the queue index for the highest sequence of a ready task.
// A store has an entry for every finished task that it still keeps, so the walk
// steps over the finished tasks of a queue at once.
func highestSeq(iter *pebbledb.Iterator) uint64 {
	var maxSeq uint64
	for valid := iter.First(); valid; {
		entry, _ := queuekey.Read(iter.Key())
		if entry.State == queuekey.Finished {
			valid = iter.SeekGE(entry.Behind())
			continue
		}
		if entry.State == domain.QueueStateReady {
			maxSeq = max(maxSeq, entry.Order)
		}
		valid = iter.Next()
	}
	return maxSeq
}

// Health is a cheap liveness probe.
func (d *DB) Health(ctx context.Context) error {
	if d == nil || d.pebble == nil {
		return errors.New("db not open")
	}
	_, closer, err := d.pebble.Get([]byte("codeq/__health__"))
	if errors.Is(err, pebbledb.ErrNotFound) {
		_ = ctx
		return nil
	}
	if err != nil {
		return err
	}
	closer.Close()
	return nil
}

// --- read pass-through (always local) ---

func (d *DB) Get(key []byte) ([]byte, error) {
	v, closer, err := d.pebble.Get(key)
	if errors.Is(err, pebbledb.ErrNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(v))
	copy(out, v)
	closer.Close()
	return out, nil
}

func (d *DB) Has(key []byte) (bool, error) {
	_, closer, err := d.pebble.Get(key)
	if errors.Is(err, pebbledb.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	closer.Close()
	return true, nil
}

func (d *DB) Iter(lower, upper []byte) (*pebbledb.Iterator, error) {
	return d.pebble.NewIter(&pebbledb.IterOptions{LowerBound: lower, UpperBound: upper})
}

// --- write path (routes through raft.Apply) ---

// Batch returns a fresh batch the caller can populate. Caller MUST call
// CommitBatch (which routes through raft) and then Close.
func (d *DB) Batch() *pebbledb.Batch { return d.pebble.NewBatch() }

// CommitBatch hands the batch's Repr to raft. Blocks until the raft
// entry is committed by the quorum and applied on this node, or returns
// an ApplyError.
//
// The caller still owns the batch and must Close it after CommitBatch
// returns — the underlying write has been applied to Pebble through
// the FSM, not through the caller's batch.
func (d *DB) CommitBatch(b *pebbledb.Batch) error {
	term := d.LeadershipEpoch()
	if !d.IsLeader() {
		return notWritten(ErrNotLeader)
	}
	repr := b.Repr()
	if len(repr) == 0 {
		return nil
	}
	cp := make([]byte, len(repr))
	copy(cp, repr)
	return d.propose(cp, term)
}

// Replicate ships a serialized pebble.Batch through raft and waits for
// it to commit + apply locally. This is the public entry point for
// callers that own their own pebble (via OpenWithPebble) and only want
// the replication primitive — the codeq integration in internal/bootstrap/server uses
// this from internal/storage/adapter/pebble.DB to keep the existing
// repository surface unchanged while writes flow through raft.
//
// A failure is an ApplyError, which says whether the write can still
// take effect.
//
// Concurrent calls coalesce through the apply loop: multiple in-flight
// Replicates queue on applyCh and the loop merges up to raftMergeBatch
// of them into a single raft.Apply. Each caller still gets its own
// done channel and an independent error response.
//
// A batch is proposed only in the leadership it was submitted under: if this
// node loses its leadership while the batch waits here, the batch is refused as
// not written even when the node leads again by then.
func (d *DB) Replicate(repr []byte) error {
	_, err := d.ReplicateIn(repr)
	return err
}

// ReplicateIn is Replicate, and returns the leadership that the batch was
// proposed in. A batch that was written is the word of a majority that this
// node led that leadership after the call began, and it stays that when the
// leadership has ended since: the store behind this node confirms answers
// with it (ConfirmLeadership). The term is 0 when nothing was proposed.
func (d *DB) ReplicateIn(repr []byte) (term uint64, err error) {
	term = d.LeadershipEpoch()
	if !d.IsLeader() {
		return 0, notWritten(ErrNotLeader)
	}
	if len(repr) == 0 {
		return 0, nil
	}
	req := &applyReq{
		repr: repr,
		term: term,
		done: make(chan error, 1),
	}
	select {
	case d.applyCh <- req:
	case <-d.stopCh:
		return 0, notWritten(errClosing)
	}
	return term, d.outcome(req)
}

// outcome waits for what becomes of a request in the queue of the apply loop.
func (d *DB) outcome(req *applyReq) error {
	select {
	case err := <-req.done:
		return err
	case <-d.applyStopped:
	}
	// The apply loop has answered everything that it took before it ended. This
	// request may have come into the queue after that, and then nobody takes it.
	select {
	case err := <-req.done:
		return err
	default:
		return notWritten(errClosing)
	}
}

// applyLoop is the single owner of d.raft.Apply. It pops the first
// queued request (blocking), opportunistically drains additional
// requests already in flight, merges them all into one Pebble batch,
// and submits a single raft entry. The merged Repr replays inside the
// FSM exactly as if each submitter had called Apply on its own — pebble
// batches are append-only collections of point ops, so merging them
// (via Batch.Apply) preserves all original writes. Errors fan out to
// every joined submitter.
//
// Ordering: producer batches are independent (different task UUIDs →
// different keys), so the merge order within a single apply call is a
// non-issue. Across apply calls raft's log ordering guarantees the
// usual sequential semantics.
//
// Tail-latency note: a submitter that arrives just after the loop
// kicked off a merge pays one cycle of wait. With raftMergeBatch=32
// and a per-Apply cost dominated by AE round-trip + FSM commit, this
// is small relative to the per-merge savings.
func (d *DB) applyLoop() {
	defer close(d.applyStopped)
	for {
		var first *applyReq
		select {
		case <-d.stopCh:
			// Drain any queued submitters with a closed-DB error so
			// callers don't block forever.
			for {
				select {
				case req := <-d.applyCh:
					req.done <- notWritten(errClosing)
				default:
					return
				}
			}
		case first = <-d.applyCh:
		}
		term := d.LeadershipEpoch()
		if first.term != term {
			first.done <- notWritten(ErrNotLeader)
			continue
		}

		merged := d.pebble.NewBatch()
		if err := merged.SetRepr(append([]byte(nil), first.repr...)); err != nil {
			first.done <- fmt.Errorf("raft apply: setrepr first: %w", err)
			_ = merged.Close()
			continue
		}
		reqs := []*applyReq{first}

	drain:
		for len(reqs) < raftMergeBatch {
			select {
			case more := <-d.applyCh:
				if more.term != term {
					more.done <- notWritten(ErrNotLeader)
					continue
				}
				tmp := d.pebble.NewBatch()
				if err := tmp.SetRepr(append([]byte(nil), more.repr...)); err != nil {
					more.done <- fmt.Errorf("raft apply: setrepr merge: %w", err)
					_ = tmp.Close()
					break drain
				}
				if err := merged.Apply(tmp, nil); err != nil {
					more.done <- fmt.Errorf("raft apply: merge: %w", err)
					_ = tmp.Close()
					break drain
				}
				_ = tmp.Close()
				reqs = append(reqs, more)
			default:
				break drain
			}
		}

		// Leadership can change between Replicate's check and here.
		// Bail out cleanly if so — submitters retry on a different
		// node via the existing not-leader path.
		if !d.IsLeader() || d.LeadershipEpoch() != term {
			_ = merged.Close()
			for _, r := range reqs {
				r.done <- notWritten(ErrNotLeader)
			}
			continue
		}

		cp := append([]byte(nil), merged.Repr()...)
		_ = merged.Close()
		err := d.propose(cp, term)
		for _, r := range reqs {
			r.done <- err
		}
	}
}

// Set replicates a single-key write through raft.
func (d *DB) Set(key, value []byte) error {
	if !d.IsLeader() {
		return notWritten(ErrNotLeader)
	}
	b := d.pebble.NewBatch()
	defer b.Close()
	if err := b.Set(key, value, nil); err != nil {
		return err
	}
	return d.CommitBatch(b)
}

// Delete replicates a single-key delete through raft.
func (d *DB) Delete(key []byte) error {
	if !d.IsLeader() {
		return notWritten(ErrNotLeader)
	}
	b := d.pebble.NewBatch()
	defer b.Close()
	if err := b.Delete(key, nil); err != nil {
		return err
	}
	return d.CommitBatch(b)
}

// Compile-time check that *DB satisfies the repository-layer
// Replicator contract. Kept here (not in pebble/) to avoid pulling
// pebblestore into the raft package's import graph.
type pebbleReplicator interface {
	IsLeader() bool
	Replicate(repr []byte) error
	// What the store needs to confirm the leadership behind an answer.
	ReplicateIn(repr []byte) (term uint64, err error)
	ConfirmLeadership(ctx context.Context) error
	SoleVoter() bool
}

var _ pebbleReplicator = (*DB)(nil)

// netAddrFromString resolves "host:port" to net.Addr. Used by LocalAddr
// for tests that need to learn the ephemeral port the transport chose.
func netAddrFromString(s string) net.Addr {
	addr, err := net.ResolveTCPAddr("tcp", s)
	if err != nil {
		return nil
	}
	return addr
}
