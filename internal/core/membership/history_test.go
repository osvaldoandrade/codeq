package membership

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
)

func TestTheTermsOfAHistory(t *testing.T) {
	t.Parallel()
	for _, began := range []uint64{0, 1_798_000_000_000_000} {
		for since, losses := range map[uint64][]string{0: nil, 1 << 26: {"n3"}, 3 << 26: {"n3", "n4", "n4"}} {
			if got := (History{Began: began, Losses: losses}).Since(); got != began+since {
				t.Errorf("after the losses %q the terms begin %d after the first one, want %d", losses, got-began, since)
			}
		}
	}
	for stayed, phase := range map[string]Phase{"n1": "", "n1 n2": Awaiting} {
		h := History{Losses: []string{"n3"}, Stayed: strings.Fields(stayed), Phase: Recovering}
		if got, want := h.Recovered(), (History{Losses: h.Losses, Stayed: h.Stayed, Phase: phase}); !reflect.DeepEqual(got, want) {
			t.Errorf("once the groups of one of %q go on: %+v, want %+v", stayed, got, want)
		}
	}
}

// The nodes of a cluster that is restored from a backup, and those of every cluster
// that was restored before it, are in earlier terms than the new one.
func TestTheFirstTermOfARestoredCluster(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 25, 20, 0, 0, 0, time.UTC)
	micro := uint64(now.UnixMicro())
	for name, tc := range map[string]struct {
		now      time.Time
		captured uint64
		want     uint64
	}{
		"a backup of a node without Raft": {now, 0, micro},
		"a backup of a cluster":           {now, 3, micro},
		"a clock that is ahead":           {now.AddDate(10, 0, 0), 3, uint64(now.AddDate(10, 0, 0).UnixMicro())},
		// The backup is of a cluster that was restored later than now, by the clock of
		// this machine. It may have held elections since the capture.
		"a clock that is behind": {now, micro + 2, micro + 2 + 1<<26},
		"a clock before 1970":    {time.Unix(-5, 0), 3, 3 + 1<<26},
	} {
		if got := Begin(tc.now, tc.captured); got.Since() != tc.want || len(got.Losses)+len(got.Stayed) != 0 || got.Phase != "" {
			t.Errorf("%s: the cluster begins with %+v, want the term %d", name, got, tc.want)
		}
	}
	if micro >= 1<<53 {
		t.Error("the term does not fit into a number of JSON")
	}

	// Another restore of the same backup, on another machine a moment later. The first
	// cluster has held a few elections since.
	if first, second := Begin(now, 3), Begin(now.Add(time.Millisecond), 3); second.Since() <= first.Since()+100 {
		t.Errorf("a millisecond later a cluster begins in term %d, and the one before began in %d", second.Since(), first.Since())
	}

	// It has lost two of three nodes since, and what was left as well.
	before := Begin(now, 3)
	before.Losses = []string{"n2", "n3"}
	if again := Begin(now.Add(5*time.Minute), 3); again.Since() <= before.Since() {
		t.Errorf("five minutes later a cluster begins in term %d, and the one before is in %d", again.Since(), before.Since())
	}
}

// says is what a node of the cluster says about its history: "losses/stayed".
func says(id, history string) clusterversion.Report {
	losses, stayed, _ := strings.Cut(history, "/")
	return clusterversion.Report{NodeID: id, ClusterID: "ours", Losses: strings.Fields(losses), Stayed: strings.Fields(stayed)}
}

// A node that starts knows its own data, what it was told and what the others say.
// Its groups have the voters n1 to n5, unless a case says otherwise.
func TestHowANodeGoesOn(t *testing.T) {
	t.Parallel()
	const own, everyone = "n2", "n1 n2 n3 n4 n5"
	for _, tc := range []struct {
		name string
		// losses are those the node knows, told what an operator told it, and
		// others what the ones say who answer.
		losses, told string
		others       map[string]string
		voters       string
		want         string // "losses/stayed", or "" when it goes on as it was
		void         string
		err          string
	}{
		{name: "nothing has happened", others: map[string]string{"n1": "", "n3": ""}},
		{name: "it knows all that the others know", losses: "n9", others: map[string]string{"n1": "n9/n1 n2 n3"}},
		{name: "it was told, and nobody answers", told: "n3 n4 n5", want: "n3 n4 n5/n1 n2"},
		{name: "it was told, and another one has not gone on yet", told: "n3 n4 n5", others: map[string]string{"n1": ""}, want: "n3 n4 n5/n1 n2"},
		{name: "it was told, and is the only one", told: "n1 n3 n4 n5", want: "n1 n3 n4 n5/n2"},
		{name: "both were told", told: "n3 n4 n5", others: map[string]string{"n1": "n3 n4 n5/n1 n2"}, want: "n3 n4 n5/n1 n2"},
		{name: "nobody has told it", others: map[string]string{"n1": "n3 n4 n5/n1 n2"}, want: "n3 n4 n5/n1 n2"},
		{name: "it was told less", told: "n3", others: map[string]string{"n1": "n3 n4 n5/n1 n2"}, want: "n3 n4 n5/n1 n2"},
		{name: "it was told more", told: "n3 n4 n5", others: map[string]string{"n1": "n4 n5/n1 n2 n3"}, want: "n3 n4 n5/n1 n2"},
		{name: "two others know one loss each", others: map[string]string{"n1": "n4/n1 n2 n3 n5", "n3": "n5/n1 n2 n3 n4"}, want: "n4 n5/n1 n2 n3"},
		{name: "one is lost again after it was added again", losses: "n3 n4", told: "n3 n5 n1", want: "n1 n3 n3 n4 n5/n2 n4"},

		{name: "a lost one answers", told: "n3 n4 n5", others: map[string]string{"n4": ""}, void: "n4 answers"},
		{name: "a lost one answers, and the others have gone on without it", told: "n3 n4 n5", others: map[string]string{"n4": "", "n1": "n3 n4 n5/n1 n2"}, want: "n3 n4 n5/n1 n2"},
		{
			name: "a lost one answers whom the others still count on", told: "n3 n4 n5", others: map[string]string{"n5": "", "n1": "n3 n4/n1 n2 n5"},
			want: "n3 n4/n1 n2 n5", void: "n5 answers",
		},

		{name: "it was given up", others: map[string]string{"n1": "n2 n3 n4 n5/n1"}, err: "n1 has gone on without n2 "},
		{name: "it was given up after it was added again", losses: "n2 n3", others: map[string]string{"n1": "n2 n2 n3/n1"}, err: "n1 has gone on without n2 "},
		{name: "it was removed before the others were lost", told: "n3 n4 n5", others: map[string]string{"n1": "n3 n4 n5/n1"}, err: "n1 has gone on without n2 "},
		{
			name: "it has missed that n6 was added", told: "n1 n3 n4 n5", others: map[string]string{"n6": "n1 n3 n4 n5/n2 n6"},
			err: "n6 has gone on without the members that were lost for good, with n2, n6, and n2 would with n2: one of the two has missed a change",
		},
		{
			name: "it has no vote yet as far as it knows", others: map[string]string{"n1": "n3 n4 n5/n1 n2"}, voters: "n1 n3 n4 n5",
			err: "with n1, n2, and n2 would with n1: ",
		},
		{name: "it knows nobody who is left", others: map[string]string{"n6": "n3 n4 n5/n2 n6"}, voters: "n3 n4 n5", err: "and n2 would with nobody: "},
		{name: "it has no vote and nobody else has gone on", told: "n4 n5", voters: "n1 n3 n4 n5", err: "n4, n5 cannot be left behind as a lost member: n2 has no vote in one of the groups"},
	} {
		now := time.Now()
		groups := []Stalled{stalled(Entry{Index: 20, Term: 3}, strings.Fields(everyone)...), stalled(Entry{Index: 9, Term: 4}, strings.Fields(everyone)...)}
		if tc.voters != "" {
			groups[1] = stalled(groups[1].Last, strings.Fields(tc.voters)...)
		}
		h := History{Began: 40, Losses: strings.Fields(tc.losses)}
		s := Start{Own: says(own, tc.losses), Answers: map[string]clusterversion.Report{}, Now: now, Groups: func() ([]Stalled, error) { return groups, nil }}
		if tc.told != "" {
			s.Told = Recovery{Lost: strings.Fields(tc.told), Ends: Ends(groups), At: now}
			slices.Sort(s.Told.Lost)
		}
		for id, history := range tc.others {
			s.Answers[id] = says(id, history)
		}
		// Another cluster can have had losses as well.
		s.Answers["http://elsewhere"] = clusterversion.Report{NodeID: "n7", ClusterID: "theirs", Losses: []string{"n2", "n8"}, Stayed: []string{"n7"}}

		next, void, err := h.Next(s)
		want := h
		if tc.want != "" {
			r := says(own, tc.want)
			want = History{Began: 40, Losses: r.Losses, Stayed: r.Stayed, Phase: Recovering}
		}
		if !reflect.DeepEqual(next, want) || void != tc.void {
			t.Errorf("%s: %+v, void %q; want %+v, %q", tc.name, next, void, want, tc.void)
		}
		if (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: %v, want an error with %q", tc.name, err, tc.err)
		}
	}
}

// The stores are read only when something has happened, and an order counts only
// while they are as they were when it was given.
func TestWhatIsLeftIsReadWhenItMatters(t *testing.T) {
	t.Parallel()
	broken := errors.New("the store cannot be read")
	s := Start{Own: says("n1", ""), Now: time.Now(), Groups: func() ([]Stalled, error) { return nil, broken }}
	if next, void, err := (History{}).Next(s); err != nil || void != "" || !reflect.DeepEqual(next, History{}) {
		t.Errorf("without a reason: %+v, %q, %v", next, void, err)
	}
	s.Told = Recovery{Lost: []string{"n2"}, Ends: []Entry{{Index: 4, Term: 2}}, At: s.Now}
	if next, _, err := (History{}).Next(s); !errors.Is(err, broken) || !reflect.DeepEqual(next, History{}) {
		t.Errorf("with one: %+v, %v", next, err)
	}
	s.Groups = func() ([]Stalled, error) { return []Stalled{stalled(Entry{Index: 5, Term: 3}, "n1", "n2")}, nil }
	if next, void, err := (History{}).Next(s); err != nil || void != logMovedOn || !reflect.DeepEqual(next, History{}) {
		t.Errorf("after the log has moved on: %+v, %q, %v", next, void, err)
	}
}

// A member that stays counts as seen when it says who it is and has the same losses
// and the same members.
func TestUnseen(t *testing.T) {
	t.Parallel()
	own := says("n1", "n4 n5/n1 n2 n3")
	elsewhere := says("n2", "n4 n5/n1 n2 n3")
	elsewhere.ClusterID = "theirs"
	for _, tc := range []struct {
		name    string
		answers map[string]clusterversion.Report
		want    string
	}{
		{"nobody answers", nil, "n2 n3"},
		{"one was told less", map[string]clusterversion.Report{"n2": says("n2", "n4 n5/n1 n2 n3"), "n3": says("n3", "n4/n1 n2 n3 n5")}, "n3"},
		{"one was not told at all", map[string]clusterversion.Report{"n2": says("n2", ""), "n3": says("n3", "n4 n5/n1 n2 n3")}, "n2"},
		{"one has gone on with others", map[string]clusterversion.Report{"n2": says("n2", "n4 n5/n1 n2 n3"), "n3": says("n3", "n4 n5/n1 n3")}, "n3"},
		{"another cluster and another node", map[string]clusterversion.Report{"n2": elsewhere, "n3": says("n9", "n4 n5/n1 n2 n3")}, "n2 n3"},
		{"both have, one at the address of its setting raft.join", map[string]clusterversion.Report{"n3": says("n3", "n4 n5/n1 n2 n3"), "http://n2": says("n2", "n4 n5/n1 n2 n3")}, ""},
	} {
		if got := strings.Join(Unseen(own, tc.answers), " "); got != tc.want {
			t.Errorf("%s: unseen are %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := Unseen(says("n1", ""), nil); len(got) != 0 {
		t.Errorf("without a loss the node waits for %q", got)
	}
}

// Every node compares what it knows with what the others say while it runs, too.
func TestMissed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, own string
		others    map[string]string
		missed    string
		by        string // the node that has gone on without this one
	}{
		{"nobody was lost", "", map[string]string{"n1": "", "n3": ""}, "", ""},
		{"it is one of the lost", "", map[string]string{"n1": "n2 n3/n1", "n3": ""}, "", "n1"},
		{"it stays and was not told", "", map[string]string{"n1": "n3 n4 n5/n1 n2", "n3": ""}, "n3 n4 n5", ""},
		{"it was told less", "n3", map[string]string{"n1": "n3 n4/n1 n2"}, "n4", ""},
		{"it was told more", "n3 n4", map[string]string{"n1": "n3/n1 n2 n4"}, "", ""},
		{"each was told something else", "n3", map[string]string{"n1": "n4/n1 n2 n3", "n5": "n3 n4 n6/n1 n2 n5"}, "n4 n6", ""},
		{"nobody counts on it", "n3", map[string]string{"n1": "n3 n4/n1"}, "", "n1"},
		{"a node that was added later has heard of the losses", "", map[string]string{"n8": "n3 n4/"}, "", "n8"},
		{"another one was lost twice", "n3", map[string]string{"n1": "n3 n3/n1 n2"}, "n3", ""},
	} {
		own, answers := says("n2", tc.own), map[string]clusterversion.Report{"n9": {NodeID: "n9", Losses: []string{"n2"}}}
		for id, history := range tc.others {
			answers[id] = says(id, history)
		}
		missed, err := Missed(own, answers)
		var left *LeftBehindError
		if errors.As(err, &left) != (tc.by != "") || left != nil && *left != (LeftBehindError{ID: "n2", By: tc.by}) || strings.Join(missed, " ") != tc.missed {
			t.Errorf("%s: missed %q, %v", tc.name, missed, err)
		}
		if !slices.Equal(own.Losses, strings.Fields(tc.own)) {
			t.Errorf("%s: the question has changed the losses to %q", tc.name, own.Losses)
		}
	}
}

// The texts are for whoever reads the log of a node that stops or waits.
func TestWhatANodeSaysAboutItsHistory(t *testing.T) {
	t.Parallel()
	for want, err := range map[string]error{
		"n1 has gone on without n2 after the cluster had lost its quorum for good, and what n2 has written since is not in the cluster: " +
			"it takes part again once it has an empty data directory and was added": &LeftBehindError{ID: "n2", By: "n1"},
		"the cluster has gone on without n3, n4 after it had lost its quorum for good: this node has to start again to do the same": &OutdatedError{Lost: []string{"n3", "n4"}},
		"this node has gone on without the members that were lost for good and waits until n2, n5 does the same":                    &AwaitingError{Nodes: []string{"n2", "n5"}},
	} {
		if err.Error() != want {
			t.Errorf("%T says\n%s\nwant\n%s", err, err, want)
		}
	}
}
