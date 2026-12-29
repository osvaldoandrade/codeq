package raft

import hraft "github.com/hashicorp/raft"

// joinSnapshot changes a request whose entries follow the newest snapshot of this
// node, so that Raft takes them.
//
// A request names the entry before those that it brings, and a node takes them only
// if it has that one. The last entry of a snapshot is not in the log of a node that
// got it from the leader, and hashicorp/raft remembers it only while the node has
// nothing after it. So a leader could not repeat the first entries after a
// snapshot, which it does when it got no answer to them. The node refused them,
// got the same snapshot once more, and refused them again, until the leader had a
// newer one.
//
// What this node has applied is committed, so the leader has the same entry there.
// The request goes on without the name of it, like one that begins with the first
// entry of the log.
func (d *DB) joinSnapshot(request *hraft.AppendEntriesRequest) {
	last := d.snaps.latest.Load()
	if request.PrevLogEntry == 0 || request.PrevLogEntry != last.index || request.PrevLogTerm != last.term {
		return
	}
	// A snapshot can lie on the disk without having been loaded: this node is about
	// to load it, or could not.
	<-d.started
	if d.raft.AppliedIndex() >= last.index {
		request.PrevLogEntry, request.PrevLogTerm = 0, 0
	}
}
