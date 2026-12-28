package metrics

import (
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// RaftGroup is what a node knows of the Raft group of one shard at one moment.
type RaftGroup struct {
	// Leader says that this node leads the group.
	Leader bool
	Term   uint64
	// LastContact is how long ago this node heard from the leader, and zero on
	// the leader. A node that has heard from none counts from its start.
	LastContact time.Duration
	// CommitIndex is the last log entry this node knows to be committed, and
	// AppliedIndex the last one whose writes are in its store.
	CommitIndex  uint64
	AppliedIndex uint64
	// SnapshotAt is when the newest snapshot on this node was taken, the zero
	// time when there is none.
	SnapshotAt time.Time
	// Voters is how many members of the group vote, by the configuration the
	// group uses at this moment.
	Voters int
}

// RaftHandovers counts the shards that this node wanted to hand to another one, by
// why it wanted to and what became of it.
var RaftHandovers = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: namespace, Name: "raft_handovers_total",
	Help: "Shards this node was to hand over to another node, by the reason and by the outcome: moved, failed (the shard took no writes for a moment, and the other node does not lead it) or waits (the other node could not take it now, and nothing was tried).",
}, []string{shardLabel, labelReason, labelOutcome})

func init() { prometheus.MustRegister(RaftHandovers) }

func raftDesc(name, help string) *prometheus.Desc {
	return prometheus.NewDesc(prometheus.BuildFQName(namespace, "raft", name), help, []string{shardLabel}, nil)
}

var (
	raftIsLeader     = raftDesc("is_leader", "1 on the node that leads the Raft group of a shard, 0 on every other node. The sum over the nodes is 1 while the shard has a leader.")
	raftTerm         = raftDesc("term", "Current term of the Raft group of a shard; every election raises it.")
	raftLastContact  = raftDesc("last_contact_seconds", "Seconds since this node heard from the leader of a shard, 0 on the leader itself. A node that has heard from none counts from its start.")
	raftCommitIndex  = raftDesc("commit_index", "Last entry of the Raft log of a shard that this node knows to be committed.")
	raftAppliedIndex = raftDesc("applied_index", "Last entry of the Raft log of a shard whose writes are in the store of this node. 0 while a snapshot from the leader replaces the store, and in a group without any write once its log is cut.")
	raftSnapshotAge  = raftDesc("last_snapshot_age_seconds", "Seconds since the newest Raft snapshot of a shard on this node was taken; absent while there is none. A shard with few writes keeps an old one.")
	raftPeers        = raftDesc("peers", "Voting members of the Raft group of a shard, this node included, by the configuration the group uses now.")
)

// raftCollector asks for the state of the groups on every scrape, so a new
// leader shows in the first scrape after the election.
type raftCollector struct {
	groups func() []RaftGroup
}

// NewRaftCollector returns the collector for the Raft groups of one node.
// groups lists them by shard. It is called on every scrape, so it must not
// wait for another node or for the disk.
func NewRaftCollector(groups func() []RaftGroup) prometheus.Collector {
	return raftCollector{groups: groups}
}

// Describe sends the descriptors of the Raft metrics.
func (c raftCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, desc := range []*prometheus.Desc{raftIsLeader, raftTerm, raftLastContact, raftCommitIndex, raftAppliedIndex, raftSnapshotAge, raftPeers} {
		ch <- desc
	}
}

// Collect sends the state of every group as it is now.
func (c raftCollector) Collect(ch chan<- prometheus.Metric) {
	for shard, group := range c.groups() {
		gauge := func(desc *prometheus.Desc, value float64) {
			ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, value, strconv.Itoa(shard))
		}
		leads := 0.0
		if group.Leader {
			leads = 1
		}
		gauge(raftIsLeader, leads)
		gauge(raftTerm, float64(group.Term))
		gauge(raftLastContact, group.LastContact.Seconds())
		gauge(raftCommitIndex, float64(group.CommitIndex))
		gauge(raftAppliedIndex, float64(group.AppliedIndex))
		gauge(raftPeers, float64(group.Voters))
		if !group.SnapshotAt.IsZero() {
			// The clock may have been set back since the snapshot.
			gauge(raftSnapshotAge, max(time.Since(group.SnapshotAt).Seconds(), 0))
		}
	}
}
