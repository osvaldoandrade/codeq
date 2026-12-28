package raft

import (
	"errors"
	"sync"

	hraft "github.com/hashicorp/raft"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// lead is what the leaders of the group have said about its log.
//
// hashicorp/raft forgets a part of it: the commit index of a follower stops at the
// last entry in its own log, so a node whose log is short looks up to date.
type lead struct {
	mu sync.Mutex
	// commit is the newest entry that a leader has called committed, and term the
	// one of the last leader that has named an entry. Both are zero until then.
	commit, term uint64
}

// hear remembers how far the log is committed, if the request says it. The
// entries do, and a leader that has none to send says it all the same after
// Config.CommitMS. A heartbeat does not.
func (l *lead) hear(request any) {
	r, ok := request.(*hraft.AppendEntriesRequest)
	if !ok || r.LeaderCommitIndex == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	// What one leader has committed stays committed. The next one may not know yet.
	l.commit, l.term = max(l.commit, r.LeaderCommitIndex), max(l.term, r.Term)
}

// committed returns the newest entry that a leader has called committed, and the
// term of the last leader that has named one.
func (l *lead) committed() (index, term uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.commit, l.term
}

// ErrLeaderSilent is why a node cannot say how far it is behind: the leader of
// its term has not told it yet how far the log is committed.
var ErrLeaderSilent = errors.New("the leader has not said yet how far the log is")

// SnapshotLoadingError is what a node answers while a snapshot replaces the state
// of a shard. The store holds none of it then, or a part.
type SnapshotLoadingError struct{}

func (*SnapshotLoadingError) Error() string {
	return "this node is loading a snapshot of the shard"
}

// Unwrap gives the error the code domain.ErrLeaderUnavailable: nothing was
// written, and the client repeats the request, to another node when it knows one.
func (e *SnapshotLoadingError) Unwrap() error {
	return domain.ErrLeaderUnavailable.Withf("%s", e.Error())
}

// View returns a number that changes when the state of the group is replaced, and
// a SnapshotLoadingError while that goes on. A read of the store is good if View
// returns the same number before and after it.
func (d *DB) View() (uint64, error) {
	view := d.fsm.view.Load()
	if unfinished(view) {
		return 0, &SnapshotLoadingError{}
	}
	return view, nil
}

// Behind returns how many entries of the log of its group the store of this node
// lacks. It fails while the node cannot tell, with ErrLeaderSilent or a
// SnapshotLoadingError.
func (d *DB) Behind() (uint64, error) {
	view, err := d.View()
	if err != nil {
		return 0, err
	}
	end, err := d.end()
	if err != nil {
		return 0, err
	}
	applied := d.fsm.holdsUpTo(d.raft.AppliedIndex())
	if after, err := d.View(); err != nil || after != view {
		return 0, &SnapshotLoadingError{}
	}
	return end - min(applied, end), nil
}

// end returns the entry that the store of a node has when it is up to date.
func (d *DB) end() (uint64, error) {
	if d.IsLeader() {
		// A leader has every entry that is committed, and learns which ones are
		// when it has committed one of its own. After that only one write at a time
		// is in its log and not committed (applyLoop).
		return d.raft.LastIndex(), nil
	}
	// A node that has never heard from anybody is in term zero.
	index, term := d.hearing.lead.committed()
	if index == 0 || term != d.raft.CurrentTerm() {
		return 0, ErrLeaderSilent
	}
	return index, nil
}
