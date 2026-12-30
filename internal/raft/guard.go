package raft

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync/atomic"

	pebbledb "github.com/cockroachdb/pebble"
	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/internal/storage/statestream"
)

// KeyGuard watches one key of the replicated state: a record that decides
// whether this node may go on applying the log at all. The server uses it for
// the cluster record (ADR 0024).
//
// A guarded value is written with DB.SetGuarded only. The functions run on
// the goroutine that applies the log, so they must not write through Raft.
type KeyGuard struct {
	// Key lies in the replicated range and sorts before every other key in
	// it. A snapshot lists its keys in order, so the guard can judge a
	// snapshot by its first entry, before anything of it is stored.
	Key []byte
	// Accept decides whether this node may store the value. It is asked
	// before a log entry that writes the key is applied and before a snapshot
	// that holds it replaces the state.
	Accept func(value []byte) error
	// Applied runs once the value is stored. A node that replays its log
	// sees old values again.
	Applied func(value []byte)
	// Refused runs when Accept has refused a value that the cluster sent.
	// The node applies nothing from then on: what follows a value it cannot
	// accept was written for nodes that can. It keeps the state it had, and
	// can go on from there after a restart, once the reason is gone.
	Refused func(reason error)
}

// RefusedError reports a value that the guard refused.
type RefusedError struct {
	Reason error
}

func (e *RefusedError) Error() string {
	return "raft: this node refuses a value of the replicated state: " + e.Reason.Error()
}

// Unwrap returns the guard's own error.
func (e *RefusedError) Unwrap() error { return e.Reason }

// errNoGuard is the misuse of SetGuarded on a DB opened without a guard.
var errNoGuard = errors.New("raft: no guarded key is configured")

// guardedFSM puts a KeyGuard in front of a state machine. hashicorp/raft
// calls its methods from one goroutine, or before it starts that goroutine.
type guardedFSM struct {
	hraft.BatchingFSM
	guard KeyGuard
	// refused is why the state machine has stopped, or nil.
	refused *RefusedError
	// skipped is why a snapshot on this node's own disk was passed over
	// while Raft started, or nil.
	skipped *RefusedError
	// running says that Raft has started: a snapshot to restore now comes
	// from the leader, and before from this node's own disk. One that the
	// leader sends in the instant before NewRaft returns is refused all the
	// same, and the leader sends it again.
	running atomic.Bool
}

func newGuardedFSM(inner hraft.BatchingFSM, guard KeyGuard) *guardedFSM {
	return &guardedFSM{BatchingFSM: inner, guard: guard}
}

// guardFSM returns the state machine Raft drives: inner, behind the guard
// when there is one. The second value is nil without a guard.
func guardFSM(inner hraft.BatchingFSM, guard *KeyGuard) (hraft.BatchingFSM, *guardedFSM) {
	if guard == nil {
		return inner, nil
	}
	g := newGuardedFSM(inner, *guard)
	return g, g
}

// started says that Raft runs from now on.
func (g *guardedFSM) started() {
	if g != nil {
		g.running.Store(true)
	}
}

// writesGuarded reports whether a log entry writes the guarded key. SetGuarded
// carries the value in the entry's extensions as well, so for every other
// entry this is one length check.
func writesGuarded(log *hraft.Log) bool { return log != nil && len(log.Extensions) > 0 }

// Apply applies a log entry unless the guard has refused one.
func (g *guardedFSM) Apply(log *hraft.Log) any {
	if g.refused != nil {
		return g.refused
	}
	if !writesGuarded(log) {
		return g.BatchingFSM.Apply(log)
	}
	if err := g.guard.Accept(log.Extensions); err != nil {
		return g.stop(err)
	}
	response := g.BatchingFSM.Apply(log)
	if response == nil {
		g.guard.Applied(log.Extensions)
	}
	return response
}

// ApplyBatch applies log entries up to the first one that the guard refuses.
// An entry that writes the guarded key is applied by itself, after those
// before it.
func (g *guardedFSM) ApplyBatch(logs []*hraft.Log) []any {
	responses := make([]any, 0, len(logs))
	for len(responses) < len(logs) {
		rest := logs[len(responses):]
		switch n := slices.IndexFunc(rest, writesGuarded); {
		case g.refused != nil || n == 0:
			responses = append(responses, g.Apply(rest[0]))
		case n > 0:
			responses = append(responses, g.BatchingFSM.ApplyBatch(rest[:n])...)
		default:
			responses = append(responses, g.BatchingFSM.ApplyBatch(rest)...)
		}
	}
	return responses
}

// Snapshot fails once the guard has refused a value. Raft would record the
// snapshot as covering the entries that were not applied, and then drop them
// from the log.
func (g *guardedFSM) Snapshot() (hraft.FSMSnapshot, error) {
	if g.refused != nil {
		return nil, g.refused
	}
	return g.BatchingFSM.Snapshot()
}

// Restore replaces the state with a snapshot, after asking the guard about
// the value the snapshot holds. A refused snapshot changes nothing. While
// Raft starts, it goes on to the next older snapshot on this node's disk.
func (g *guardedFSM) Restore(snapshot io.ReadCloser) error {
	if g.refused != nil {
		_ = snapshot.Close()
		return g.refused
	}
	value, found, whole := peekGuarded(snapshot, g.guard.Key)
	if found {
		if err := g.guard.Accept(value); err != nil {
			_ = snapshot.Close()
			if g.running.Load() {
				return g.stop(err)
			}
			g.skipped = &RefusedError{Reason: err}
			return g.skipped
		}
	}
	if err := g.BatchingFSM.Restore(whole); err != nil {
		return err
	}
	if found {
		g.guard.Applied(value)
	}
	return nil
}

func (g *guardedFSM) stop(reason error) error {
	g.refused = &RefusedError{Reason: reason}
	g.guard.Refused(reason)
	return g.refused
}

// explain adds to a failed start why the snapshots on this node's disk were
// refused; hashicorp/raft only reports that none could be loaded.
func (g *guardedFSM) explain(err error) error {
	if g == nil || g.skipped == nil {
		return err
	}
	return fmt.Errorf("%w: %w", err, g.skipped)
}

// peekGuarded returns the value of key when it is the first entry of a
// snapshot stream, and a reader that yields the whole stream again. A stream
// it cannot read is left to the state machine, which reports what is wrong
// with it.
func peekGuarded(snapshot io.ReadCloser, key []byte) (value []byte, found bool, whole io.ReadCloser) {
	var seen bytes.Buffer
	if entries, err := statestream.NewReader(io.TeeReader(snapshot, &seen)); err == nil {
		first, v, err := entries.Next()
		if err == nil && bytes.Equal(first, key) {
			value, found = v, true
		}
	}
	whole = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(&seen, snapshot), snapshot}
	return value, found, whole
}

// SetGuarded replicates a write of the guarded key (Config.Guard) and waits
// until this node has applied it. epoch is the leadership in which the value
// was decided (LeadershipEpoch). In any other one the write is refused as not
// written, because another leader may have written the key in between. A
// failure is an ApplyError.
//
// The write is a log entry of its own, never merged with others. The state
// machine behind the guard applies it like any other entry.
func (d *DB) SetGuarded(value []byte, epoch uint64) error {
	if d.cfg.Guard == nil {
		return errNoGuard
	}
	if !d.IsLeader() || d.LeadershipEpoch() != epoch {
		return notWritten(ErrNotLeader)
	}
	b := d.pebble.NewBatch()
	defer func() { _ = b.Close() }()
	if err := b.Set(d.cfg.Guard.Key, value, nil); err != nil {
		return fmt.Errorf("guarded write: %w", err)
	}
	entry := hraft.Log{Data: bytes.Clone(b.Repr()), Extensions: bytes.Clone(value)}
	return applyResult(d.raft.ApplyLog(entry, d.cfg.applyTimeout()))
}

// Members returns the ID of every server in the group's latest
// configuration, voters or not, this node included.
func (d *DB) Members() ([]string, error) {
	members, err := d.Configuration()
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(members))
	for i, m := range members {
		ids[i] = m.ID
	}
	return ids, nil
}

// HasState reports whether a store has ever been part of a Raft group. The term says
// it: whoever forms a group, votes or gets anything is in term 1 or a later one. A
// node that has only started has no more than term 0 on record, which hashicorp/raft
// writes when it opens.
func HasState(db *pebbledb.DB) (bool, error) {
	term, err := (&stableStore{pebble: db}).GetUint64(termKey)
	if err != nil {
		return false, fmt.Errorf("look for raft state: %w", err)
	}
	return term > 0, nil
}
