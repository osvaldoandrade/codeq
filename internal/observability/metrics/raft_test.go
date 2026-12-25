package metrics

import (
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// gauges gathers a registry and returns the value of every gauge, by name and
// by the values of its labels.
func gauges(t *testing.T, registry *prometheus.Registry) map[string]float64 {
	t.Helper()
	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	got := map[string]float64{}
	for _, family := range families {
		for _, sample := range family.GetMetric() {
			name := []string{family.GetName()}
			for _, label := range sample.GetLabel() {
				name = append(name, label.GetValue())
			}
			got[strings.Join(name, " ")] = sample.GetGauge().GetValue()
		}
	}
	return got
}

func TestRaftCollectorReportsTheGroupsAsTheyAre(t *testing.T) {
	groups := []RaftGroup{
		{Leader: true, Term: 7, CommitIndex: 120, AppliedIndex: 118, Voters: 3},
		{Term: 4, LastContact: 1500 * time.Millisecond, CommitIndex: 60, AppliedIndex: 60, Voters: 3, SnapshotAt: time.Now().Add(-time.Hour)},
	}
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(NewRaftCollector(func() []RaftGroup { return groups }))

	got := gauges(t, registry)
	if age := got["codeq_raft_last_snapshot_age_seconds 1"]; age < 3600 || age > 3700 {
		t.Errorf("the age of a snapshot taken an hour ago = %v", age)
	}
	delete(got, "codeq_raft_last_snapshot_age_seconds 1")
	want := map[string]float64{
		"codeq_raft_is_leader 0": 1, "codeq_raft_is_leader 1": 0,
		"codeq_raft_term 0": 7, "codeq_raft_term 1": 4,
		"codeq_raft_last_contact_seconds 0": 0, "codeq_raft_last_contact_seconds 1": 1.5,
		"codeq_raft_commit_index 0": 120, "codeq_raft_commit_index 1": 60,
		"codeq_raft_applied_index 0": 118, "codeq_raft_applied_index 1": 60,
		"codeq_raft_peers 0": 3, "codeq_raft_peers 1": 3,
	}
	if !maps.Equal(got, want) {
		t.Errorf("gathered %v, want %v", got, want)
	}

	// The next scrape shows what is true then, a clock that was set back
	// included.
	groups[0].Leader, groups[1].Leader = false, true
	groups[1].SnapshotAt = time.Now().Add(time.Hour)
	got = gauges(t, registry)
	if got["codeq_raft_is_leader 0"] != 0 || got["codeq_raft_is_leader 1"] != 1 || got["codeq_raft_last_snapshot_age_seconds 1"] != 0 {
		t.Errorf("after a change: %v", got)
	}
}
