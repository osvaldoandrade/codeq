package membership

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	core "github.com/osvaldoandrade/codeq/internal/core/membership"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// logged returns the service of a node and what it writes to the log.
func (m *model) logged(node string) (*Service, *bytes.Buffer) {
	var log bytes.Buffer
	s := m.on(node)
	s.Logger = slog.New(slog.NewTextHandler(&log, nil))
	return s, &log
}

// events returns the events in a log, in order.
func events(log *bytes.Buffer) []string {
	var found []string
	for _, field := range strings.Fields(log.String()) {
		if event, is := strings.CutPrefix(field, "event="); is {
			found = append(found, event)
		}
	}
	return found
}

func TestAMemberIsAddedAndRemoved(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newModel(t, 3, "n1", "n2", "n1")
		for _, id := range []string{"n1", "n2", "n3"} {
			m.nodes[id].losses = []string{"n4", "n9"} // n4 was a member once, and has an empty directory now
		}
		s, log := m.logged("n1")
		outcome, err := s.Add(t.Context(), core.Member{ID: "n4", RaftAddr: "host-n4:7000", HTTPAddr: "http://n4/"}, "ops", time.Minute)
		if err != nil || outcome != (core.Outcome{ID: "n4", Groups: 3, Changed: true}) {
			t.Fatalf("add: %+v, %v", outcome, err)
		}
		m.expect("after the add", "n1", "n2", "n3", "n4")
		if losses := m.nodes["n4"].losses; !slices.Equal(losses, []string{"n4", "n9"}) {
			t.Errorf("the new member knows of the losses %q", losses)
		}
		// The new member finds the others by their records.
		for _, id := range []string{"n1", "n2", "n3", "n4"} {
			if m.records[id] != newMember(id) {
				t.Errorf("the record of %s is %v", id, m.records[id])
			}
		}
		if outcome, err := s.Add(t.Context(), newMember("n4"), "ops", time.Minute); err != nil || outcome != (core.Outcome{ID: "n4", Groups: 3}) {
			t.Errorf("the same once more: %+v, %v", outcome, err)
		}

		if outcome, err := s.Remove(t.Context(), "n4", "ops", false); err != nil || outcome != (core.Outcome{ID: "n4", Groups: 3, Changed: true}) {
			t.Fatalf("remove: %+v, %v", outcome, err)
		}
		m.expect("after the removal", "n1", "n2", "n3")
		// Nobody misses a node that was never there.
		for _, id := range []string{"n4", "n9"} {
			if outcome, err := s.Remove(t.Context(), id, "ops", false); err != nil || outcome != (core.Outcome{ID: id, Groups: 3}) {
				t.Errorf("removing %s: %+v, %v", id, outcome, err)
			}
		}
		// The log has a line for each change, and none when nothing changed.
		if got := events(log); !slices.Equal(got, []string{eventAdded, eventRemoved}) || !strings.Contains(log.String(), "by=ops") {
			t.Errorf("the log says %s", log)
		}
	})
}

func TestARefusedMemberLeavesNothingBehind(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		change func(m *model, member *core.Member)
		as     any
		code   *domain.Error
	}{
		{"an invalid address", func(_ *model, member *core.Member) { member.HTTPAddr = "n4:8080" }, new(*core.InvalidMemberError), domain.ErrInvalidRequest},
		{"nobody there", func(m *model, _ *core.Member) { m.nodes["n4"].down = true }, new(*core.UnreachableError), domain.ErrMemberNotReady},
		{"another node", func(_ *model, member *core.Member) { member.HTTPAddr = httpAddr("n3") }, new(*core.OtherNodeError), domain.ErrMemberRefused},
		{"an old build", func(m *model, _ *core.Member) { m.nodes["n4"].report.Max = 2 }, new(*core.BuildError), domain.ErrMemberRefused},
		{"a node of another cluster", func(m *model, _ *core.Member) { m.nodes["n4"].cluster = theirCluster }, new(*core.OtherClusterError), domain.ErrMemberRefused},
		{"a node that was not started to join", func(m *model, _ *core.Member) { m.nodes["n4"].joining = false }, new(*core.NotWaitingError), domain.ErrMemberRefused},
		{"the Raft address of a member", func(m *model, member *core.Member) {
			member.RaftAddr, m.nodes["n4"].raftAddr = m.nodes["n2"].raftAddr, m.nodes["n2"].raftAddr
		}, new(*core.AddressConflictError), domain.ErrMemberRefused},
		{"another address in the settings", func(m *model, _ *core.Member) { m.settings["n4"] = "http://n4:8080" }, new(*core.SettingError), domain.ErrMemberRefused},
		{"a node that was left behind", func(m *model, _ *core.Member) {
			m.nodes["n1"].losses, m.nodes["n4"].joining, m.nodes["n4"].cluster = []string{"n4"}, false, ourCluster
			m.nodes["n4"].members[1] = slices.Clone(m.groups[1].servers)
		}, new(*core.PastError), domain.ErrMemberRefused},
		{"an upgrade that is not over", func(m *model, _ *core.Member) { m.available = domain.ErrFeatureUnavailable }, nil, domain.ErrFeatureUnavailable},
	} {
		synctest.Test(t, func(t *testing.T) {
			m := newModel(t, 3, "n1", "n2", "n1")
			member := newMember("n4")
			tc.change(m, &member)
			s, log := m.logged("n1")
			_, err := s.Add(t.Context(), member, "ops", time.Second)
			if !errors.Is(err, tc.code) || tc.as != nil && !errors.As(err, tc.as) {
				t.Errorf("%s: %v, want %T with the code %s", tc.name, err, tc.as, tc.code.Code)
			}
			m.expect(tc.name, "n1", "n2", "n3")
			if len(m.records) != 0 || log.Len() != 0 {
				t.Errorf("%s: the records are %v and the log says %q", tc.name, m.records, log)
			}
		})
	}
}

// Without a record the new member knows no address, and a wrong one would stay.
func TestAMemberThatCannotBeAskedGetsNoRecord(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newModel(t, 4, "n1")
		m.kill("n2")
		m.nodes["n3"].report.NodeID = "n7"
		s, log := m.logged("n1")
		known := s.Address
		s.Address = func(id string) string {
			if id == "n4" {
				return ""
			}
			return known(id)
		}
		if _, err := s.Add(t.Context(), newMember("n5"), "ops", time.Minute); err != nil {
			t.Fatal(err)
		}
		if len(m.records) != 2 || m.records["n1"] != newMember("n1") || m.records["n5"] != newMember("n5") {
			t.Errorf("the records are %v", m.records)
		}
		if got := events(log); len(got) != 4 || got[0] != eventWithoutRecord || got[3] != eventAdded {
			t.Errorf("the log says %s", log)
		}
	})
}

// The settings of every node give the others new addresses, and the records are
// from before. The next request to add a node writes them again, also when it adds
// nobody.
func TestTheRecordsFollowTheSettings(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newModel(t, 3, "n1")
		s, log := m.logged("n1")
		if _, err := s.Add(t.Context(), newMember("n4"), "ops", time.Minute); err != nil {
			t.Fatal(err)
		}
		m.settings["n1"], m.settings["n2"], m.settings["n3"] = "https://n1/", "https://n2", "https://n3"
		m.nodes["n1"].httpAddr, m.nodes["n2"].httpAddr = "https://n1", "https://n2" // n3 runs with its old settings
		if outcome, err := s.Add(t.Context(), newMember("n4"), "ops", time.Minute); err != nil || outcome.Changed {
			t.Fatalf("the same once more: %+v, %v", outcome, err)
		}
		for id, want := range map[string]string{"n1": "https://n1", "n2": "https://n2", "n3": httpAddr("n3"), "n4": httpAddr("n4")} {
			if got := m.records[id]; got.HTTPAddr != want || got.RaftAddr != newMember(id).RaftAddr {
				t.Errorf("the record of %s is %v, want the address %s", id, got, want)
			}
		}
		if got := events(log); !slices.Equal(got, []string{eventAdded, eventWithoutRecord}) {
			t.Errorf("the log says %s", log)
		}
	})
}

// A member that does not get the log stays without a vote for as long as that
// lasts, so no quorum depends on it.
func TestAnAddWaitsForAsLongAsItMay(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newModel(t, 3, "n1", "n2", "n1")
		m.nodes["n4"].deaf = true
		s, log := m.logged("n1")
		began := time.Now()
		outcome, err := s.Add(t.Context(), newMember("n4"), "ops", 5*time.Second)
		if !errors.Is(err, domain.ErrMemberNotReady) || outcome != (core.Outcome{}) {
			t.Errorf("add: %+v, %v", outcome, err)
		}
		if took := time.Since(began); took != 5*time.Second {
			t.Errorf("it has waited for %v", took)
		}
		m.expect("after the wait", "n1", "n2", "n3", "-n4")
		if got := events(log); !slices.Equal(got, []string{eventUnfinished}) {
			t.Errorf("the log says %s", log)
		}

		// It starts to get the log while the next request waits for it.
		time.AfterFunc(3*time.Second, func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			m.nodes["n4"].deaf, m.nodes["n4"].lag = false, 0
			m.replicate()
		})
		if _, err := s.Add(t.Context(), newMember("n4"), "ops", 5*time.Second); err != nil {
			t.Errorf("the next add: %v", err)
		}
		m.expect("after the next add", "n1", "n2", "n3", "n4")
	})
}

// What a new member has to hold is measured by the leaders. A node that has lost its
// data is none, although the others take it for one until they elect another.
func TestOnlyALeaderReportsForItsGroup(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newModel(t, 3, "n1", "n2")
		o := &operation{Service: m.on("n1")}
		m.lose("n2")
		var none *core.NoLeaderError
		if groups, err := o.leading(t.Context()); !errors.As(err, &none) || none.Group != 1 {
			t.Errorf("while n2 passes for the leader: %+v, %v", groups, err)
		}
		time.Sleep(2 * time.Second)
		if groups, err := o.leading(t.Context()); err != nil || groups[1].AppliedIndex != m.groups[1].last {
			t.Errorf("with another leader: %+v, %v", groups, err)
		}
	})
}

// The new member can also go away while the others wait for it.
func TestAnAddDoesNotPromoteAMemberThatIsGone(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newModel(t, 3, "n1", "n2", "n1")
		m.nodes["n4"].lag = 1000
		time.AfterFunc(time.Second, func() { m.kill("n4") })
		_, err := m.on("n1").Add(t.Context(), newMember("n4"), "ops", 5*time.Second)
		var gone *core.UnreachableError
		if !errors.As(err, &gone) || !errors.Is(err, domain.ErrMemberNotReady) {
			t.Errorf("add: %v", err)
		}
		m.expect("without the new member", "n1", "n2", "n3", "-n4")
	})
}

func TestARemovalKeepsTheQuorum(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		voters int
		down   []string
		remove string
		force  bool
		as     any // nil when the node may go
	}{
		{"the dead one of three", 3, []string{"n3"}, "n3", false, nil},
		{"a healthy one beside a dead one", 3, []string{"n3"}, "n2", false, new(*core.QuorumError)},
		{"a healthy one beside a dead one with force", 3, []string{"n3"}, "n2", true, new(*core.QuorumError)},
		{"one of two", 2, nil, "n2", false, new(*core.QuorumError)},
		{"one of two with force", 2, nil, "n2", true, nil},
		{"the last one with force", 1, nil, "n1", true, new(*core.OnlyVoterError)},
	} {
		synctest.Test(t, func(t *testing.T) {
			m := newModel(t, tc.voters, "n1", "n1")
			for _, id := range tc.down {
				m.kill(id)
			}
			before := len(m.groups[1].servers)
			_, err := m.on("n1").Remove(t.Context(), tc.remove, "ops", tc.force)
			if tc.as == nil {
				if err != nil || len(m.groups[1].servers) != before-1 {
					t.Errorf("%s: %v with the members %v", tc.name, err, m.groups[1].servers)
				}
				return
			}
			if !errors.As(err, tc.as) || !errors.Is(err, domain.ErrQuorumAtRisk) || len(m.groups[0].servers) != before || len(m.groups[1].servers) != before {
				t.Errorf("%s: %v, want %T and nothing changed", tc.name, err, tc.as)
			}
		})
	}
}

// A member that fails after the operation has begun can still stop it, as long
// as no group has lost the vote.
func TestARemovalLooksAgainBeforeItTakesAVote(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newModel(t, 3, "n1", "n1")
		c := &caller{m: m, node: "n1", at: 6, goes: func(c *caller, effect func() error) error {
			c.m.kill("n2")
			return effect()
		}}
		var quorum *core.QuorumError
		if _, err := c.service().Remove(t.Context(), "n3", "ops", false); !errors.As(err, &quorum) || c.calls[5] != "fence demoten3 in group 0" {
			t.Errorf("remove: %v; the calls were %q", err, c.calls)
		}
		m.expect("after the refusal", "n1", "n2", "n3")
	})
}

// The node that decides hands over before it leaves, and the next one does it.
func TestTheLeaderRemovesItself(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newModel(t, 4, "n1", "n1", "n2")
		m.kill("n3")
		outcome, err := m.on("n1").Remove(t.Context(), "n1", "ops", true)
		if err != nil || outcome != (core.Outcome{ID: "n1", Groups: 3, Changed: true}) {
			t.Fatalf("remove: %+v, %v", outcome, err)
		}
		m.expect("after the removal", "n2", "n3", "n4")
		// n2 has led a group before, so it leads all of them now.
		if got := m.leaders(); !slices.Equal(got, []string{"n2", "n2", "n2"}) {
			t.Errorf("the leaders are %q", got)
		}

		// Without an address of the next one it can only say who that is.
		m = newModel(t, 3, "n1")
		s := m.on("n1")
		s.Address = func(string) string { return "" }
		_, err = s.Remove(t.Context(), "n1", "ops", false)
		if !errors.Is(err, domain.ErrLeaderUnavailable) || !strings.Contains(err.Error(), "n2 leads now, its HTTP address is not known here") {
			t.Errorf("remove without an address: %v", err)
		}
		m.expect("after the leadership moved", "n1", "n2", "n3")

		// When the answer of the next one is lost, the request can be repeated.
		m = newModel(t, 4, "n1")
		s = m.on("n1")
		s.Nodes = lossy{s.Nodes}
		var unfinished *core.UnfinishedError
		if _, err := s.Remove(t.Context(), "n1", "ops", false); !errors.As(err, &unfinished) || domain.CodeOf(err) != domain.ErrLeaderUnavailable.Code {
			t.Errorf("remove without an answer: %v", err)
		}
		m.expect("after the answer was lost", "n2", "n3", "n4")

		// Two changes have stopped half way, and nobody votes in both groups.
		m = newModel(t, 3, "n1", "n1")
		m.groups[0].server("n3").Voter, m.groups[1].server("n2").Voter = false, false
		m.replicate()
		var nobody *core.NoSuccessorError
		if _, err := m.on("n1").Remove(t.Context(), "n1", "ops", true); !errors.As(err, &nobody) {
			t.Errorf("remove without a successor: %v", err)
		}
	})
}

// lossy nodes remove a member and lose the answer.
type lossy struct{ Nodes }

func (l lossy) Remove(ctx context.Context, addr, id string, force bool) (core.Outcome, error) {
	if _, err := l.Nodes.Remove(ctx, addr, id, force); err != nil {
		return core.Outcome{}, err
	}
	return core.Outcome{}, errNoAnswer
}

func TestTheLeadershipIsTransferred(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newModel(t, 3, "n1", "n2", "n1")
		s, log := m.logged("n1")
		// Nobody is named, so it goes to the node that leads a group already.
		if outcome, err := s.Transfer(t.Context(), "", "ops"); err != nil || outcome != (core.Outcome{ID: "n2", Groups: 3, Changed: true}) {
			t.Fatalf("transfer: %+v, %v", outcome, err)
		}
		if got := m.leaders(); !slices.Equal(got, []string{"n2", "n2", "n2"}) {
			t.Errorf("the leaders are %q", got)
		}
		if got := events(log); !slices.Equal(got, []string{eventTransferred}) {
			t.Errorf("the log says %s", log)
		}
		var target *core.TargetError
		if _, err := m.on("n2").Transfer(t.Context(), "n9", "ops"); !errors.As(err, &target) {
			t.Errorf("transfer to a node that is no member: %v", err)
		}
		m.kill("n3")
		if _, err := m.on("n2").Transfer(t.Context(), "n3", "ops"); !errors.As(err, &target) {
			t.Errorf("transfer to a node that is down: %v", err)
		}
		m.kill("n1")
		if _, err := m.on("n2").Transfer(t.Context(), "", "ops"); !errors.Is(err, domain.ErrLeaderUnavailable) {
			t.Errorf("transfer without a quorum: %v", err)
		}
		alone := newModel(t, 1, "n1")
		var nobody *core.NoSuccessorError
		if _, err := alone.on("n1").Transfer(t.Context(), "", "ops"); !errors.As(err, &nobody) {
			t.Errorf("transfer in a cluster of one node: %v", err)
		}
	})
}

func TestOnlyOneOperationRunsAtATime(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newModel(t, 3, "n1")
		m.nodes["n4"].deaf = true
		first := make(chan error)
		go func() {
			_, err := m.on("n1").Add(t.Context(), newMember("n4"), "ops", 45*time.Second)
			first <- err
		}()
		synctest.Wait()
		// It waits for its turn, and not for ever.
		var busy *core.BusyError
		if _, err := m.on("n1").Remove(t.Context(), "n4", "ops", false); !errors.As(err, &busy) || !errors.Is(err, domain.ErrLeaderUnavailable) {
			t.Errorf("a removal during an add: %v", err)
		}
		if _, err := m.on("n1").Remove(t.Context(), "n4", "ops", false); err != nil {
			t.Errorf("a removal that gets its turn: %v", err)
		}
		if err := <-first; !errors.Is(err, domain.ErrMemberNotReady) {
			t.Errorf("the add: %v", err)
		}
		m.expect("after both", "n1", "n2", "n3")
	})
}

// The node that decides stops as soon as it leads no more, however much time the
// caller has given it.
func TestAnOperationEndsWithTheLeadership(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newModel(t, 3, "n1", "n2")
		m.nodes["n4"].deaf = true
		time.AfterFunc(10*time.Second, func() { m.move(0) })
		began := time.Now()
		_, err := m.on("n1").Add(t.Context(), newMember("n4"), "ops", time.Hour)
		if !errors.Is(err, domain.ErrLeaderUnavailable) || !strings.Contains(err.Error(), "does not lead the cluster any more; repeat the request") {
			t.Errorf("add: %v", err)
		}
		if took := time.Since(began); took > 11*time.Second {
			t.Errorf("it has gone on for %v", took)
		}
	})
}

// A group without a leader holds an operation up for as long as that lasts.
func TestAnOperationWaitsForALeader(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newModel(t, 3, "n1", "n2")
		m.groups[1].leader = ""
		time.AfterFunc(2*time.Second, func() { m.move(1) })
		if _, err := m.on("n1").Add(t.Context(), newMember("n4"), "ops", time.Minute); err != nil {
			t.Errorf("add: %v", err)
		}
		m.groups[1].leader = ""
		_, err := m.on("n1").Remove(t.Context(), "n4", "ops", false)
		if !errors.Is(err, domain.ErrLeaderUnavailable) || !strings.Contains(err.Error(), "group 1 has no leader now") {
			t.Errorf("remove: %v", err)
		}
		// Nobody knows how to reach the one that leads the second group.
		m.move(1)
		s := m.on("n1")
		s.Address = func(string) string { return "" }
		m.groups[1].leader = "n2"
		var unknown *core.NoAddressError
		if _, err := s.Remove(t.Context(), "n4", "ops", false); !errors.As(err, &unknown) || unknown.ID != "n2" || unknown.Group != 1 {
			t.Errorf("remove without the address of a leader: %v", err)
		}
	})
}

// While the cluster is being upgraded, a node that leads says so itself, and one
// that does not has asked before it sends anybody to the leader.
func TestNothingWorksBeforeEveryNodeKnowsTheRecords(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newModel(t, 3, "n1", "n2")
		m.available = domain.ErrFeatureUnavailable
		s := m.on("n1")
		_, removed := s.Remove(t.Context(), "n3", "ops", false)
		_, transferred := s.Transfer(t.Context(), "n3", "ops")
		_, shown := s.Members(t.Context())
		for _, err := range []error{s.Available(), removed, transferred, shown} {
			if !errors.Is(err, domain.ErrFeatureUnavailable) {
				t.Errorf("the error is %v", err)
			}
		}
		if got := m.leaders(); !slices.Equal(got, []string{"n1", "n2"}) {
			t.Errorf("the leaders are %q", got)
		}
		m.expect("before the upgrade", "n1", "n2", "n3")
	})
}

func TestAnotherNodeIsAskedToDecide(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newModel(t, 3, "n1", "n2")
		s := m.on("n2")
		_, added := s.Add(t.Context(), newMember("n4"), "ops", time.Minute)
		_, removed := s.Remove(t.Context(), "n1", "ops", true)
		_, transferred := s.Transfer(t.Context(), "", "ops")
		_, shown := s.Members(t.Context())
		for _, err := range []error{added, removed, transferred, shown} {
			var hint domain.LeaderHint
			if !errors.As(err, &hint) || hint.LeaderHTTPAddr() != "http://n1" {
				t.Errorf("the error does not name the leader: %v", err)
			}
		}
		ended, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := s.Transfer(ended, "", "ops"); !errors.Is(err, domain.ErrLeaderUnavailable) {
			t.Errorf("the caller is gone: %v", err)
		}
		// The time runs out while the store is asked who leads.
		slow := &caller{m: m, node: "n1", at: 1, goes: func(*caller, func() error) error {
			time.Sleep(2 * ChangeTimeout)
			return errNoAnswer
		}}
		var unfinished *core.UnfinishedError
		if _, err := slow.service().Transfer(t.Context(), "", "ops"); !errors.As(err, &unfinished) {
			t.Errorf("a store that does not answer: %v", err)
		}
	})
}

func TestMembers(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newModel(t, 3, "n1", "n2")
		m.kill("n3")
		m.records["n9"] = newMember("n9")
		o, err := m.on("n1").Members(t.Context())
		if err != nil || o.Cluster != ourCluster || len(o.Groups) != 2 || len(o.Leftover) != 1 || o.Leftover[0].ID != "n9" {
			t.Fatalf("members: %+v, %v", o, err)
		}
		if o.Groups[0].Leader != "n1" || o.Groups[1].Leader != "n2" {
			t.Errorf("the leaders are %+v", o.Groups)
		}
		for _, g := range o.Groups {
			for _, member := range g.Members {
				if down := member.ID == "n3"; down != (member.Problem != "") || down != (member.AppliedIndex == nil) {
					t.Errorf("group %d: %+v", g.Number, member)
				}
			}
		}
		// Without a leader any node says what it knows.
		m.kill("n2")
		m.groups[0].leader, m.groups[1].leader = "", ""
		o, err = m.on("n1").Members(t.Context())
		if err != nil || o.Groups[0].Leader != "" || len(o.Groups[0].Members) != 3 || o.Groups[0].Members[1].Problem == "" {
			t.Errorf("members without a leader: %+v, %v", o, err)
		}

		s := m.on("n1")
		s.Address = func(string) string { return "" }
		if o, err := s.Members(t.Context()); err != nil || o.Groups[0].Members[1].Problem != "its HTTP address is not known" {
			t.Errorf("members without addresses: %+v, %v", o, err)
		}
		broken := errors.New("the store is closed")
		s.Records = func() (map[string]core.Member, error) { return nil, broken }
		if _, err := s.Members(t.Context()); !errors.Is(err, broken) {
			t.Errorf("members without records: %v", err)
		}
		m.kill("n1")
		if _, err := s.Members(t.Context()); !errors.Is(err, errDead) {
			t.Errorf("members of a dead node: %v", err)
		}
	})
}

// What the node itself cannot read or work out ends an operation at once.
func TestAnOperationEndsWithAFailureOfItsOwnNode(t *testing.T) {
	t.Parallel()
	broken := errors.New("the store is closed")
	for _, tc := range []struct {
		name  string
		spoil func(m *model, s *Service)
		want  error
	}{
		{"a port out of range", func(_ *model, s *Service) {
			s.AddressIn = func(string, int) (string, error) { return "", errors.New("must leave room for 2 ports") }
		}, domain.ErrInvalidRequest},
		{"no records", func(_ *model, s *Service) {
			s.Records = func() (map[string]core.Member, error) { return nil, broken }
		}, broken},
		{"a leader that has fewer groups than it leads", func(_ *model, s *Service) { s.Nodes = forgetful{s.Nodes} }, domain.ErrLeaderUnavailable},
		{"a leader without an address", func(m *model, s *Service) {
			known := s.Address
			// It gets lost while the operation waits for the new member.
			s.Address = func(id string) string {
				if id == "n2" && m.nodes["n4"].members[1] != nil {
					return ""
				}
				return known(id)
			}
			m.nodes["n4"].lag = 0
		}, domain.ErrFeatureUnavailable},
	} {
		synctest.Test(t, func(t *testing.T) {
			m := newModel(t, 3, "n1", "n2")
			s := m.on("n1")
			tc.spoil(m, s)
			if _, err := s.Add(t.Context(), newMember("n4"), "ops", time.Second); !errors.Is(err, tc.want) {
				t.Errorf("%s: %v, want %v", tc.name, err, tc.want)
			}
		})
	}
	synctest.Test(t, func(t *testing.T) {
		m := newModel(t, 3, "n1", "n2")
		s := m.on("n1")
		s.Records = func() (map[string]core.Member, error) { return nil, broken }
		if _, err := s.Remove(t.Context(), "n3", "ops", false); !errors.Is(err, broken) {
			t.Errorf("a removal without records: %v", err)
		}
	})
}

// forgetful nodes report only their first group.
type forgetful struct{ Nodes }

func (f forgetful) View(ctx context.Context, addr string) (core.Node, error) {
	node, err := f.Nodes.View(ctx, addr)
	if addr != httpAddr("n4") && err == nil {
		node.Groups = node.Groups[:1]
	}
	return node, err
}

func TestAStepIsCheckedBeforeItIsTaken(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newModel(t, 3, "n1", "n2")
		s := m.on("n1")
		fence := core.Step{Action: core.Fence, Cluster: ourCluster}
		if g, err := s.Take(t.Context(), 0, fence); err != nil || g.Fence == 0 || g.Leader != "n1" {
			t.Errorf("fence: %+v, %v", g, err)
		}
		if _, err := s.Take(t.Context(), 1, fence); !errors.Is(err, domain.ErrLeaderUnavailable) {
			t.Errorf("a group that another node leads: %v", err)
		}
		for _, group := range []int{-1, 2} {
			if _, err := s.Take(t.Context(), group, fence); !errors.Is(err, domain.ErrNotFound) {
				t.Errorf("group %d: %v", group, err)
			}
		}
		var misdirected *core.MisdirectedStepError
		if _, err := s.Take(t.Context(), 0, core.Step{Action: core.Fence, Cluster: theirCluster}); !errors.As(err, &misdirected) {
			t.Errorf("a step for another cluster: %v", err)
		}
		if _, err := s.Take(t.Context(), 0, core.Step{Action: "drop", Cluster: ourCluster}); !errors.Is(err, domain.ErrInvalidRequest) {
			t.Errorf("an unknown step: %v", err)
		}
	})
}

// The nodes of two releases talk to each other while a cluster is upgraded. What
// one of them leaves out the other one may need, so it refuses the message and does
// nothing. A field that a message can do without is named here.
func TestAMessageThatLacksAField(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newModel(t, 3, "n1", "n1")
		give := func(body []byte, into any, do func() error) error {
			if err := json.Unmarshal(body, into); err != nil {
				t.Fatal(err)
			}
			return do()
		}
		take := func(body []byte) error {
			var step core.Step
			return give(body, &step, func() error { _, err := m.on("n1").Take(t.Context(), 0, step); return err })
		}
		welcome := func(body []byte) error {
			var w core.Welcome
			return give(body, &w, func() error { _, err := m.on("n4").Welcome(t.Context(), w); return err })
		}
		transferred := func(body []byte) error {
			var moved core.Transferred
			return give(body, &moved, func() error { _, err := m.on("n1").Transferred(t.Context(), moved); return err })
		}
		for _, tc := range []struct {
			message any
			send    func(body []byte) error
			spare   []string
		}{
			// A fence changes nothing, and what it is for only says how long the
			// leader waits for the others before it answers.
			{core.Step{Action: core.Fence, Cluster: ourCluster, ID: "n4", For: core.Promote}, take, []string{"id", "for"}},
			{core.Step{Action: core.Learn, Cluster: ourCluster, ID: "n4", RaftAddr: "n4:7000", After: 1}, take, nil},
			{core.Step{Action: core.Promote, Cluster: ourCluster, ID: "n4", RaftAddr: "n4:7000", After: 1}, take, nil},
			{core.Step{Action: core.Demote, Cluster: ourCluster, ID: "n3", After: 1}, take, nil},
			{core.Step{Action: core.Remove, Cluster: ourCluster, ID: "n3", After: 1}, take, nil},
			// A transfer changes no members.
			{core.Step{Action: core.Transfer, Cluster: ourCluster, ID: "n2", After: 1}, take, []string{"after"}},
			{core.Welcome{Cluster: ourCluster, Began: new(uint64), Losses: []string{}, Terms: []uint64{1, 1}, Entries: []uint64{5, 7}}, welcome, nil},
			{core.Transferred{Cluster: ourCluster, Groups: 2}, transferred, nil},
		} {
			whole, err := json.Marshal(tc.message)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]any
			if err := json.Unmarshal(whole, &fields); err != nil {
				t.Fatal(err)
			}
			for name, value := range fields {
				delete(fields, name)
				body, err := json.Marshal(fields)
				if err != nil {
					t.Fatal(err)
				}
				fields[name] = value
				if slices.Contains(tc.spare, name) {
					continue
				}
				if err := tc.send(body); !errors.Is(err, domain.ErrInvalidRequest) && !errors.Is(err, domain.ErrMemberRefused) {
					t.Errorf("%s, which lacks %s: %v", body, name, err)
				}
			}
		}
	})
}

func TestANodeIsWelcomedOnceItHoldsTheState(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newModel(t, 3, "n1", "n2")
		n4, s := m.nodes["n4"], m.on("n4")
		w := core.Welcome{Cluster: ourCluster, Began: new(uint64), Losses: []string{}, Terms: []uint64{1, 1}, Entries: []uint64{5, 7}}
		if _, err := s.Welcome(t.Context(), core.Welcome{Cluster: ourCluster, Began: new(uint64), Losses: []string{}, Terms: []uint64{1}, Entries: []uint64{5, 7}}); !errors.Is(err, domain.ErrInvalidRequest) || n4.admitted {
			t.Errorf("a welcome to other groups: %v", err)
		}
		n4.holds = []uint64{5, 6}
		if node, err := s.Welcome(t.Context(), w); err != nil || !node.Joining || !n4.joining || !n4.admitted {
			t.Errorf("before it holds the state: %+v, %v", node, err)
		}
		n4.holds[1] = 7
		if node, err := s.Welcome(t.Context(), w); err != nil || node.Joining || n4.joining {
			t.Errorf("once it does: %+v, %v", node, err)
		}
		n4.cluster = theirCluster
		var misdirected *core.MisdirectedStepError
		if _, err := s.Welcome(t.Context(), w); !errors.As(err, &misdirected) {
			t.Errorf("a node of another cluster: %v", err)
		}
		n4.cluster, n4.joining = "", true
		s.Groups = stuck{s.Groups}
		if node, err := s.Welcome(t.Context(), w); !errors.Is(err, errDead) || node.ID != "" {
			t.Errorf("a node that cannot store it: %+v, %v", node, err)
		}
		m.kill("n4")
		if _, err := s.Welcome(t.Context(), w); !errors.Is(err, errDead) {
			t.Errorf("a dead node: %v", err)
		}
	})
}

// stuck cannot write to its store.
type stuck struct{ Groups }

func (stuck) Arrived() error { return errDead }

func TestTurn(t *testing.T) {
	t.Parallel()
	turn := NewTurn()
	if !turn.Try() || turn.Try() {
		t.Error("the turn is given to two")
	}
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if err := turn.Take(ended); !errors.Is(err, context.Canceled) {
		t.Errorf("waiting for a turn that is taken: %v", err)
	}
	turn.End()
	if err := turn.Take(t.Context()); err != nil {
		t.Errorf("the turn after it was given back: %v", err)
	}
}

// The default of the pause between two looks is no busy loop.
func TestNewServicePauses(t *testing.T) {
	t.Parallel()
	if s := NewService(Config{}); s.Poll != defaultPoll {
		t.Errorf("poll = %v", s.Poll)
	}
	if s := NewService(Config{Poll: time.Second}); s.Poll != time.Second {
		t.Errorf("poll = %v", s.Poll)
	}
}
