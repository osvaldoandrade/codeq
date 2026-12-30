package membership

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	core "github.com/osvaldoandrade/codeq/internal/core/membership"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// admin sends the requests of an operator to one node.
type admin struct {
	m *model
	s *Service
}

func (a admin) add(m core.Member, within time.Duration) error {
	return a.m.recorded(a.m.t.Context(), a.s, audit.ClusterMemberAdd, "", func(ctx context.Context) error {
		_, err := a.s.Add(ctx, m, "ops", within)
		return err
	})
}

func (a admin) remove(id string, force bool) error {
	return a.m.recorded(a.m.t.Context(), a.s, audit.ClusterMemberRemove, id, func(ctx context.Context) error {
		if force {
			if _, planned, err := a.s.RemoveLost(ctx, id, "ops"); planned || err != nil {
				return err
			}
		}
		_, err := a.s.Remove(ctx, id, "ops", force)
		return err
	})
}

func (a admin) transfer(to string) error {
	return a.m.recorded(a.m.t.Context(), a.s, audit.ClusterTransfer, "", func(ctx context.Context) error {
		_, err := a.s.Transfer(ctx, to, "ops")
		return err
	})
}

// expectTrail compares the records since the last call with the ones wanted, and
// those that nobody could write.
func (m *model) expectTrail(what string, trail, unwritten []string) {
	m.t.Helper()
	if !slices.Equal(m.trail, trail) || !slices.Equal(m.unwritten, unwritten) {
		m.t.Errorf("%s: the trail has\n%q\nand nobody could write\n%q\nwant\n%q\nand\n%q", what, m.trail, m.unwritten, trail, unwritten)
	}
	m.trail, m.unwritten = nil, nil
}

// Each change of the cluster leaves one record, whichever node ends it, and one
// that changes nothing leaves none.
func TestEveryChangeOfTheClusterLeavesOneRecord(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newModel(t, 3, "n1", "n2", "n1")
		n1 := admin{m, m.on("n1")}
		succeeds := func(what string, err error) {
			t.Helper()
			if err != nil {
				t.Errorf("%s: %v", what, err)
			}
		}
		ends := func(what string, err error, code *domain.Error) {
			t.Helper()
			if !errors.Is(err, code) {
				t.Errorf("%s: %v, want %s", what, err, code.Code)
			}
		}

		ends("an invalid add", n1.add(core.Member{ID: "n4"}, time.Minute), domain.ErrInvalidRequest)
		m.nodes["n4"].report.DataFormat = 2
		ends("an add of a build with another data format", n1.add(newMember("n4"), time.Minute), domain.ErrMemberRefused)
		m.expectTrail("before the add", []string{"cluster.member_add n4 refused member_refused raftAddr=host-n4:7000"}, nil)

		m.nodes["n4"].report.DataFormat, m.nodes["n4"].deaf = ourFormat, true
		ends("an add of a node that gets no log", n1.add(newMember("n4"), time.Second), domain.ErrMemberNotReady)
		ends("and once more", n1.add(newMember("n4"), time.Second), domain.ErrMemberNotReady)
		m.expectTrail("while n4 gets no log", []string{"cluster.member_add n4 partial member_not_ready groups=3 raftAddr=host-n4:7000"}, nil)
		m.nodes["n4"].deaf = false
		succeeds("the add", n1.add(newMember("n4"), time.Minute))
		succeeds("the add once more", n1.add(newMember("n4"), time.Minute))
		m.settings["n4"], m.nodes["n4"].httpAddr = "https://n4", "https://n4"
		moved := newMember("n4")
		moved.HTTPAddr = "https://n4"
		succeeds("an add with another address", n1.add(moved, time.Minute))
		m.expectTrail("the adds", []string{
			"cluster.member_add n4 succeeded groups=3 raftAddr=host-n4:7000",
			"cluster.member_add n4 succeeded groups=1 raftAddr=host-n4:7000",
		}, nil)

		succeeds("a transfer to the node that decides", n1.transfer("n1"))
		m.expectTrail("the lead of one group", []string{"cluster.transfer n1 succeeded groups=1"}, nil)
		succeeds("a transfer to another node", n1.transfer("n3"))
		m.expectTrail("the lead of all groups", []string{"cluster.transfer n3 succeeded groups=3"}, nil)
		n3 := admin{m, m.on("n3")}
		succeeds("a transfer that is done already", n3.transfer("n3"))
		ends("a transfer to nobody", n3.transfer("n9"), domain.ErrMemberRefused)
		m.expectTrail("after the transfer", []string{"cluster.transfer n9 refused member_refused"}, nil)

		// The next leader removes the one that decides.
		succeeds("the leader removes itself", n3.remove("n3", false))
		n1 = admin{m, m.on(m.leaders()[0])}
		succeeds("the removal once more", n1.remove("n3", false))
		m.expectTrail("the removal of the leader", []string{"cluster.member_remove n3 succeeded force=false groups=3"}, nil)
		m.kill("n4")
		ends("a removal that costs the quorum", n1.remove("n2", false), domain.ErrQuorumAtRisk)
		succeeds("the removal of a dead node", n1.remove("n4", true))
		m.expectTrail("the other removals", []string{
			"cluster.member_remove n2 refused quorum_at_risk force=false",
			"cluster.member_remove n4 succeeded force=true groups=3",
		}, nil)
	})
}

// What a node cannot write into the trail itself is not lost without a word: the
// server puts such a record into its log.
func TestRecordsThatNobodyCanWrite(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		// The new leader of every group does not answer over HTTP.
		m := newModel(t, 3, "n1", "n1")
		s, log := m.logged("n1")
		s.Address = func(string) string { return "" }
		if err := (admin{m, s}).transfer("n2"); err != nil {
			t.Errorf("the transfer is done and says %v", err)
		}
		m.expectTrail("the transfer", nil, []string{"cluster.transfer n2 succeeded groups=2"})
		if got := events(log); !slices.Equal(got, []string{eventWithoutAudit, eventTransferred}) {
			t.Errorf("the log says %s", log)
		}

		// The next leader has removed the node, and its answer is lost.
		m = newModel(t, 4, "n1", "n1")
		s = m.on("n1")
		s.Nodes = lossy{s.Nodes}
		if err := (admin{m, s}).remove("n1", false); domain.CodeOf(err) != domain.ErrLeaderUnavailable.Code {
			t.Errorf("a removal without an answer: %v", err)
		}
		m.expectTrail("the removal", []string{"cluster.member_remove n1 succeeded force=false groups=2"},
			[]string{"cluster.member_remove n1 partial leader_unavailable force=false groups=1"})

		// Without a quorum there is no leader who could write.
		m = newModel(t, 3, "n1", "n1")
		m.kill("n2")
		m.kill("n3")
		time.Sleep(core.LostAfter)
		n1 := admin{m, m.on("n1")}
		for _, id := range []string{"n2", "n2", "n9"} {
			if err := n1.remove(id, true); err != nil {
				t.Errorf("leave %s behind: %v", id, err)
			}
		}
		if err := n1.remove("n1", true); !errors.Is(err, domain.ErrMemberRefused) {
			t.Errorf("leave the node itself behind: %v", err)
		}
		m.expectTrail("the order", nil, []string{
			"cluster.member_remove n2 succeeded force=true planned=true",
			"cluster.member_remove n1 refused member_refused force=true",
		})
	})
}

// A node takes the record of a transfer only for its own cluster, and only one
// that can be true.
func TestTheRecordOfATransferIsChecked(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		m := newModel(t, 3, "n1", "n1")
		s := m.on("n1")
		if o, err := s.Transferred(t.Context(), core.Transferred{Cluster: ourCluster, Groups: 2}); err != nil || o != (core.Outcome{ID: "n1", Groups: 2, Changed: true}) {
			t.Errorf("a transfer of both groups: %+v, %v", o, err)
		}
		if _, err := s.Transferred(t.Context(), core.Transferred{Cluster: theirCluster, Groups: 2}); !errors.Is(err, domain.ErrMemberRefused) {
			t.Errorf("a transfer in another cluster: %v", err)
		}
		for _, groups := range []int{0, 3} {
			if _, err := s.Transferred(t.Context(), core.Transferred{Cluster: ourCluster, Groups: groups}); !errors.Is(err, domain.ErrInvalidRequest) {
				t.Errorf("a transfer of %d groups: %v", groups, err)
			}
		}
	})
}
