//nolint:revive,goconst // the interface of the handlers says what the methods do, and the fields of an operation are a table.
package ops

import (
	"context"
	"net/http"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/membership"
)

var clusterRequestOps = []Op{{
	Name: "http.cluster", In: "method path claims body", Out: "status body calls",
	From: "the same as http.request, on the leader n1 of a cluster of two nodes; its service checks what it is asked as internal/application/membership.Service does before it asks another node, writes it down and has done it",
	Do: func(in Args) Answer {
		claims, storage := says{in.claims(2), nil, new(string)}, &asked{calls: []call{}}
		app := newApplication(validators{claims, claims}, storage)
		app.Members = askedMembers{storage}
		return ask(app, storage, newRequest(in.Text(0), in.Text(1), http.Header{"Authorization": {"Bearer t"}}, in.Bytes(3))).brief()
	},
}}

// askedMembers is the service for the members of the cluster c1, whose one group n1 leads.
type askedMembers struct{ *asked }

var theNode = membership.Node{ID: "n1", Cluster: "c1", Groups: []membership.Group{theGroup}}

var theGroup = membership.Group{
	Leader: "n1", Address: "n1:7000", Term: 3, LastIndex: 7, AppliedIndex: 7,
	Servers: []membership.Server{{ID: "n1", RaftAddr: "n1:7000", Voter: true}, {ID: "n2", RaftAddr: "n2:7000", Voter: true}},
}

func (askedMembers) Available() error { return nil }

func (a askedMembers) changed(id string) membership.Outcome {
	return membership.Outcome{ID: id, Groups: len(theNode.Groups), Changed: true}
}

func (a askedMembers) Members(context.Context) (membership.Overview, error) {
	a.record("Members")
	records := map[string]membership.Member{"n1": {ID: "n1", RaftAddr: "n1:7000", HTTPAddr: "http://n1:8080"}, "n2": {ID: "n2", RaftAddr: "n2:7000", HTTPAddr: "http://n2:8080"}}
	return membership.NewOverview(theNode, map[string]membership.Report{}, func(id string) string { return records[id].HTTPAddr }, records), nil
}

func (a askedMembers) Add(_ context.Context, m membership.Member, by string, within time.Duration) (membership.Outcome, error) {
	m = m.Normalized()
	if err := m.Validate(); err != nil {
		return membership.Outcome{}, err
	}
	a.record("AddMember", "member", m, "by", by, "within", within)
	return a.changed(m.ID), nil
}

func (a askedMembers) Remove(_ context.Context, id, by string, force bool) (membership.Outcome, error) {
	a.record("RemoveMember", "id", id, "by", by, "force", force)
	return a.changed(id), nil
}

// RemoveLost has nothing to do while there is a leader.
func (a askedMembers) RemoveLost(_ context.Context, id, by string) (membership.Outcome, bool, error) {
	a.record("RemoveLostMember", "id", id, "by", by)
	return membership.Outcome{}, false, nil
}

func (a askedMembers) Transfer(_ context.Context, to, by string) (membership.Outcome, error) {
	a.record("Transfer", "to", to, "by", by)
	return a.changed("n2"), nil
}

func (a askedMembers) View(context.Context) (membership.Node, error) {
	a.record("View")
	return theNode, nil
}

func (a askedMembers) Welcome(_ context.Context, w membership.Welcome) (membership.Node, error) {
	if err := w.Validate(); err != nil {
		return membership.Node{}, err
	}
	a.record("Welcome", "welcome", w)
	return theNode, w.CheckLayout(len(theNode.Groups))
}

func (a askedMembers) Take(_ context.Context, group int, step membership.Step) (membership.Group, error) {
	if err := step.Validate(); err != nil {
		return membership.Group{}, err
	}
	a.record("Take", "group", group, "step", step)
	return theGroup, nil
}

func (a askedMembers) Transferred(_ context.Context, t membership.Transferred) (membership.Outcome, error) {
	a.record("Transferred", "transferred", t)
	return a.changed(theNode.ID), t.Check(theNode.Cluster, len(theNode.Groups))
}
