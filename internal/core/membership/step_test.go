package membership

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

func TestValidateStep(t *testing.T) {
	t.Parallel()
	for _, s := range []Step{
		{Action: Fence},
		{Action: Learn, ID: "n4", RaftAddr: "host-4:7000", After: 7},
		{Action: Promote, ID: "n4", RaftAddr: "host-4:7000", After: 7},
		{Action: Demote, ID: "a node with spaces", After: 7},
		{Action: Remove, ID: "n4", After: 7},
		{Action: Transfer, ID: "n4"},
	} {
		if err := s.Validate(); err != nil {
			t.Errorf("%+v: %v", s, err)
		}
	}
	for field, s := range map[string]Step{
		"action":   {Action: "destroy", ID: "n4"},
		"id":       {Action: Remove, After: 7},
		"after":    {Action: Demote, ID: "n4"},
		"raftAddr": {Action: Learn, ID: "n4", RaftAddr: "[::]:7000"},
	} {
		var invalid *InvalidMemberError
		if err := s.Validate(); !errors.As(err, &invalid) || invalid.Field != field || !errors.Is(err, domain.ErrInvalidRequest) {
			t.Errorf("%+v: %v, want a refusal of %s", s, err, field)
		}
	}
}

// What an operation does with a group, for every state it can find it in.
func TestTheNextStep(t *testing.T) {
	t.Parallel()
	led := func(g Group, leader string) Group {
		g.Leader = leader
		return g
	}
	const refused = "refused: "
	learn := func(g Group) (Next, error) { return g.ToLearn("n4", "host-4:7000") }
	promote := func(g Group) (Next, error) { return g.ToPromote("n4") }
	demote := func(g Group) (Next, error) { return g.ToDemote("n3", false, "n2") }
	remove := func(g Group) (Next, error) { return g.ToRemove("n3", false, "n2") }
	transfer := func(g Group) (Next, error) { return g.ToTransfer("n2") }
	for _, tc := range []struct {
		name  string
		group Group
		next  func(Group) (Next, error)
		want  string
	}{
		{"learn a new node", group(up, up, up), learn, "learn n4 at host-4:7000"},
		{"learn a member without a vote", group(up, up, up, learning), learn, "nothing"},
		{"learn a member", group(up, up, up, up), learn, "nothing"},
		{"learn beside a node with a stale address", alone("[::]:7000", "host-1:7000"), learn, "learn n1 at host-1:7000, then look again"},
		{"learn at the address of another", group(up, up, up), func(g Group) (Next, error) { return g.ToLearn("n4", "host-3:7000") }, refused + "the Raft address host-3:7000 belongs to n3"},

		{"promote a learner", group(up, up, up, learning), promote, "promote n4 at host-4:7000"},
		{"promote a voter", group(up, up, up, up), promote, "nothing"},
		{"promote a voter that is down", group(up, up, up, silent), promote, "nothing"},
		{"promote a learner that is down", group(up, up, up, lost), promote, refused + "n4 is a member without a vote and has not caught up"},
		{"promote a node somebody removed", group(up, up, up), promote, refused + "n4 was removed from group 0"},

		{"demote a voter", group(up, up, up), demote, "demote n3"},
		{"demote a member without a vote", group(up, up, learning), demote, "nothing"},
		{"demote a stranger", group(up, up), demote, "nothing"},
		{"demote the leader", led(group(up, up, up), "n3"), demote, "transfer n2, then look again"},
		{"demote the leader when the first choice is down", led(group(up, silent, up, up, up), "n3"), demote, "transfer n1, then look again"},
		{"demote the leader when nobody can follow", led(group(starved, starved, up), "n3"), demote, refused + "removing n3 would leave group 0 with 0 voters"},
		{"demote a voter the group needs", group(up, silent, up), demote, refused + "removing n3 would leave group 0 with 1 voters"},

		{"remove a member without a vote", group(up, up, learning), remove, "remove n3"},
		{"remove a stranger", group(up, up), remove, "nothing"},
		{"remove a voter", group(up, up, up), remove, "demote n3, then look again"},

		{"transfer to a voter", group(up, up, up), transfer, "transfer n2"},
		{"transfer to the leader", led(group(up, up, up), "n2"), transfer, "nothing"},
		{"transfer to a voter that is down", group(up, silent, up), transfer, refused + "n2 cannot lead group 0: n2 does not answer"},
	} {
		next, err := tc.next(tc.group)
		got := "nothing"
		switch {
		case err != nil:
			got = refused + err.Error()
		case !next.Done():
			got = string(next.Action) + " " + next.ID
			if next.RaftAddr != "" {
				got += " at " + next.RaftAddr
			}
			if next.Again {
				got += ", then look again"
			}
			next.After = tc.group.Fence
			if err := next.Validate(); err != nil {
				t.Errorf("%s: the step is not valid: %v", tc.name, err)
			}
		}
		// A refusal goes on with what an operator can do about it.
		if same := got == tc.want || strings.HasPrefix(tc.want, refused) && strings.HasPrefix(got, tc.want); !same {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The nodes of a cluster send each other these as JSON. Two releases of them
// talk while a cluster is upgraded.
func TestStepsAndReportsOnTheWire(t *testing.T) {
	t.Parallel()
	step, _ := json.Marshal(Step{Action: Promote, Cluster: "c", ID: "n4", RaftAddr: "host-4:7000", After: 9})
	if want := `{"action":"promote","clusterId":"c","id":"n4","raftAddr":"host-4:7000","after":9}`; string(step) != want {
		t.Errorf("step = %s, want %s", step, want)
	}
	since := int64(12)
	node, _ := json.Marshal(Node{ID: "n1", Cluster: "c", Groups: []Group{{
		Number: 1, Leader: "n1", Address: "host-1:7000", Term: 3, LastIndex: 20, AppliedIndex: 19, Fence: 18,
		Servers: []Server{{ID: "n2", RaftAddr: "host-2:7000", Voter: true, Answers: true, LastContactMs: &since, LastLog: 18}},
	}}})
	if want := `{"id":"n1","clusterId":"c","groups":[{"group":1,"leader":"n1","address":"host-1:7000","term":3,"lastIndex":20,"appliedIndex":19,"fence":18,` +
		`"servers":[{"id":"n2","raftAddr":"host-2:7000","voter":true,"answers":true,"lastContactMs":12,"lastLog":18}]}]}`; string(node) != want {
		t.Errorf("node = %s, want %s", node, want)
	}
}

// What a look at a group after a fence has to show depends on what comes next.
func TestALookIsOverWhenTheNextStepCanBeDecided(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		group Group
		fence Step
		want  bool
	}{
		{"to learn needs nobody", group(silent, silent, silent), Step{For: Learn, ID: "n4"}, true},
		{"to remove needs nobody", group(silent, silent, silent), Step{For: Remove, ID: "n3"}, true},
		{"to show the group needs nobody", group(silent, silent, silent), Step{}, true},
		{"to promote needs the member", group(up, up, up, lost), Step{For: Promote, ID: "n4"}, false},
		{"to promote does not need the others", group(up, silent, silent, learning), Step{For: Promote, ID: "n4"}, true},
		{"nobody waits for a member that was removed", group(up, up, up), Step{For: Promote, ID: "n4"}, true},
		{"to demote needs the others", group(up, silent, up), Step{For: Demote, ID: "n3"}, false},
		{"to demote does not need the member", group(up, up, silent), Step{For: Demote, ID: "n3"}, true},
		{"to demote needs only enough of the others", group(up, up, up, silent, silent), Step{For: Demote, ID: "n5"}, true},
		{"to transfer needs the target", group(up, silent, up), Step{For: Transfer, ID: "n2"}, false},
		{"to transfer does not need the others", group(up, up, silent), Step{For: Transfer, ID: "n2"}, true},
		{"to choose a target needs everybody", group(up, up, up), Step{For: Transfer}, false},
	} {
		if got := tc.group.Settled(tc.fence); got != tc.want {
			t.Errorf("%s: %v", tc.name, got)
		}
	}
}

// A failure says whether the same request can be repeated, by its code, and
// what to do.
func TestErrorsOfAnOperation(t *testing.T) {
	t.Parallel()
	unknown := domain.ErrOutcomeUnknown.Withf("nobody knows")
	for _, tc := range []struct {
		err  error
		code *domain.Error
		says string
	}{
		{&NotTakenError{Group: 2, Cause: errors.New("configuration changed since 7")}, domain.ErrLeaderUnavailable, "group 2 did not take the step: configuration changed since 7"},
		{&NoLeaderError{Group: 1}, domain.ErrLeaderUnavailable, "group 1 has no leader now"},
		{&NoAddressError{ID: "n2", Group: 1}, domain.ErrFeatureUnavailable, "n2 leads group 1 and its HTTP address is not known: set raft.peerHTTPAddrs"},
		{&MisdirectedStepError{Meant: "ours", Here: "theirs"}, domain.ErrMemberRefused, `for cluster "ours" and this node belongs to cluster "theirs"`},
		{&MisdirectedStepError{Meant: "ours"}, domain.ErrLeaderUnavailable, `for cluster "ours" and this node holds nothing of a cluster`},
		{&BusyError{}, domain.ErrLeaderUnavailable, "another change of the members is running"},
		{&LeadLostError{}, domain.ErrLeaderUnavailable, "does not lead the cluster any more"},
		{&HandedOverError{To: "n2"}, domain.ErrLeaderUnavailable, "n2 leads now"},
		// Whatever happened to the last step: the whole request can be repeated.
		{&UnfinishedError{Cause: unknown}, domain.ErrLeaderUnavailable, "is not finished: outcome_unknown: nobody knows; repeat the request"},
	} {
		if got := domain.AsError(tc.err); got.Code != tc.code.Code || !strings.Contains(got.Message, tc.says) || !strings.Contains(tc.err.Error(), tc.says) {
			t.Errorf("%T reaches the client as %v, want %s that says %q", tc.err, got, tc.code.Code, tc.says)
		}
	}
}
