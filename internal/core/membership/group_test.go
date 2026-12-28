package membership

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const fence = 100

// The state of a member in a test: whether it votes, and whether it can
// confirm a write.
const (
	up       = "up"       // votes and gets the log
	silent   = "silent"   // votes and does not answer
	starved  = "starved"  // votes, answers and gets nothing of the log
	learning = "learning" // gets the log and does not vote
	lost     = "lost"     // does not vote and does not answer
)

// group builds the report of a leader about n1, n2 and so on.
func group(states ...string) Group {
	g := Group{Leader: "n1", Fence: fence, LastIndex: fence + 5, AppliedIndex: fence + 5}
	for i, state := range states {
		s := Server{ID: fmt.Sprintf("n%d", i+1), RaftAddr: fmt.Sprintf("host-%d:7000", i+1), Voter: true, Answers: true, LastLog: fence}
		switch state {
		case silent:
			s.Answers, s.LastLog = false, fence-1
		case starved:
			s.LastLog = fence - 1
		case learning:
			s.Voter = false
		case lost:
			s.Voter, s.Answers, s.LastLog = false, false, 0
		}
		g.Servers = append(g.Servers, s)
	}
	return g
}

func TestCheckRemoval(t *testing.T) {
	t.Parallel()
	const allowed = ""
	for _, tc := range []struct {
		name   string
		group  Group
		remove string
		// What the refusal says without force and with it.
		plain, forced string
	}{
		{"one of three", group(up, up, up), "n2", allowed, allowed},
		{"the leader of three", group(up, up, up), "n1", allowed, allowed},
		{"the dead one of three", group(up, up, silent), "n3", allowed, allowed},
		{"the starved one of three", group(up, up, starved), "n3", allowed, allowed},
		{
			"a healthy one of three with a dead one", group(up, up, silent), "n2",
			"with 1 voters that can confirm a write, and 2 are needed (n3 does not answer the leader); bring", "2 are needed",
		},
		// n3 answers its heartbeats, and a rule that only looks at them would
		// leave a group that cannot commit anything.
		{
			"a healthy one of three with a starved one", group(up, up, starved), "n2",
			"1 voters that can confirm a write, and 2 are needed (n3 answers the leader and does not get the log: it has entry 99, the leader has 105)", "2 are needed",
		},
		{"one of two", group(up, up), "n2", "1 voters that can confirm a write, and 2 are needed; force=true", allowed},
		{"the dead one of two", group(up, silent), "n2", "force=true", allowed},
		{"one of four", group(up, up, up, up), "n4", allowed, allowed},
		{"a healthy one of four with a dead one", group(up, up, up, silent), "n3", "(n4 does not answer the leader); force=true", allowed},
		{"the dead one of four", group(up, up, up, silent), "n4", allowed, allowed},
		{"a healthy one of five with two dead", group(up, up, up, silent, silent), "n3", "n4 does not answer the leader; n5 does not answer the leader); bring", "3 are needed"},
		{"a dead one of five with two dead", group(up, up, up, silent, silent), "n5", allowed, allowed},
		{"the only one", group(up), "n1", "n1 is the only voter of group 0", "the only voter"},
		{"the only voter beside a new member", group(up, learning), "n1", "the only voter", "the only voter"},
		{"a member without a vote", group(up, learning), "n2", allowed, allowed},
		{"a lost member without a vote", group(up, lost), "n2", allowed, allowed},
		// The new member does not count for the quorum, so it cannot make up
		// for the voter that leaves.
		{"one of two beside a new member", group(up, up, learning), "n2", "force=true", allowed},
		{"nobody", group(up, up, up), "n9", allowed, allowed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for force, want := range map[bool]string{false: tc.plain, true: tc.forced} {
				err := tc.group.CheckRemoval(tc.remove, force)
				switch {
				case want == allowed && err != nil:
					t.Errorf("force=%v: refused: %v", force, err)
				case want != allowed && (err == nil || !strings.Contains(err.Error(), want) || !errors.Is(err, domain.ErrQuorumAtRisk)):
					t.Errorf("force=%v: %v, want quorum_at_risk with %q", force, err, want)
				}
			}
		})
	}
}

// Whatever a removal leaves can commit the removal itself: the voters that get
// the log are a quorum of the voters that stay. This holds for every group of
// up to six members, whoever is there, with force and without.
func TestARemovalThatIsAllowedCanBeCommitted(t *testing.T) {
	t.Parallel()
	states := []string{up, silent, starved, learning}
	var try func(members []string)
	try = func(members []string) {
		if len(members) > 0 && members[0] == up {
			for i := range members {
				for _, force := range []bool{false, true} {
					checkAllowedRemoval(t, members, i, force)
				}
			}
		}
		if len(members) == 6 {
			return
		}
		for _, state := range states {
			try(append(members[:len(members):len(members)], state))
		}
	}
	try(nil)
}

func checkAllowedRemoval(t *testing.T, members []string, remove int, force bool) {
	t.Helper()
	g := group(members...)
	if g.CheckRemoval(g.Servers[remove].ID, force) != nil {
		return
	}
	voters, confirm := 0, 0
	for i, state := range members {
		if i == remove || state == learning {
			continue
		}
		voters++
		if state == up {
			confirm++
		}
	}
	if members[remove] == learning {
		return // the quorum stays as it is
	}
	if voters == 0 || confirm < Quorum(voters) || !force && confirm < Quorum(voters+1) {
		t.Fatalf("%v without number %d (force=%v) was allowed: %d of %d voters could confirm", members, remove+1, force, confirm, voters)
	}
}

// alone is a group whose only member was started without peers. It is stored
// with one address, and announces another one since its settings were changed.
func alone(stored, announced string) Group {
	return Group{Leader: "n1", Address: announced, Fence: fence, Servers: []Server{{ID: "n1", RaftAddr: stored, Voter: true, LastLog: fence}}}
}

func TestCheckJoin(t *testing.T) {
	t.Parallel()
	three := group(up, up, up)
	var conflict *AddressConflictError
	var undialable *UndialableMemberError
	for _, tc := range []struct {
		name, id, addr string
		group          Group
		as             any
		text           string
	}{
		{name: "a new node", id: "n4", addr: "host-4:7000", group: three},
		{name: "a member again", id: "n2", addr: "HOST-2:7000", group: three},
		{name: "a member at another address", id: "n2", addr: "elsewhere:7000", group: three, as: &conflict, text: "remove it and add it again"},
		{name: "the address of a member", id: "n4", addr: "Host-3:7000", group: three, as: &conflict, text: "belongs to n3"},
		{name: "beside a node nobody can dial", id: "n4", addr: "host-4:7000", group: alone("[::]:7000", "[::]:7000"), as: &undialable, text: "raft.peers"},
		{name: "beside a node only its own host can dial", id: "n4", addr: "host-4:7000", group: alone("127.0.0.1:7000", "127.0.0.1:7000"), as: &undialable, text: "raft.peers"},
		{name: "beside a node that announces a better address", id: "n4", addr: "host-4:7000", group: alone("[::]:7000", "host-1:7000")},
		{name: "two nodes on one host", id: "n4", addr: "127.0.0.1:7004", group: alone("localhost:7000", "localhost:7000")},
		{name: "the node nobody can dial gets its address", id: "n1", addr: "host-1:7000", group: alone("[::]:7000", "host-1:7000")},
	} {
		err := tc.group.CheckJoin(tc.id, tc.addr)
		if tc.as == nil {
			if err != nil {
				t.Errorf("%s: %v", tc.name, err)
			}
			continue
		}
		if !errors.As(err, tc.as) || !errors.Is(err, domain.ErrMemberRefused) || !strings.Contains(err.Error(), tc.text) {
			t.Errorf("%s: %v, want %T that says %q", tc.name, err, tc.as, tc.text)
		}
	}
}

func TestCheckPromotion(t *testing.T) {
	t.Parallel()
	g := group(up, up, learning, lost, silent)
	for id, want := range map[string]error{
		"n2": nil, // it votes already
		"n3": nil,
		"n4": domain.ErrMemberNotReady,
		"n5": nil, // nothing to do for a voter, whether it is there or not
		"n9": domain.ErrMemberRefused,
	} {
		if err := g.CheckPromotion(id); (err == nil) != (want == nil) || want != nil && !errors.Is(err, want) {
			t.Errorf("promote %s: %v, want %v", id, err, want)
		}
	}
	// A member that answers and gets nothing is not one to count on.
	g.Servers[2].LastLog = fence - 1
	var behind *CatchingUpError
	if err := g.CheckPromotion("n3"); !errors.As(err, &behind) || !strings.Contains(err.Error(), "does not get the log") {
		t.Errorf("promote a member that gets no log: %v", err)
	}
}

func TestCheckTarget(t *testing.T) {
	t.Parallel()
	g := group(up, up, silent, starved, learning)
	for id, want := range map[string]string{
		"n1": "", "n2": "",
		"n3": "does not answer",
		"n4": "does not get the log",
		"n5": "does not vote",
		"n9": "no member",
	} {
		err := g.CheckTarget(id)
		if want == "" && err != nil || want != "" && (!errors.Is(err, domain.ErrMemberRefused) || !strings.Contains(err.Error(), want)) {
			t.Errorf("send the leadership to %s: %v, want %q", id, err, want)
		}
	}
	// Without the fence nobody is known to get the log, so nothing is decided.
	g.Fence = 0
	if g.CheckTarget("n2") == nil || g.CheckRemoval("n2", true) == nil {
		t.Error("a report without a fence decides something")
	}
}

func TestSuccessor(t *testing.T) {
	t.Parallel()
	led := func(leader string, g Group) Group { g.Leader = leader; return g }
	behind := func(id string, g Group) Group {
		for i := range g.Servers {
			if g.Servers[i].ID != id {
				g.Servers[i].LastLog = g.LastIndex
			}
		}
		return g
	}
	for _, tc := range []struct {
		name    string
		groups  []Group
		leaving string
		want    string
	}{
		{"the first of equals", []Group{group(up, up, up)}, "n1", "n2"},
		{"the first that can lead", []Group{group(up, silent, up)}, "n1", "n3"},
		{"one that can lead them all", []Group{group(up, up, up), group(up, starved, up)}, "n1", "n3"},
		{"the one that leads most of them", []Group{group(up, up, up), led("n3", group(up, up, up)), led("n1", group(up, up, up))}, "n1", "n3"},
		{"the one that is closest", []Group{behind("n2", group(up, up, up))}, "n1", "n3"},
		{"not the one that leaves", []Group{led("n3", group(up, up, up))}, "n3", "n1"},
		{"not a member without a vote", []Group{group(up, learning, up)}, "n1", "n3"},
	} {
		if got, err := Successor(tc.groups, tc.leaving); err != nil || got != tc.want {
			t.Errorf("%s: %q, %v, want %s", tc.name, got, err, tc.want)
		}
	}
	for _, tc := range []struct {
		groups []Group
		want   string
	}{
		{[]Group{group(up)}, "no other member that could lead"},
		{[]Group{group(up, silent, up), group(up, up, learning)}, "n2 does not answer the leader; n3 cannot lead group 0"},
	} {
		_, err := Successor(tc.groups, "n1")
		if !errors.Is(err, domain.ErrQuorumAtRisk) || !strings.Contains(err.Error(), strings.Split(tc.want, ";")[0]) {
			t.Errorf("nobody can lead: %v, want %q", err, tc.want)
		}
	}
}

func TestStanding(t *testing.T) {
	t.Parallel()
	g := group(up, learning)
	for id, want := range map[string]Standing{"n1": Voter, "n2": NonVoter, "n3": Removed} {
		if got := g.Standing(id); got != want {
			t.Errorf("%s is %s, want %s", id, got, want)
		}
	}
	if got := (Group{}).Standing("n1"); got != NotAdded {
		t.Errorf("a node without a group is %s", got)
	}
}

// A node serves from its first vote to its last one. Before and after, some
// group of it may be missing entries that nobody sends it.
func TestWhichNodeServes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		groups  []Standing
		joining bool
		is      Standing
		says    string // empty when the node serves
	}{
		{"a member", []Standing{Voter, Voter}, false, Voter, ""},
		{"being promoted", []Standing{Voter, NonVoter}, false, Voter, ""},
		{"losing its votes", []Standing{NonVoter, Voter}, false, Voter, ""},
		{"never added", []Standing{NotAdded, NotAdded}, true, NotAdded, "waits to be added to one; if it was a member before"},
		{"one of the first members, before it is contacted", []Standing{NotAdded, NotAdded}, false, NotContacted, "one that is to join a cluster starts with raft.join"},
		{"contacted in one group", []Standing{NotAdded, Voter}, false, Voter, ""},
		{"a node without groups", nil, false, NotContacted, "the node that forms the cluster has not contacted it"},
		{"being added", []Standing{NonVoter, NotAdded}, true, NonVoter, "has not caught up"},
		{"catching up", []Standing{NonVoter, NonVoter}, true, NonVoter, "has not caught up"},
		{"reading that it was a member once", []Standing{NonVoter, Voter}, true, NonVoter, "is being added"},
		{"with a snapshot from before it was added", []Standing{NotAdded, Removed}, true, NonVoter, "is being added"},
		{"being removed", []Standing{NonVoter, Removed}, false, Removed, "was removed"},
		{"removed", []Standing{Removed, Removed}, false, Removed, "was removed"},
	} {
		if got := InCluster(tc.groups, tc.joining); got != tc.is {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.is)
		}
		err := CheckServing(tc.is)
		if tc.says == "" {
			if err != nil {
				t.Errorf("%s: it does not serve: %v", tc.name, err)
			}
			continue
		}
		var not *NotServingError
		if !errors.As(err, &not) || not.Standing != tc.is || !errors.Is(err, domain.ErrLeaderUnavailable) || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: error = %v, want a NotServingError that says %q", tc.name, err, tc.says)
		}
	}
}

func TestCaughtUp(t *testing.T) {
	t.Parallel()
	leader := Group{AppliedIndex: 10_000}
	for applied, want := range map[uint64]bool{10_000: true, 10_050: true, 10_000 - MaxLag: true, 10_000 - MaxLag - 1: false, 0: false} {
		if got := CaughtUp(leader, Group{AppliedIndex: applied}, 10); got != want {
			t.Errorf("applied %d of %d: %v", applied, leader.AppliedIndex, got)
		}
	}
	// It has to have what the leader had when the wait began, however short
	// the log is.
	if CaughtUp(Group{AppliedIndex: 50}, Group{AppliedIndex: 20}, 30) {
		t.Error("a node without the entry it was to have counts as caught up")
	}
}
