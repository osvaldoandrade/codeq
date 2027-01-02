//nolint:revive // the interfaces of the service say what the methods do, and the names of their arguments are a table.
package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"time"

	hraft "github.com/hashicorp/raft"

	membersapp "github.com/osvaldoandrade/codeq/internal/application/membership"
	"github.com/osvaldoandrade/codeq/internal/core/clusterid"
	"github.com/osvaldoandrade/codeq/internal/core/membership"
	"github.com/osvaldoandrade/codeq/internal/leaderforward"
	"github.com/osvaldoandrade/codeq/internal/raft"
	clusterhttp "github.com/osvaldoandrade/codeq/internal/server/http/cluster"
	pebblestore "github.com/osvaldoandrade/codeq/internal/storage/adapter/pebble"
	"github.com/osvaldoandrade/codeq/internal/storage/datadir"
)

// The cluster c1 and its nodes.
const (
	theCluster = "c1"
	nodeLeads  = "n1"
	nodeVotes  = "n2"
	nodeWaits  = "n3"
	// nodeAlone is n1 in a cluster of its own, where no other node answers.
	nodeAlone = "alone"
)

// The state of the Raft group when a question comes.
const (
	theTerm = 3
	// theFence is the last change of the members, and theEntry the last entry.
	theFence = 5
	theEntry = 7
)

func raftAddr(id string) string { return id + ":7000" }

func httpAddr(id string) string { return "http://" + id + ":8080" }

// world is what lies below the services of the nodes: one Raft group, the records of the
// members, and the network between the nodes.
type world struct {
	calls *asked
	// asked is the node that got the question.
	asked  *worldNode
	nodes  map[string]*worldNode
	leader string
	// term, changed and last are the leadership, the last change of the members and the last
	// entry.
	term, changed, last uint64
	members             hraft.Configuration
	records             map[string]membership.Member
}

// worldNode is a node of a world.
type worldNode struct {
	*world

	id   string
	http http.Handler
	// calls are those of the world, with the name of the node when it is not the one that is
	// asked.
	calls *asked
	// joining says that it waits to be added, admitted that it gets the log all the same, and
	// holds that it has something of the cluster.
	joining, admitted, holds bool
}

// newWorld returns the cluster of the node that a question is for.
func newWorld(tokens validators, node string) *world {
	w := &world{
		calls: &asked{calls: []call{}}, nodes: map[string]*worldNode{}, records: map[string]membership.Member{},
		leader: nodeLeads, term: theTerm, changed: theFence, last: theEntry,
	}
	there, on := []string{nodeLeads, nodeVotes, nodeWaits}, node
	if node == nodeAlone {
		there, on = there[:1], nodeLeads
	}
	for _, id := range there {
		n := &worldNode{world: w, id: id, calls: &asked{all: w.calls, node: id}, joining: id == nodeWaits, holds: id != nodeWaits}
		if w.nodes[id] = n; id == on {
			w.asked, n.calls = n, w.calls
		}
		n.calls.writes = n.notLeader
		if !n.joining {
			w.members.Servers = append(w.members.Servers, hraft.Server{Suffrage: hraft.Voter, ID: hraft.ServerID(id), Address: hraft.ServerAddress(raftAddr(id))})
		}
		app := bareApplication(newConfig(), tokens, askedTrail{n.calls}, func() time.Time { return theNow })
		app.Members = askedMembers{n.service(app.Logger), n.calls}
		app.CheckMember = func() error { return membership.CheckServing(n.standing()) }
		app.CheckServing = app.CheckMember
		n.http = newServer(app)
	}
	if w.asked == nil {
		panic(badQuestion("there is no node " + node))
	}
	return w
}

func (n *worldNode) service(logger *slog.Logger) *membersapp.Service {
	return membersapp.NewService(membersapp.Config{
		Groups: n, Nodes: clusterhttp.Nodes{Call: n.call, Report: n.report},
		Records:    func() (map[string]membership.Member, error) { return maps.Clone(n.records), nil },
		Address:    n.addressOf,
		Configured: n.configured,
		AddressIn:  func(addr string, _ int) (string, error) { return addr, nil },
		Cluster:    func() clusterid.State { return clusterid.State{ID: n.cluster()} },
		DataFormat: datadir.FormatVersion,
		Formed:     func() bool { return n.cluster() != "" },
		Turn:       membersapp.NewTurn(), Logger: logger, Poll: time.Microsecond,
	})
}

// configured is the address that the settings of the node have: the members know each other,
// and the one that waits knows nobody.
func (n *worldNode) configured(id string) string {
	if n.nodes[id] == nil || n.nodes[id].id == nodeWaits || n.id == nodeWaits {
		return ""
	}
	return httpAddr(id)
}

func (n *worldNode) addressOf(id string) string {
	if set := n.configured(id); set != "" {
		return set
	}
	return n.records[id].HTTPAddr
}

// member returns what the group has about a node.
func (w *world) member(id string) (hraft.Server, bool) {
	i := slices.IndexFunc(w.members.Servers, func(s hraft.Server) bool { return string(s.ID) == id })
	if i < 0 {
		return hraft.Server{}, false
	}
	return w.members.Servers[i], true
}

// follows reports whether a node gets the log.
func (w *world) follows(id string) bool {
	_, member := w.member(id)
	n := w.nodes[id]
	return member && n != nil && (!n.joining || n.admitted)
}

// cluster is the ID that the data of the node names.
func (n *worldNode) cluster() string {
	if n.holds = n.holds || n.follows(n.id); n.holds {
		return theCluster
	}
	return ""
}

func (n *worldNode) standing() membership.Standing {
	return membership.InCluster([]membership.Standing{n.group(0).Standing(n.id)}, n.joining)
}

// group is the group as the node sees it, after the fence that it has written when it leads.
func (n *worldNode) group(fence uint64) membership.Group {
	g := membership.Group{Address: raftAddr(n.id), Servers: []membership.Server{}}
	if n.cluster() == "" {
		return g
	}
	g.Leader, g.Term, g.LastIndex, g.AppliedIndex, g.Fence = n.leader, n.term, n.last, n.last, fence
	for _, s := range n.members.Servers {
		server := membership.Server{ID: string(s.ID), RaftAddr: string(s.Address), Voter: s.Suffrage == hraft.Voter}
		if n.leader == n.id && n.follows(server.ID) {
			ago := int64(0)
			if server.ID != n.id {
				ago = 12
			}
			server.Answers, server.LastContactMs, server.LastLog = true, &ago, n.last
		}
		g.Servers = append(g.Servers, server)
	}
	slices.SortFunc(g.Servers, func(a, b membership.Server) int { return strings.Compare(a.ID, b.ID) })
	return g
}

// The methods of membersapp.Groups.

func (n *worldNode) Self() string { return n.id }

func (*worldNode) Count() int { return 1 }

func (n *worldNode) Leader(int) string { return n.group(0).Leader }

func (n *worldNode) View(context.Context) (membership.Node, error) {
	return membership.Node{ID: n.id, Cluster: n.cluster(), Joining: n.joining, Groups: []membership.Group{n.group(0)}}, nil
}

func (*worldNode) History() membership.History { return membership.History{} }

func (n *worldNode) Stalled() ([]membership.Stalled, error) {
	return []membership.Stalled{{Last: membership.Entry{Index: n.last, Term: n.term}, Servers: n.group(0).Servers}}, nil
}

func (*worldNode) Recovery() (membership.Recovery, error) { return membership.Recovery{}, nil }

func (*worldNode) Plan(membership.Recovery) error { return errors.New("the group has a leader") }

func (n *worldNode) Admit(w membership.Welcome) error {
	n.calls.record("Admit", "welcome", w)
	n.admitted = true
	return nil
}

func (n *worldNode) Arrived() error {
	n.calls.record("Arrived")
	n.joining = false
	return nil
}

func (n *worldNode) Take(_ context.Context, group int, step membership.Step) (membership.Group, error) {
	n.calls.record("RaftStep", "group", group, "step", step)
	if err := n.take(step); err != nil {
		return membership.Group{}, notTaken(group, err)
	}
	if step.Action == membership.Fence {
		return n.group(n.changed), nil
	}
	return n.group(0), nil
}

// commands are what a step asks Raft for.
var commands = map[membership.Action]hraft.ConfigurationChangeCommand{
	membership.Learn: hraft.AddNonvoter, membership.Promote: hraft.AddVoter, membership.Demote: hraft.DemoteVoter, membership.Remove: hraft.RemoveServer,
}

// take changes the group as Raft does when every member answers.
func (n *worldNode) take(step membership.Step) error {
	if step.Action == membership.Transfer {
		return n.transfer(step.ID)
	}
	change := configurationChange{command: commands[step.Action], id: hraft.ServerID(step.ID), address: hraft.ServerAddress(step.RaftAddr), after: step.After}
	if step.Action == membership.Fence {
		change = configurationChange{command: hraft.AddNonvoter, id: hraft.ServerID(n.id), address: hraft.ServerAddress(raftAddr(n.id))}
	}
	switch {
	case step.ID == n.id && (step.Action == membership.Demote || step.Action == membership.Remove):
		return &raft.ChangeRefusedError{Cause: errLeaderStays}
	case n.leader != n.id:
		return notWritten(raft.ErrNotLeader)
	}
	next, err := nextConfiguration(n.members, n.changed, change)
	if err != nil {
		return &raft.ChangeRefusedError{Cause: err}
	}
	n.last++
	n.members, n.changed = next, n.last
	n.keepsQuorum()
	return nil
}

// keepsQuorum refuses a question whose step leaves the group without a quorum. The leader steps
// down some time later, and until then it may say that it has done this.
func (n *worldNode) keepsQuorum() {
	voters, there := 0, 0
	for _, s := range n.members.Servers {
		if s.Suffrage == hraft.Voter {
			voters++
			if n.follows(string(s.ID)) {
				there++
			}
		}
	}
	if there < membership.Quorum(voters) {
		panic(badQuestion("the step leaves the group without a quorum"))
	}
}

func (n *worldNode) transfer(to string) error {
	target, _ := n.member(to)
	switch {
	case n.leader != n.id:
		return notWritten(raft.ErrNotLeader)
	case to == n.id:
		return nil
	case target.ID == "" || target.Suffrage != hraft.Voter:
		return &raft.NotVoterError{ID: to}
	}
	n.leader = to
	n.term++
	n.last++
	return nil
}

// notLeader is what the store says to a write on a node that does not lead, and nil on the one
// that does.
func (n *worldNode) notLeader() error {
	if n.leader == n.id {
		return nil
	}
	return &pebblestore.NotLeaderError{LeaderURL: n.addressOf(n.leader)}
}

func (n *worldNode) Lead(context.Context) (membersapp.Lead, error) {
	return leadership{n, n.term}, n.notLeader()
}

// leadership is one of a node over the group.
type leadership struct {
	*worldNode

	since uint64
}

func (l leadership) Confirm(context.Context) error {
	if l.leader != l.id || l.term != l.since {
		return &membership.LeadLostError{}
	}
	return nil
}

func (l leadership) Put(ctx context.Context, m membership.Member) error {
	l.calls.record("PutMember", "member", m)
	if err := l.Confirm(ctx); err != nil {
		return err
	}
	l.records[m.ID] = m
	l.last++
	return nil
}

func (l leadership) Delete(ctx context.Context, id string) error {
	l.calls.record("DeleteMember", "id", id)
	if err := l.Confirm(ctx); err != nil {
		return err
	}
	delete(l.records, id)
	l.last++
	return nil
}

// errNoAnswer stands for what the network says about a node that does not answer.
var errNoAnswer = errors.New("no answer")

// at returns the node with an HTTP address.
func (w *world) at(addr string) (*worldNode, bool) {
	for id, n := range w.nodes {
		if httpAddr(id) == addr {
			return n, true
		}
	}
	return nil, false
}

// report is the answer to GET /version.
func (n *worldNode) report(_ context.Context, addr string) (clusterid.Report, error) {
	n.calls.record("AskVersion", "addr", addr)
	to, there := n.at(addr)
	if !there {
		return clusterid.Report{}, fmt.Errorf("ask for its version: %w", &url.Error{Op: "Get", URL: addr + "/version", Err: errNoAnswer})
	}
	empty := to.cluster() == ""
	return clusterid.Report{DataFormat: datadir.FormatVersion, Formed: !empty, ClusterID: to.cluster(), NodeID: to.id, Empty: &empty}, nil
}

// call sends a request to the HTTP API of another node, as leaderforward.Forwarder.Call does.
func (n *worldNode) call(ctx context.Context, method, addr, path string, in, out any) error {
	n.calls.record("AskNode", "method", method, "addr", addr, "path", path, "body", in)
	to, there := n.at(addr)
	if !there {
		return &leaderforward.CallError{Addr: addr, Cause: errNoAnswer}
	}
	request, err := newCall(ctx, method, addr+path, in)
	if err != nil {
		return err
	}
	recorder := httptest.NewRecorder()
	to.http.ServeHTTP(recorder, request)
	response := recorder.Result()
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	switch {
	case err != nil:
		return err
	case response.StatusCode != http.StatusOK:
		return answeredError(addr, response, body)
	}
	return json.Unmarshal(body, out)
}
