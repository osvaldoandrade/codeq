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

// Two of three nodes are lost, and the third leaves one after the other behind. It
// can be told the same again, which counts from then on.
func TestARecoveryAddsUp(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	ends := []Entry{{Index: 20, Term: 3}, {Index: 9, Term: 4}}
	groups := []Stalled{stalled(ends[0], "n1", "n2", "n3"), stalled(ends[1], "n1", "n2", "n3")}
	one, changed, err := Recovery{}.Without("n3", "n1", groups, at)
	if want := (Recovery{Lost: []string{"n3"}, Ends: ends, At: at}); err != nil || !changed || !reflect.DeepEqual(one, want) {
		t.Fatalf("without n3: %+v, %v, %v", one, changed, err)
	}
	later := at.Add(orderLasts)
	both, changed, err := one.Without("n2", "n1", groups, later)
	if want := (Recovery{Lost: []string{"n2", "n3"}, Ends: ends, At: later}); err != nil || !changed || !reflect.DeepEqual(both, want) {
		t.Fatalf("without n2 as well: %+v, %v, %v", both, changed, err)
	}
	if !both.Leaves("n2") || both.Leaves("n1") {
		t.Errorf("the recovery leaves the wrong nodes behind: %+v", both)
	}
	again, changed, err := both.Without("n2", "n1", groups, later.Add(time.Minute))
	if want := (Recovery{Lost: both.Lost, Ends: ends, At: later.Add(time.Minute)}); err != nil || changed || !reflect.DeepEqual(again, want) {
		t.Errorf("without n2 again: %+v, %v, %v", again, changed, err)
	}
	if same, changed, err := both.Without("n9", "n1", groups, later); err != nil || changed || !reflect.DeepEqual(same, both) {
		t.Errorf("without a stranger: %+v, %v, %v; want no change", same, changed, err)
	}

	stored, err := json.Marshal(both)
	want := `{"lost":["n2","n3"],"ends":[{"index":20,"term":3},{"index":9,"term":4}],"at":"2026-12-01T11:00:00Z"}`
	if err != nil || string(stored) != want {
		t.Errorf("stored as %s (%v)\nwant %s", stored, err, want)
	}
}

// A log that has moved on has had a leader since, so the others were not lost,
// and what was planned for them must not come back with the next request. An order
// that is old counts for as little: nobody knows what happened since.
func TestWhenARecoveryIsVoid(t *testing.T) {
	t.Parallel()
	at := time.Now()
	before := []Stalled{stalled(Entry{Index: 20, Term: 3}, "n1", "n2", "n3"), stalled(Entry{Index: 9, Term: 4}, "n1", "n2", "n3")}
	plan, _, err := Recovery{}.Without("n3", "n1", before, at)
	if err != nil {
		t.Fatal(err)
	}
	if reason := plan.Void(Ends(before), at.Add(orderLasts)); reason != "" {
		t.Errorf("within an hour the recovery is void: %s", reason)
	}
	for _, tc := range []struct {
		name   string
		last   Entry
		now    time.Time
		reason string
	}{
		{"a new entry", Entry{Index: 10, Term: 5}, at, logMovedOn},
		{"another entry in its place", Entry{Index: 9, Term: 5}, at, logMovedOn},
		{"an old order", Entry{Index: 9, Term: 4}, at.Add(orderLasts + time.Second), "and that counts for 1h0m0s"},
		{"a clock that went back", Entry{Index: 9, Term: 4}, at.Add(-time.Second), "and that counts for 1h0m0s"},
	} {
		after := []Stalled{before[0], stalled(tc.last, "n1", "n2", "n3")}
		if reason := plan.Void(Ends(after), tc.now); !strings.HasSuffix(reason, tc.reason) {
			t.Errorf("%s: %q", tc.name, reason)
		}
		next, changed, err := plan.Without("n2", "n1", after, tc.now)
		if err != nil || !changed || !reflect.DeepEqual(next.Lost, []string{"n2"}) {
			t.Errorf("%s: the next one = %+v, %v, %v; want one without n2 only", tc.name, next, changed, err)
		}
		if same, changed, err := plan.Without("n9", "n1", after, tc.now); err != nil || changed || same.Lost != nil {
			t.Errorf("%s: a request for a stranger = %+v, %v, %v; want nothing", tc.name, same, changed, err)
		}
	}
	if plan.Void(Ends(before[:1]), at) == "" {
		t.Error("the recovery counts for fewer groups than it was planned for")
	}
}

// The voters that are left go on. A member that has no vote in one of the groups is
// not waited for.
func TestWhoStays(t *testing.T) {
	t.Parallel()
	groups := []Stalled{stalled(Entry{Index: 5, Term: 1}, "n3", "n1", "n2", "n4", "n5"), stalled(Entry{Index: 6, Term: 1}, "n1", "n2", "n3", "n4")}
	groups[1].Servers[3].Voter = false
	if stay := strings.Join(Staying(groups, []string{"n2", "n9"}), " "); stay != "n1 n3" {
		t.Errorf("without n2 stay %s", stay)
	}
	if stay := Staying(groups, []string{"n1", "n2", "n3"}); stay != nil {
		t.Errorf("without all voters stay %s", stay)
	}
	if left := ids(groups[0].Only([]string{"n1", "n3"})); left != "n3 n1" {
		t.Errorf("the first group goes on with %s", left)
	}
	if all := ids(groups[0].Servers); all != "n3 n1 n2 n4 n5" {
		t.Errorf("the group has %s", all)
	}
}

// Whoever answers for a lost member is that member, unless it says otherwise. One
// that has no data of the cluster is lost all the same.
func TestCheckLost(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		id, cluster string
		lost        bool
	}{
		{"n2", "ours", false},
		{"", "", false},
		{"n9", "ours", true},
		{"n2", "", true},
		{"n2", "theirs", true},
	} {
		err := CheckLost("n2", "http://n2", "ours", clusterversion.Report{NodeID: tc.id, ClusterID: tc.cluster})
		if tc.lost != (err == nil) {
			t.Errorf("%q of the cluster %q answers for n2: %v", tc.id, tc.cluster, err)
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
		_, _, err := Recovery{}.Without(tc.lost, "n1", tc.groups, time.Now())
		var refused *NotLostError
		if !errors.As(err, &refused) || !strings.Contains(err.Error(), tc.reason) || domain.CodeOf(err) != domain.ErrMemberRefused.Code {
			t.Errorf("%s: error = %v (%s), want %q", tc.name, err, domain.CodeOf(err), tc.reason)
		}
	}
}
