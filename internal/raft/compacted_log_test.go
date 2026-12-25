package raft

import (
	"testing"

	hraft "github.com/hashicorp/raft"
)

// readLog counts how often an entry of the log is asked for.
type readLog struct {
	hraft.LogStore
	reads int
}

func (l *readLog) GetLog(index uint64, entry *hraft.Log) error {
	l.reads++
	return l.LogStore.GetLog(index, entry)
}

// A node cuts its log behind its own snapshots. When it falls too far behind
// later and gets a snapshot from the leader, the entries that it has cut off are
// in neither the log nor the store while the state is replaced.
func TestTheStateMachineHoldsNothingWhileASnapshotReplacesACompactedLog(t *testing.T) {
	h := history{}.extend(1, 60)
	n := newDiskNode(t, false)
	defer n.close(t)
	n.append(t, h[:40]...)
	n.commit(t, 40)
	n.snapshot(t, 1)
	if err := n.logs.DeleteRange(1, 30); err != nil { // what Raft does after a snapshot
		t.Fatal(err)
	}
	if err := n.keepSnapshot(55, 1, h[:55].snapshotAt(t)); err != nil {
		t.Fatal(err)
	}
	counted := &readLog{LogStore: n.logs}
	n.fsm.log = counted
	empty := false
	n.fsm.applied = func(writes []byte) {
		if writes == nil && !empty { // the state has just been emptied
			empty = true
			// One look is enough, wherever the log begins.
			if got := n.fsm.holdsUpTo(n.handed); got != 0 || counted.reads != 1 {
				t.Errorf("the empty state holds the entries up to %d of %d after %d reads of the log", got, n.handed, counted.reads)
			}
		}
	}
	n.install(t)
	if !empty {
		t.Fatal("the snapshot was put over the old state")
	}
}
