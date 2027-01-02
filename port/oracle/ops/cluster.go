//nolint:goconst // the fields of an operation are a table.
package ops

import (
	"github.com/osvaldoandrade/codeq/internal/core/clusterid"
	"github.com/osvaldoandrade/codeq/internal/core/membership"
	"github.com/osvaldoandrade/codeq/internal/raft"
	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
)

const members = "internal/core/membership."

// reports returns a field with the answers of other nodes, by the address that gave them.
func (a Args) reports(i int) map[string]clusterid.Report {
	return decoded[map[string]clusterid.Report](a, i)
}

func (a Args) group(i int) membership.Group { return decoded[membership.Group](a, i) }

func (a Args) stalled(i int) []membership.Stalled { return decoded[[]membership.Stalled](a, i) }

var memberOps = []Op{
	{
		Name: "cluster.state", In: "record", Out: "record", From: "internal/core/clusterid.DecodeState, State.Encode",
		Do: func(in Args) Answer {
			state, err := clusterid.DecodeState(in.Bytes(0))
			if err != nil {
				return refused(err)
			}
			return ok(state.Encode())
		},
	},
	{
		Name: "cluster.member", In: "record", Out: "record text", From: members + "DecodeMember, Member.Encode, Member.String",
		Do: func(in Args) Answer {
			member, err := membership.DecodeMember(in.Bytes(0))
			if err != nil {
				return refused(err)
			}
			return ok(member.Encode(), member.String())
		},
	},
	{
		Name: "cluster.valid_member", In: "member", Out: "member", From: members + "Member.Normalized, and then Member.Validate",
		Do: func(in Args) Answer {
			member := decoded[membership.Member](in, 0).Normalized()
			if err := member.Validate(); err != nil {
				return refused(err)
			}
			return ok(encoded(member))
		},
	},
	{
		Name: "cluster.setting", In: "member on setting", Out: "", From: members + "Member.CheckSetting",
		Do: func(in Args) Answer {
			return accepted(decoded[membership.Member](in, 0).CheckSetting(in.Text(1), in.Text(2)))
		},
	},
	{
		Name: "cluster.dialable", In: "address", Out: "dialable", From: members + "Dialable",
		Do: func(in Args) Answer { return ok(membership.Dialable(in.Text(0))) },
	},
	{
		Name: "raft.advertise", In: "address", Out: "", From: "internal/raft.ValidateAdvertiseAddr",
		Do: func(in Args) Answer { return accepted(raft.ValidateAdvertiseAddr(in.Text(0))) },
	},
	{
		Name: "cluster.quorum", In: "voters", Out: "quorum", From: members + "Quorum",
		Do: func(in Args) Answer { return ok(membership.Quorum(in.Int(0))) },
	},
	{
		Name: "cluster.standing", In: "members member voter", Out: "standing", From: members + "StandingIn",
		Do: func(in Args) Answer { return ok(string(membership.StandingIn(in.Int(0), in.Bool(1), in.Bool(2)))) },
	},
	{
		Name: "cluster.serves", In: "standings joining", Out: "standing why_not", From: members + "InCluster, " + members + "CheckServing",
		Do: func(in Args) Answer {
			standing, why := membership.InCluster(decoded[[]membership.Standing](in, 0), in.Bool(1)), ""
			if err := membership.CheckServing(standing); err != nil {
				why = err.Error()
			}
			return ok(string(standing), why)
		},
	},
	{
		Name: "cluster.successor", In: "groups leaving", Out: "id", From: members + "Successor",
		Do: func(in Args) Answer {
			return result(membership.Successor(decoded[[]membership.Group](in, 0), in.Text(1)))
		},
	},
	{
		Name: "cluster.heirs", In: "node", Out: "led heirs", From: members + "Node.Led, Node.Heirs",
		Do: func(in Args) Answer {
			node := decoded[membership.Node](in, 0)
			return ok(encoded(node.Led()), encoded(node.Heirs()))
		},
	},
	{
		Name: "cluster.overview", In: "own others members", Out: "overview", From: members + "NewOverview; the address of a node is that of its record",
		Do: func(in Args) Answer {
			records := decoded[map[string]membership.Member](in, 2)
			address := func(id string) string { return records[id].HTTPAddr }
			return ok(encoded(membership.NewOverview(decoded[membership.Node](in, 0), decoded[map[string]membership.Report](in, 1), address, records)))
		},
	},
}

var stepOps = []Op{
	{
		Name: "cluster.check", In: "what group id address force", Out: "", From: members + "Group.CheckJoin, Group.CheckPromotion, Group.CheckRemoval, Group.CheckTarget",
		Do: func(in Args) Answer {
			group, id := in.group(1), in.Text(2)
			switch in.Text(0) {
			case "join":
				return accepted(group.CheckJoin(id, in.Text(3)))
			case "promotion":
				return accepted(group.CheckPromotion(id))
			case "removal":
				return accepted(group.CheckRemoval(id, in.Bool(4)))
			default:
				return accepted(group.CheckTarget(id))
			}
		},
	},
	{
		Name: "cluster.next", In: "what group id address force prefer", Out: "step again done", From: members + "Group.ToLearn, Group.ToPromote, Group.ToDemote, Group.ToRemove, Group.ToTransfer",
		Do: func(in Args) Answer {
			next, err := nextStep(in)
			if err != nil {
				return refused(err)
			}
			return ok(encoded(next.Step), next.Again, next.Done())
		},
	},
	{
		Name: "cluster.step", In: "step", Out: "", From: members + "Step.Validate",
		Do: func(in Args) Answer { return accepted(decoded[membership.Step](in, 0).Validate()) },
	},
	{
		Name: "cluster.settled", In: "group fence", Out: "settled", From: members + "Group.Settled",
		Do: func(in Args) Answer { return ok(in.group(0).Settled(decoded[membership.Step](in, 1))) },
	},
	{
		Name: "cluster.caught_up", In: "leader node entry", Out: "caught_up", From: members + "CaughtUp",
		Do: func(in Args) Answer { return ok(membership.CaughtUp(in.group(0), in.group(1), in.Uint64(2))) },
	},
	{
		Name: "cluster.newcomer", In: "member ours node format report", Out: "", From: members + "Member.CheckVersion, Member.CheckNode; the address of the member is the same one in every group",
		Do: func(in Args) Answer {
			member, ours := decoded[membership.Member](in, 0), decoded[membership.Node](in, 1)
			if err := member.CheckVersion(clusterid.State{ID: ours.Cluster}, in.Int(3), decoded[clusterid.Report](in, 4)); err != nil {
				return refused(err)
			}
			return accepted(member.CheckNode(ours, decoded[membership.Node](in, 2), func(int) string { return member.RaftAddr }))
		},
	},
	{
		Name: "cluster.welcome", In: "cluster node", Out: "welcome held", From: members + "NewWelcome, Welcome.Validate, Welcome.Held",
		Do: func(in Args) Answer {
			welcome := membership.NewWelcome(decoded[membership.Node](in, 0))
			if err := welcome.Validate(); err != nil {
				return refused(err)
			}
			return ok(encoded(welcome), welcome.Held(decoded[membership.Node](in, 1)))
		},
	},
}

func nextStep(in Args) (membership.Next, error) {
	group, id, force, prefer := in.group(1), in.Text(2), in.Bool(4), in.Text(5)
	switch in.Text(0) {
	case "learn":
		return group.ToLearn(id, in.Text(3))
	case "promote":
		return group.ToPromote(id)
	case "demote":
		return group.ToDemote(id, force, prefer)
	case "remove":
		return group.ToRemove(id, force, prefer)
	default:
		return group.ToTransfer(id)
	}
}

var recoveryOps = []Op{
	{
		Name: "cluster.first_start", In: "may_form others answers", Out: "beginning ids", From: members + "FirstStart.Decide",
		Do: func(in Args) Answer {
			beginning, ids := membership.FirstStart{MayForm: in.Bool(0), Others: decoded[[]string](in, 1), Answers: in.reports(2)}.Decide()
			return ok(int(beginning), encoded(ids))
		},
	},
	{
		Name: "cluster.begin", In: "now captured", Out: "history since recovered", From: members + "Begin, History.Since, History.Recovered",
		Do: func(in Args) Answer {
			history := membership.Begin(in.Time(0), in.Uint64(1))
			return ok(encoded(history), history.Since(), encoded(history.Recovered()))
		},
	},
	{
		Name: "cluster.history", In: "history own answers told groups now", Out: "next void since", From: members + "History.Next, History.Since",
		Do: func(in Args) Answer {
			groups := in.stalled(4)
			next, void, err := decoded[membership.History](in, 0).Next(membership.Start{
				Own: decoded[clusterid.Report](in, 1), Answers: in.reports(2), Told: decoded[membership.Recovery](in, 3), Groups: func() ([]membership.Stalled, error) { return groups, nil }, Now: in.Time(5),
			})
			if err != nil {
				return refused(err)
			}
			return ok(encoded(next), void, next.Since())
		},
	},
	{
		Name: "cluster.missed", In: "own answers", Out: "losses unseen", From: members + "Missed, " + members + "Unseen",
		Do: func(in Args) Answer {
			own := decoded[clusterid.Report](in, 0)
			losses, err := membership.Missed(own, in.reports(1))
			if err != nil {
				return refused(err)
			}
			return ok(encoded(losses), encoded(membership.Unseen(own, in.reports(1))))
		},
	},
	{
		Name: "cluster.lost_quorum", In: "groups", Out: "lost ends", From: members + "LostQuorum, " + members + "Ends",
		Do: func(in Args) Answer {
			return ok(membership.LostQuorum(in.stalled(0)), encoded(membership.Ends(in.stalled(0))))
		},
	},
	{
		Name: "cluster.without", In: "recovery lost self groups now", Out: "recovery changed staying", From: members + "Recovery.Without, " + members + "Staying",
		Do: func(in Args) Answer {
			next, changed, err := decoded[membership.Recovery](in, 0).Without(in.Text(1), in.Text(2), in.stalled(3), in.Time(4))
			if err != nil {
				return refused(err)
			}
			return ok(encoded(next), changed, encoded(membership.Staying(in.stalled(3), next.Lost)))
		},
	},
	{
		Name: "cluster.void", In: "recovery ends now", Out: "why", From: members + "Recovery.Void",
		Do: func(in Args) Answer {
			return ok(decoded[membership.Recovery](in, 0).Void(decoded[[]membership.Entry](in, 1), in.Time(2)))
		},
	},
	recordOp[datadir.Marker]("record.marker", "internal/storage/datadir.Marker"),
	recordOp[membership.History]("record.history", members+"History"),
	recordOp[membership.Recovery]("record.recovery", members+"Recovery"),
}
