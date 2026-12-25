package membership

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// stalled is a group of the given voters that has been without a leader for
// long enough.
func stalled(last Entry, voters ...string) Stalled {
	g := Stalled{Silent: LostAfter, Last: last}
	for _, id := range voters {
		g.Servers = append(g.Servers, Server{ID: id, RaftAddr: id + ":7000", Voter: true})
	}
	return g
}

func ids(servers []Server) string {
	var all []string
	for _, s := range servers {
		all = append(all, s.ID)
	}
	return strings.Join(all, " ")
}

// A quorum is lost when no group has had a leader for a while. One that has a
// leader shows that enough members are there for all of them.
func TestLostQuorum(t *testing.T) {
	t.Parallel()
	silent := func(all ...time.Duration) []Stalled {
		var groups []Stalled
		for _, s := range all {
			groups = append(groups, Stalled{Silent: s})
		}
		return groups
	}
	for _, tc := range []struct {
		name   string
		groups []Stalled
		want   bool
	}{
		{"every group is silent", silent(LostAfter, LostAfter+time.Second), true},
		{"one has a leader", silent(LostAfter, 0), false},
		{"one may still elect one", silent(LostAfter-time.Millisecond, LostAfter), false},
	} {
		if got := LostQuorum(tc.groups); got != tc.want {
			t.Errorf("%s: LostQuorum = %v", tc.name, got)
		}
	}
}

// Two of three nodes are lost, and the third leaves one after the other behind.
func TestARecoveryAddsUp(t *testing.T) {
	t.Parallel()
	groups := []Stalled{stalled(Entry{Index: 20, Term: 3}, "n1", "n2", "n3"), stalled(Entry{Index: 9, Term: 4}, "n1", "n2", "n3")}
	one, changed, err := Recovery{}.Without("n3", "n1", groups)
	if err != nil || !changed || ids(one.Groups[0].Servers) != "n1 n2" || ids(one.Groups[1].Servers) != "n1 n2" {
		t.Fatalf("without n3: %+v, %v, %v", one, changed, err)
	}
	both, changed, err := one.Without("n2", "n1", groups)
	if err != nil || !changed || !reflect.DeepEqual(both.Lost, []string{"n2", "n3"}) || ids(both.Groups[0].Servers) != "n1" {
		t.Fatalf("without n2 as well: %+v, %v, %v", both, changed, err)
	}
	if !both.Fits([]Entry{{Index: 20, Term: 3}, {Index: 9, Term: 4}}) || !both.Leaves("n2") || both.Leaves("n1") {
		t.Errorf("the recovery does not fit the groups it was made for: %+v", both)
	}
	if ids(groups[0].Servers) != "n1 n2 n3" {
		t.Errorf("the plan has changed the group: %s", ids(groups[0].Servers))
	}
	for _, again := range []string{"n2", "n9"} {
		same, changed, err := both.Without(again, "n1", groups)
		if err != nil || changed || !reflect.DeepEqual(same, both) {
			t.Errorf("without %s: %+v, %v, %v; want no change", again, same, changed, err)
		}
	}

	stored, err := json.Marshal(both)
	want := `{"lost":["n2","n3"],"groups":[{"last":{"index":20,"term":3},"servers":[{"id":"n1","raftAddr":"n1:7000","voter":true}]},` +
		`{"last":{"index":9,"term":4},"servers":[{"id":"n1","raftAddr":"n1:7000","voter":true}]}]}`
	if err != nil || string(stored) != want {
		t.Errorf("stored as %s (%v)\nwant %s", stored, err, want)
	}
}

// A log that has moved on has had a leader since, so the others were not lost,
// and what was planned for them must not come back with the next request.
func TestARecoveryIsVoidOnceALogHasMovedOn(t *testing.T) {
	t.Parallel()
	before := []Stalled{stalled(Entry{Index: 20, Term: 3}, "n1", "n2", "n3"), stalled(Entry{Index: 9, Term: 4}, "n1", "n2", "n3")}
	plan, _, err := Recovery{}.Without("n3", "n1", before)
	if err != nil {
		t.Fatal(err)
	}
	for name, last := range map[string]Entry{"a new entry": {Index: 10, Term: 5}, "another entry in its place": {Index: 9, Term: 5}} {
		after := []Stalled{before[0], stalled(last, "n1", "n2", "n3")}
		if plan.Fits(Ends(after)) {
			t.Errorf("%s: the recovery still counts", name)
		}
		next, changed, err := plan.Without("n2", "n1", after)
		if err != nil || !changed || !reflect.DeepEqual(next.Lost, []string{"n2"}) || ids(next.Groups[0].Servers) != "n1 n3" {
			t.Errorf("%s: the next one = %+v, %v, %v; want one without n2 only", name, next, changed, err)
		}
		if same, changed, err := plan.Without("n9", "n1", after); err != nil || changed || same.Lost != nil {
			t.Errorf("%s: a request for a stranger = %+v, %v, %v; want nothing", name, same, changed, err)
		}
	}
	if plan.Fits(Ends(before[:1])) {
		t.Error("the recovery counts for fewer groups than it was planned for")
	}
}

// Whoever answers for a lost member is that member, unless it says otherwise.
func TestCheckLost(t *testing.T) {
	t.Parallel()
	for answers, lost := range map[string]bool{"n2": false, "": false, "n9": true} {
		err := CheckLost("n2", "http://n2", clusterversion.Report{NodeID: answers})
		if lost != (err == nil) {
			t.Errorf("%q answers for n2: %v", answers, err)
		}
	}
}

// The node that goes on has to hold the state of every group, and it cannot
// leave itself behind.
func TestWhoCannotGoOnAlone(t *testing.T) {
	t.Parallel()
	learner := stalled(Entry{Index: 5, Term: 1}, "n1", "n2")
	learner.Servers[0].Voter = false
	for _, tc := range []struct {
		name, lost, reason string
		groups             []Stalled
	}{
		{"the node itself", "n1", "n1 cannot be left behind as a lost member: it is the node that was asked", []Stalled{stalled(Entry{Index: 5, Term: 1}, "n1", "n2")}},
		{"a node without a vote", "n2", "n1 was asked, which has no vote in group 1", []Stalled{stalled(Entry{Index: 5, Term: 1}, "n1", "n2"), learner}},
		{"a node that left one group", "n2", "n1 was asked, which has no vote in group 0", []Stalled{stalled(Entry{Index: 5, Term: 1}, "n2", "n3"), stalled(Entry{Index: 5, Term: 1}, "n1", "n2")}},
	} {
		_, _, err := Recovery{}.Without(tc.lost, "n1", tc.groups)
		var refused *NotLostError
		if !errors.As(err, &refused) || !strings.Contains(err.Error(), tc.reason) || domain.CodeOf(err) != domain.ErrMemberRefused.Code {
			t.Errorf("%s: error = %v (%s), want %q", tc.name, err, domain.CodeOf(err), tc.reason)
		}
	}
}
