//nolint:revive,goconst // the interface of the handlers says what the methods do, and the fields of an operation are a table.
package ops

import (
	"context"
	"net/http"
	"time"

	membersapp "github.com/osvaldoandrade/codeq/internal/application/membership"
	"github.com/osvaldoandrade/codeq/internal/core/membership"
)

var clusterRequestOps = []Op{{
	Name: "http.cluster", In: "node method path claims body", Out: "status body calls",
	From: "the same as http.request, on a node of a cluster with one Raft group; the node is alone, which is n1 as the only member, or n1, which leads the cluster of n1 and n2, or n2, or n3, which waits to be added to them. Every node has the service internal/application/membership.Service, over a group that takes each change at once and by the rules of github.com/hashicorp/raft. calls are what the handler asks of the service, what the service asks of the group, of the records and of the other nodes, and what is written into the trail; one that another node makes has its name as node",
	Do: func(in Args) Answer {
		claims := says{in.claims(3), nil, new(string)}
		w := newWorld(validators{claims, claims}, in.Text(0))
		request := newRequest(in.Text(1), in.Text(2), http.Header{"Authorization": {"Bearer t"}}, in.Bytes(4))
		return answered(w.asked.http, w.calls, in, request).brief()
	},
}}

// askedMembers writes down what the service for the members is asked for, and lets it answer.
type askedMembers struct {
	*membersapp.Service
	*asked
}

func (a askedMembers) Members(ctx context.Context) (membership.Overview, error) {
	a.record("Members")
	return a.Service.Members(ctx)
}

func (a askedMembers) Add(ctx context.Context, m membership.Member, by string, within time.Duration) (membership.Outcome, error) {
	a.record("AddMember", "member", m, "by", by, "within", within)
	return a.Service.Add(ctx, m, by, within)
}

func (a askedMembers) Remove(ctx context.Context, id, by string, force bool) (membership.Outcome, error) {
	a.record("RemoveMember", "id", id, "by", by, "force", force)
	return a.Service.Remove(ctx, id, by, force)
}

func (a askedMembers) RemoveLost(ctx context.Context, id, by string) (membership.Outcome, bool, error) {
	a.record("RemoveLostMember", "id", id, "by", by)
	return a.Service.RemoveLost(ctx, id, by)
}

func (a askedMembers) Transfer(ctx context.Context, to, by string) (membership.Outcome, error) {
	a.record("Transfer", "to", to, "by", by)
	return a.Service.Transfer(ctx, to, by)
}

func (a askedMembers) View(ctx context.Context) (membership.Node, error) {
	a.record("View")
	return a.Service.View(ctx)
}

func (a askedMembers) Welcome(ctx context.Context, w membership.Welcome) (membership.Node, error) {
	a.record("Welcome", "welcome", w)
	return a.Service.Welcome(ctx, w)
}

func (a askedMembers) Take(ctx context.Context, group int, step membership.Step) (membership.Group, error) {
	a.record("Take", "group", group, "step", step)
	return a.Service.Take(ctx, group, step)
}

func (a askedMembers) Transferred(ctx context.Context, t membership.Transferred) (membership.Outcome, error) {
	a.record("Transferred", "transferred", t)
	return a.Service.Transferred(ctx, t)
}
