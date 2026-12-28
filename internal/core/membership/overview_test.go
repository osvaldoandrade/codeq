package membership

import (
	"encoding/json"
	"slices"
	"testing"
)

// The leader of a group knows how the others are, and every member how far it
// is itself. The overview takes each from the one who knows.
func TestNewOverview(t *testing.T) {
	t.Parallel()
	since := func(ms int64) *int64 { return &ms }
	members := func(known bool) []Server {
		servers := []Server{{ID: "n1", RaftAddr: "host-1:7000", Voter: true}, {ID: "n2", RaftAddr: "host-2:7000", Voter: true}, {ID: "n4", RaftAddr: "host-4:7000"}}
		if known {
			servers[0].LastContactMs, servers[1].LastContactMs = since(0), since(12)
		}
		return servers
	}
	own := Node{ID: "n1", Cluster: "c", Awaited: []string{"n2"}, Groups: []Group{
		{Number: 0, Leader: "n1", AppliedIndex: 20, Servers: members(true)},
		{Number: 1, Leader: "n2", AppliedIndex: 30, Servers: members(false)},
		{Number: 2, AppliedIndex: 40, Servers: members(false)},
	}}
	other := Node{ID: "n2", Cluster: "c", Groups: []Group{
		{Number: 0, Leader: "n1", AppliedIndex: 19, Servers: members(false)},
		{Number: 1, Leader: "n2", AppliedIndex: 31, Servers: members(true)},
	}}
	records := map[string]Member{
		"n1": {ID: "n1"}, "n2": {ID: "n2"},
		"n6": {ID: "n6", RaftAddr: "host-6:7000", HTTPAddr: "http://host-6"}, "n5": {ID: "n5", RaftAddr: "host-5:7000", HTTPAddr: "http://host-5"},
	}
	address := func(id string) string {
		if id == "n4" {
			return ""
		}
		return "http://" + id
	}
	o := NewOverview(own, map[string]Report{"n2": {Node: other}, "n4": {Problem: "its HTTP address is not known"}}, address, records)

	if o.Cluster != "c" || len(o.Groups) != 3 || !slices.Equal(o.Awaited, []string{"n2"}) {
		t.Fatalf("overview = %+v", o)
	}
	if got := []string{o.Groups[0].Leader, o.Groups[1].Leader, o.Groups[2].Leader}; !slices.Equal(got, []string{"n1", "n2", ""}) {
		t.Errorf("leaders = %q", got)
	}
	if len(o.Leftover) != 2 || o.Leftover[0].ID != "n5" || o.Leftover[1].ID != "n6" {
		t.Errorf("leftover = %+v, want the two records without a member", o.Leftover)
	}
	got, err := json.Marshal(o.Groups[1])
	if err != nil {
		t.Fatal(err)
	}
	want := `{"group":1,"leader":"n2","members":[` +
		`{"id":"n1","raftAddr":"host-1:7000","httpAddr":"http://n1","suffrage":"voter","leader":false,"lastContactMs":0,"appliedIndex":30},` +
		`{"id":"n2","raftAddr":"host-2:7000","httpAddr":"http://n2","suffrage":"voter","leader":true,"lastContactMs":12,"appliedIndex":31},` +
		`{"id":"n4","raftAddr":"host-4:7000","httpAddr":"","suffrage":"non-voter","leader":false,"problem":"its HTTP address is not known"}]}`
	if string(got) != want {
		t.Errorf("group 1 = %s\nwant %s", got, want)
	}
	// Nobody leads the last group, and n2 reports fewer groups than it should.
	for _, m := range o.Groups[2].Members {
		if m.Leader || m.LastContactMs != nil || (m.AppliedIndex != nil) != (m.ID == "n1") {
			t.Errorf("a member of the group without a leader: %+v", m)
		}
	}
	if got := slices.Collect(own.Members()); !slices.Equal(got, []string{"n1", "n2", "n4"}) {
		t.Errorf("members = %q", got)
	}
}

// A voter that has lost its data directory answers, and waits to be added. The
// overview says what to do about it. A node that is being added waits too, as it should.
func TestTheOverviewNamesAVoterThatLostItsState(t *testing.T) {
	t.Parallel()
	servers := []Server{{ID: "n1", Voter: true}, {ID: "n2", Voter: true}, {ID: "n4"}}
	empty := Report{Node: Node{Joining: true, Groups: []Group{{}}}}
	o := NewOverview(Node{ID: "n1", Groups: []Group{{Leader: "n1", Servers: servers}}}, map[string]Report{"n2": empty, "n4": empty}, func(string) string { return "" }, nil)
	for id, want := range map[int]string{0: "", 1: "it votes in group 0 and its data directory was empty when it started; remove n2 first, then add it", 2: ""} {
		if m := o.Groups[0].Members[id]; m.Problem != want {
			t.Errorf("the problem of %s is %q, want %q", m.ID, m.Problem, want)
		}
	}
}

// Whoever has the token of an operator can send this message, so a node believes
// no more of it than what can have happened.
func TestWhichTransferANodeKeepsARecordOf(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		t    Transferred
		want string
	}{
		{"one group", Transferred{Cluster: "c", Groups: 1}, ""},
		{"every group", Transferred{Cluster: "c", Groups: 4}, ""},
		{"no group", Transferred{Cluster: "c"}, "'groups' must be a number from 1 to 4"},
		{"more groups than there are", Transferred{Cluster: "c", Groups: 5}, "'groups' must be a number from 1 to 4"},
		{"another cluster", Transferred{Cluster: "d", Groups: 1}, `the step is for cluster "d" and this node belongs to cluster "c"`},
	} {
		got := ""
		if err := tc.t.Check("c", 4); err != nil {
			got = err.Error()
		}
		if got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}
