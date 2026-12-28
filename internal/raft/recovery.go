package raft

import (
	"fmt"
	"io"
	"time"

	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
	"github.com/osvaldoandrade/codeq/internal/storage/walsync"
)

// Stalled returns what this node knows about the group when it hears no leader.
// It reports for how long that has been so.
func (d *DB) Stalled() (membership.Stalled, error) {
	last, err := d.fsm.lastEntry()
	if err != nil {
		return membership.Stalled{}, err
	}
	members, err := d.Configuration()
	if err != nil {
		return membership.Stalled{}, err
	}
	return membership.Stalled{Silent: d.silent(), Last: last, Servers: serversOf(members)}, nil
}

// silent is for how long this node has heard of no leader.
func (d *DB) silent() time.Duration {
	if leader, _ := d.LeaderInfo(); leader != "" || d.IsLeader() {
		return 0
	}
	return d.sinceContact()
}

func serversOf(members []Member) []membership.Server {
	servers := make([]membership.Server, len(members))
	for i, m := range members {
		servers[i] = membership.Server{ID: m.ID, RaftAddr: m.Addr, Voter: m.Voter}
	}
	return servers
}

// Stored returns what this node holds of a group that is not open: where its log
// ends, and the members it knows.
func Stored(cfg Config, w *walsync.Writer) (membership.Stalled, error) {
	files, err := openFiles(cfg, w)
	if err != nil {
		return membership.Stalled{}, err
	}
	last, err := lastEntry(files.logs, files.snaps)
	if err != nil {
		return membership.Stalled{}, err
	}
	servers, err := storedMembers(files)
	if err != nil {
		return membership.Stalled{}, err
	}
	return membership.Stalled{Last: last, Servers: servers}, nil
}

// storedMembers returns the members of a group as Raft finds them when it starts:
// from the last entry of the log that changes them, or from the newest snapshot
// when there is none after it.
func storedMembers(files raftFiles) ([]membership.Server, error) {
	snapshots, err := files.snaps.List()
	if err != nil {
		return nil, fmt.Errorf("list snapshots: %w", err)
	}
	var (
		members hraft.Configuration
		after   uint64
	)
	if len(snapshots) > 0 {
		members, after = snapshots[0].Configuration, snapshots[0].Index
	}
	end, err := files.logs.LastIndex()
	if err != nil {
		return nil, fmt.Errorf("last log entry: %w", err)
	}
	for index := after + 1; index <= end; index++ {
		var entry hraft.Log
		if err := files.logs.GetLog(index, &entry); err != nil {
			return nil, fmt.Errorf("log entry %d: %w", index, err)
		}
		if entry.Type == hraft.LogConfiguration {
			members = hraft.DecodeConfiguration(entry.Data)
		}
	}
	return serversOf(membersOf(members)), nil
}

// lastEntry is the end of the log, or the entry of the newest snapshot when the
// log does not reach that far.
func lastEntry(logs hraft.LogStore, snapshots hraft.SnapshotStore) (membership.Entry, error) {
	last, err := newestSnapshot(snapshots)
	if err != nil {
		return membership.Entry{}, err
	}
	index, err := logs.LastIndex()
	if err != nil {
		return membership.Entry{}, fmt.Errorf("last log entry: %w", err)
	}
	if index > last.index {
		var entry hraft.Log
		if err := logs.GetLog(index, &entry); err != nil {
			return membership.Entry{}, fmt.Errorf("last log entry: %w", err)
		}
		last = entryID{index: entry.Index, term: entry.Term}
	}
	return membership.Entry{Index: last.index, Term: last.term}, nil
}

// Recover makes a group go on with the given members, from what this node holds
// itself. It is for a group whose quorum is lost for good, and runs while the
// group is not open.
//
// The log of this node is all there is to go by, so the whole of it counts as
// committed from then on. That can bring a write to light that was never
// confirmed. A write that only the lost members had is gone.
//
// Recover can be interrupted at any point. Running it again ends the same way.
func Recover(cfg Config, w *walsync.Writer, servers []membership.Server) error {
	files, err := openFiles(cfg, w)
	if err != nil {
		return err
	}
	machine := newMachine(cfg, w, files)
	start, err := machine.start(cfg.StoreMarks)
	if err != nil {
		return fmt.Errorf("state machine: %w", err)
	}
	guarded, guard := guardFSM(machine, cfg.Guard)
	idle := &idleMachine{FSM: guarded, holdsSnapshot: start.Resumed != 0}
	defer idle.release()
	// Nothing is sent. The snapshot asks the transport how to spell an address.
	_, trans := hraft.NewInmemTransport("")
	err = hraft.RecoverCluster(cfg.raftConfig(), idle, files.logs, files.stable, files.snaps, trans, configurationOf(servers))
	if err != nil {
		if idle.failed != nil {
			err = idle.failed // the library keeps no more than its text
		}
		return fmt.Errorf("go on without the lost members: %w", guard.explain(err))
	}
	return machine.keep()
}

// termKey is where hashicorp/raft keeps the term a node is in.
var termKey = []byte("CurrentTerm")

// raiseTerm brings a node that does not run to a term, unless it is in a later
// one.
func raiseTerm(stable hraft.StableStore, term uint64) error {
	now, err := stable.GetUint64(termKey)
	if err == nil && now < term {
		err = stable.SetUint64(termKey, term)
	}
	if err != nil {
		return fmt.Errorf("raise the term: %w", err)
	}
	return nil
}

func configurationOf(servers []membership.Server) hraft.Configuration {
	var c hraft.Configuration
	for _, s := range servers {
		suffrage := hraft.Nonvoter
		if s.Voter {
			suffrage = hraft.Voter
		}
		c.Servers = append(c.Servers, hraft.Server{Suffrage: suffrage, ID: hraft.ServerID(s.ID), Address: hraft.ServerAddress(s.RaftAddr)})
	}
	return c
}

// idleMachine is the state machine of a group that does not run, for
// hraft.RecoverCluster. That takes every state machine for an empty one that
// cannot fail: it loads the newest snapshot, applies the log and snapshots the
// result, whatever Apply has answered. And it does not release the snapshot.
type idleMachine struct {
	hraft.FSM
	// holdsSnapshot says that the state has what the newest snapshot has. It
	// also skips the entries that it holds (fsm.holds).
	holdsSnapshot bool
	failed        error
	taken         hraft.FSMSnapshot
}

// Restore loads a snapshot, unless the state has it.
func (m *idleMachine) Restore(snapshot io.ReadCloser) error {
	if m.holdsSnapshot {
		return snapshot.Close()
	}
	return m.FSM.Restore(snapshot)
}

// Apply remembers the first failure.
func (m *idleMachine) Apply(entry *hraft.Log) any {
	response := m.FSM.Apply(entry)
	if err, failed := response.(error); failed && m.failed == nil {
		m.failed = err
	}
	return response
}

// Snapshot fails when the state lacks an entry. The log is dropped after it.
func (m *idleMachine) Snapshot() (hraft.FSMSnapshot, error) {
	if m.failed != nil {
		return nil, m.failed
	}
	var err error
	m.taken, err = m.FSM.Snapshot()
	return m.taken, err
}

func (m *idleMachine) release() {
	if m.taken != nil {
		m.taken.Release()
	}
}

// keep records that the state holds the newest snapshot, which was just made of
// it, so that the group opens with the state as it is. Without the record it
// loads that snapshot.
func (f *fsm) keep() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.recording.Load() {
		return nil
	}
	snapshot, err := newestSnapshot(f.snapshots)
	if err != nil {
		return err
	}
	if err := f.writer.Set(appliedKey, appliedRecord{last: snapshot, opener: f.opener}.encode()); err != nil {
		return fmt.Errorf("record the recovered state: %w", err)
	}
	return nil
}
