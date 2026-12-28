package membership

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/audit"
	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
	core "github.com/osvaldoandrade/codeq/internal/core/membership"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	ourCluster   = "ours"
	ourVersion   = clusterversion.Version(3)
	theirCluster = "theirs"
)

var (
	errDead     = errors.New("the process has died")
	errNoAnswer = domain.ErrOutcomeUnknown.Withf("the connection broke before the answer")
	errNoQuorum = domain.ErrLeaderUnavailable.Withf("too few voters answer")
	errFollower = domain.ErrLeaderUnavailable.Withf("this node does not lead the group")
)

// handOnCall is the call that comes after a transfer.
const handOnCall = "transferred"

// model is a cluster in memory. With the members of its groups it does what
// Raft does: a change needs a quorum and the configuration it was decided on.
// There is no log to read, only how long it is.
type model struct {
	t  *testing.T
	mu sync.Mutex
	// nodes holds every node by its ID, members and others.
	nodes  map[string]*modelNode
	groups []*modelGroup
	// leads counts the leaderships of the first group.
	leads   uint64
	records map[string]core.Member
	// settings are the HTTP addresses in the settings of every node.
	settings map[string]string
	// available is what the cluster version says about member records.
	available error
	// trail has the audit records in the order they were written, and unwritten
	// those of nodes that led no group at the end of their action.
	trail, unwritten []string
}

type modelGroup struct {
	leader string
	// since is when the group lost its last leader.
	since time.Time
	// last is the last entry of the log, and config the last configuration.
	last, config uint64
	servers      []core.Server
}

type modelNode struct {
	id, raftAddr, httpAddr string
	report                 clusterversion.Report
	cluster                string
	// losses are the members that the cluster has gone on without, as far as the
	// data of the node tells.
	losses []string
	down   bool
	// deaf says that no log entry reaches the node, while it answers. lag is
	// how often it has to be asked how far it is before it has the log.
	deaf    bool
	lag     int
	joining bool
	// lost says that the node has lost its data directory while it was a member. The
	// others count its vote until it is removed.
	lost bool
	// admitted lets a node that waits to be added take part in the groups. It
	// lasts as long as the process.
	admitted bool
	// holds is the last entry the node has of each group, and members are the
	// members of each as it knows them.
	holds   []uint64
	members [][]core.Server
	// turn is shared by everything that runs on the node.
	turn *Turn
	// recovery is what the node does when it starts the next time.
	recovery core.Recovery
}

// newModel builds a cluster of members n1 to n<voters>, one group for each
// leader named, and a node n<voters+1> that waits to be added and is slow to
// catch up.
func newModel(t *testing.T, voters int, leaders ...string) *model {
	t.Helper()
	m := &model{t: t, nodes: map[string]*modelNode{}, records: map[string]core.Member{}, settings: map[string]string{}, leads: 1}
	for i := range voters {
		n := m.start(fmt.Sprintf("n%d", i+1), len(leaders))
		m.settings[n.id] = n.httpAddr
	}
	for _, leader := range leaders {
		g := &modelGroup{leader: leader, last: 10, config: 1}
		for i := range voters {
			id := fmt.Sprintf("n%d", i+1)
			g.servers = append(g.servers, core.Server{ID: id, RaftAddr: m.nodes[id].raftAddr, Voter: true})
			m.nodes[id].cluster = ourCluster
		}
		m.groups = append(m.groups, g)
	}
	m.replicate()
	waiting := m.start(fmt.Sprintf("n%d", voters+1), len(leaders))
	waiting.joining, waiting.lag = true, 2
	return m
}

// start adds a node with an empty data directory.
func (m *model) start(id string, groups int) *modelNode {
	n := &modelNode{
		id: id, raftAddr: "host-" + id + ":7000", httpAddr: httpAddr(id), turn: NewTurn(),
		report: clusterversion.Report{NodeID: id, Min: 2, Max: 3},
		holds:  make([]uint64, groups), members: make([][]core.Server, groups),
	}
	m.nodes[id] = n
	return n
}

func httpAddr(id string) string { return "http://" + id }

func newMember(id string) core.Member {
	return core.Member{ID: id, RaftAddr: "host-" + id + ":7000", HTTPAddr: httpAddr(id)}
}

func (g *modelGroup) server(id string) *core.Server {
	i := slices.IndexFunc(g.servers, func(s core.Server) bool { return s.ID == id })
	if i < 0 {
		return nil
	}
	return &g.servers[i]
}

// answers reports whether a node answers the others on their Raft connections.
func (m *model) answers(id string) bool {
	n := m.nodes[id]
	return n != nil && !n.down && (!n.joining || n.admitted)
}

// gets reports whether log entries reach a node.
func (m *model) gets(id string) bool {
	return m.answers(id) && !m.nodes[id].deaf && m.nodes[id].lag == 0
}

// quorum reports whether the voters of a group can commit an entry.
func (m *model) quorum(g *modelGroup) bool {
	voters, there := 0, 0
	for _, s := range g.servers {
		if s.Voter {
			voters++
			if m.gets(s.ID) {
				there++
			}
		}
	}
	return there >= core.Quorum(voters)
}

// replicate brings every member that gets the log up to date.
func (m *model) replicate() {
	for i, g := range m.groups {
		for _, s := range g.servers {
			if m.gets(s.ID) {
				n := m.nodes[s.ID]
				n.holds[i], n.members[i], n.cluster = g.last, slices.Clone(g.servers), ourCluster
			}
		}
	}
}

// asked lets a node that lags catch up a bit.
func (m *model) asked(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if n := m.nodes[id]; n.lag > 0 {
		n.lag--
		m.replicate()
	}
}

// elect gives a group another leader than the one it has, if anybody can lead.
func (m *model) elect(group int) {
	g := m.groups[group]
	was := g.leader
	g.leader, g.since = "", time.Now()
	if group == 0 {
		m.leads++
	}
	if !m.quorum(g) {
		return
	}
	for _, s := range g.servers {
		if s.Voter && s.ID != was && m.gets(s.ID) {
			g.leader = s.ID
			return
		}
	}
}

// kill ends the process of a node. The groups it led elect another one. A
// leader whose quorum has gone with the node steps down.
func (m *model) kill(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nodes[id].down, m.nodes[id].admitted = true, false
	for i, g := range m.groups {
		if g.leader == id || g.leader != "" && !m.quorum(g) {
			m.elect(i)
		}
	}
}

// restart brings a node back with the data it had.
func (m *model) restart(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nodes[id].down = false
	for i, g := range m.groups {
		if g.leader == "" {
			m.elect(i)
		}
	}
	m.replicate()
}

// lose takes away the data directory of a node, which is back at once and waits to be
// added. If it led the first group, that one has another leader by then. The others
// take the node for the leader of its other groups for another second.
func (m *model) lose(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := m.nodes[id]
	n.lost, n.joining, n.admitted, n.cluster, n.losses = true, true, false, "", nil
	n.holds, n.members = make([]uint64, len(m.groups)), make([][]core.Server, len(m.groups))
	if m.groups[0].leader == id {
		m.elect(0)
	}
	time.AfterFunc(time.Second, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		for i, g := range m.groups {
			if g.leader == id {
				m.elect(i)
			}
		}
	})
}

// move gives a group another leader. The old one goes on running.
func (m *model) move(group int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.elect(group)
}

// leaders returns who leads each group.
func (m *model) leaders() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	leaders := make([]string, len(m.groups))
	for i, g := range m.groups {
		leaders[i] = g.leader
	}
	return leaders
}

// take is a step on the node that leads the group.
func (m *model) take(node string, group int, step core.Step) (core.Group, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g := m.groups[group]
	if m.nodes[node].down {
		return core.Group{}, errDead
	}
	if g.leader != node {
		return core.Group{}, errFollower
	}
	switch step.Action {
	case core.Fence:
	case core.Transfer:
		if s := g.server(step.ID); s == nil || !s.Voter || !m.gets(step.ID) {
			return core.Group{}, &core.NotTakenError{Group: group, Cause: errors.New("the target cannot lead")}
		}
		if g.leader = step.ID; group == 0 {
			m.leads++
		}
		m.check(step)
		return m.view(node, group), nil
	default:
		if step.After != g.config {
			return core.Group{}, &core.NotTakenError{Group: group, Cause: fmt.Errorf("configuration changed since %d (latest is %d)", step.After, g.config)}
		}
		if err := m.change(g, step); err != nil {
			return core.Group{}, err
		}
	}
	if !m.quorum(g) {
		return core.Group{}, errNoQuorum
	}
	g.last++
	g.config = g.last
	m.replicate()
	m.check(step)
	view := m.view(node, group)
	if step.Action == core.Fence {
		view.Fence = g.config
	}
	return view, nil
}

func (m *model) change(g *modelGroup, step core.Step) error {
	s := g.server(step.ID)
	switch {
	case step.Action == core.Learn && s == nil:
		g.servers = append(g.servers, core.Server{ID: step.ID, RaftAddr: step.RaftAddr})
		slices.SortFunc(g.servers, func(a, b core.Server) int { return strings.Compare(a.ID, b.ID) })
	case step.Action == core.Learn:
		s.RaftAddr = step.RaftAddr
	case s == nil:
		return fmt.Errorf("%s %s, which is no member", step.Action, step.ID)
	case step.Action == core.Promote:
		s.Voter = true
	case step.ID == g.leader:
		return fmt.Errorf("%s the leader %s", step.Action, step.ID)
	case step.Action == core.Demote:
		s.Voter = false
	case step.Action == core.Remove:
		if s.Voter {
			m.t.Errorf("%s leaves a group while it votes there", step.ID)
		}
		g.servers = slices.DeleteFunc(g.servers, func(s core.Server) bool { return s.ID == step.ID })
	}
	return nil
}

// check looks at the whole cluster after a step. Wherever an operation stops
// next, this is what it leaves behind.
func (m *model) check(step core.Step) {
	for id, n := range m.nodes {
		votes, memberOf := 0, 0
		for i, g := range m.groups {
			if s := g.server(id); s != nil {
				memberOf++
				if s.Voter {
					votes++
				}
				if s.Voter && !n.down && !n.deaf && !n.lost && n.holds[i] < g.last {
					m.t.Errorf("after %+v %s votes in group %d and has not caught up with it", step, id, i)
				}
			}
			if g.leader == id && (g.server(id) == nil || !g.server(id).Voter) {
				m.t.Errorf("after %+v %s leads group %d without a vote", step, id, i)
			}
		}
		if votes > 0 && (memberOf != len(m.groups) || n.joining && !n.lost) {
			m.t.Errorf("after %+v %s has %d votes, is a member of %d groups out of %d, and waits to be added: %v", step, id, votes, memberOf, len(m.groups), n.joining)
		}
	}
}

// view is what a node knows about one group.
func (m *model) view(node string, group int) core.Group {
	n, g := m.nodes[node], m.groups[group]
	v := core.Group{Number: group, Address: n.raftAddr, Term: 1, AppliedIndex: n.holds[group], LastIndex: n.holds[group], Servers: slices.Clone(n.members[group])}
	if slices.ContainsFunc(v.Servers, func(s core.Server) bool { return s.ID == node }) {
		v.Leader = g.leader
	}
	if g.leader != node {
		return v
	}
	for i, s := range v.Servers {
		if m.answers(s.ID) {
			ago := int64(1)
			v.Servers[i].Answers, v.Servers[i].LastContactMs, v.Servers[i].LastLog = true, &ago, m.nodes[s.ID].holds[group]
		}
	}
	return v
}

// expect compares the members of every group with want: the IDs of the voters,
// and of the others with a minus in front.
func (m *model) expect(what string, want ...string) {
	m.t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, g := range m.groups {
		var got []string
		for _, s := range g.servers {
			if !s.Voter {
				s.ID = "-" + s.ID
			}
			got = append(got, s.ID)
		}
		slices.SortFunc(got, func(a, b string) int { return strings.Compare(strings.TrimPrefix(a, "-"), strings.TrimPrefix(b, "-")) })
		if !slices.Equal(got, want) {
			m.t.Errorf("%s: group %d has the members %q, want %q", what, i, got, want)
		}
	}
}

// caller is the node an operation runs on. It counts what the operation does
// with the cluster, and lets something go wrong at one of these calls.
type caller struct {
	m    *model
	node string
	// at is the call at which goes happens in place of the effect of the call,
	// counted from 1, or zero.
	at   int
	goes func(c *caller, effect func() error) error

	mu sync.Mutex
	// calls names every call so far.
	calls []string
}

func (c *caller) do(what string, effect func() error) error {
	c.mu.Lock()
	c.calls = append(c.calls, what)
	now := len(c.calls) == c.at
	c.mu.Unlock()
	if now {
		return c.goes(c, effect)
	}
	return effect()
}

// alive runs something on the node, unless it has died.
func (c *caller) alive(run func() error) error {
	c.m.mu.Lock()
	down := c.m.nodes[c.node].down
	c.m.mu.Unlock()
	if down {
		return errDead
	}
	return run()
}

// service returns the service of a node.
func (c *caller) service() *Service {
	c.m.mu.Lock()
	defer c.m.mu.Unlock()
	return NewService(Config{
		Groups: modelGroups{c}, Nodes: modelNodes{c}, Turn: c.m.nodes[c.node].turn,
		Records: func() (map[string]core.Member, error) {
			c.m.mu.Lock()
			defer c.m.mu.Unlock()
			return maps.Clone(c.m.records), nil
		},
		Address:    c.m.address,
		Configured: c.m.configured,
		AddressIn:  func(addr string, _ int) (string, error) { return addr, nil },
		Cluster: func() clusterversion.State {
			c.m.mu.Lock()
			defer c.m.mu.Unlock()
			return clusterversion.State{ID: c.m.nodes[c.node].cluster, Version: ourVersion}
		},
		Feature: func() error { return c.m.available },
		Logger:  slog.New(slog.NewTextHandler(c.m.t.Output(), nil)),
	})
}

// on returns the service of a node on which nothing goes wrong.
func (m *model) on(node string) *Service { return (&caller{m: m, node: node}).service() }

// address knows a node by the settings, which name those of the start, or by its
// record.
func (m *model) address(id string) string {
	if addr := m.configured(id); addr != "" {
		return addr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.records[id].HTTPAddr
}

func (m *model) configured(id string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.settings[id]
}

// at returns the node that runs at an address, or nil.
func (m *model) at(addr string) *modelNode {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, n := range m.nodes {
		if n.httpAddr == addr && !n.down {
			return n
		}
	}
	return nil
}

type modelGroups struct{ *caller }

func (g modelGroups) Self() string { return g.node }
func (g modelGroups) Count() int   { return len(g.m.groups) }

func (g modelGroups) Leader(group int) string {
	g.m.mu.Lock()
	defer g.m.mu.Unlock()
	return g.m.view(g.node, group).Leader
}

func (g modelGroups) Leadership(group int) core.Leadership {
	g.m.mu.Lock()
	defer g.m.mu.Unlock()
	seen := core.Leadership{Leader: g.m.view(g.node, group).Leader}
	if group == 0 {
		seen.Term = g.m.leads
	}
	return seen
}

func (g modelGroups) View(context.Context) (node core.Node, err error) {
	err = g.do("view itself", func() error {
		return g.alive(func() error {
			g.m.mu.Lock()
			defer g.m.mu.Unlock()
			n := g.m.nodes[g.node]
			node = core.Node{ID: g.node, Cluster: n.cluster, Losses: n.losses, Joining: n.joining}
			for i := range g.m.groups {
				node.Groups = append(node.Groups, g.m.view(g.node, i))
			}
			return nil
		})
	})
	return node, err
}

func (g modelGroups) Take(_ context.Context, group int, step core.Step) (after core.Group, err error) {
	err = g.do(named(group, step), func() (err error) {
		after, err = g.m.take(g.node, group, step)
		return err
	})
	return after, err
}

func (g modelGroups) Admit(w core.Welcome) error {
	return g.do("admit", func() error {
		g.m.mu.Lock()
		defer g.m.mu.Unlock()
		if len(w.Terms) != len(g.m.groups) || slices.Contains(w.Terms, 0) {
			g.m.t.Errorf("%s is admitted by leaders of the terms %v", g.node, w.Terms)
		}
		n := g.m.nodes[g.node]
		n.losses, n.admitted = w.Losses, true
		g.m.replicate()
		return nil
	})
}

func (g modelGroups) Arrived() error {
	g.m.mu.Lock()
	defer g.m.mu.Unlock()
	g.m.nodes[g.node].joining = false
	return nil
}

func (g modelGroups) Stalled() (groups []core.Stalled, err error) {
	return groups, g.alive(func() error {
		g.m.mu.Lock()
		defer g.m.mu.Unlock()
		n := g.m.nodes[g.node]
		for i, group := range g.m.groups {
			stalled := core.Stalled{Last: core.Entry{Index: n.holds[i], Term: 1}, Servers: slices.Clone(n.members[i])}
			if group.leader == "" {
				stalled.Silent = time.Since(group.since)
			}
			groups = append(groups, stalled)
		}
		return nil
	})
}

func (g modelGroups) History() core.History {
	g.m.mu.Lock()
	defer g.m.mu.Unlock()
	return core.History{Losses: g.m.nodes[g.node].losses}
}

func (g modelGroups) Recovery() (r core.Recovery, err error) {
	return r, g.alive(func() error {
		g.m.mu.Lock()
		defer g.m.mu.Unlock()
		r = g.m.nodes[g.node].recovery
		return nil
	})
}

func (g modelGroups) Plan(r core.Recovery) error {
	return g.do("plan", func() error {
		g.m.mu.Lock()
		defer g.m.mu.Unlock()
		g.m.nodes[g.node].recovery = r
		return nil
	})
}

func (g modelGroups) Lead(context.Context) (lead Lead, err error) {
	err = g.do("lead", func() error {
		return g.alive(func() error {
			g.m.mu.Lock()
			defer g.m.mu.Unlock()
			if leader := g.m.groups[0].leader; leader != g.node {
				return &elsewhereError{leader: leader}
			}
			lead = modelLead{g.caller, g.m.leads}
			return nil
		})
	})
	return lead, err
}

// elsewhereError is what the store answers on a node that does not lead.
type elsewhereError struct{ leader string }

func (e *elsewhereError) Error() string { return "the first group is led by " + e.leader }
func (e *elsewhereError) Unwrap() error { return domain.ErrLeaderUnavailable }
func (e *elsewhereError) LeaderHTTPAddr() string {
	if e.leader == "" {
		return ""
	}
	return httpAddr(e.leader)
}

type modelLead struct {
	*caller
	number uint64
}

// holds runs something while the leadership lasts.
func (l modelLead) holds(what string, run func()) error {
	return l.do(what, func() error {
		return l.alive(func() error {
			l.m.mu.Lock()
			defer l.m.mu.Unlock()
			if l.m.leads != l.number || !l.m.quorum(l.m.groups[0]) {
				return &core.LeadLostError{}
			}
			run()
			return nil
		})
	})
}

func (l modelLead) Confirm(context.Context) error { return l.holds("confirm", func() {}) }

func (l modelLead) Put(_ context.Context, m core.Member) error {
	return l.holds("put "+m.ID, func() { l.m.records[m.ID] = m })
}

func (l modelLead) Delete(_ context.Context, id string) error {
	return l.holds("delete "+id, func() { delete(l.m.records, id) })
}

type modelNodes struct{ *caller }

// named is the name of a step in the list of calls.
func named(group int, step core.Step) string {
	return fmt.Sprintf("%s %s%s in group %d", step.Action, step.For, step.ID, group)
}

// ask runs something on the node at an address.
func (n modelNodes) ask(what, addr string, run func(target *Service) error) error {
	return n.do(what+" at "+addr, func() error {
		return n.alive(func() error {
			target := n.m.at(addr)
			if target == nil {
				return domain.ErrLeaderUnavailable.Withf("%s: connection refused", addr)
			}
			return run(n.m.on(target.id))
		})
	})
}

func (n modelNodes) Version(_ context.Context, addr string) (report clusterversion.Report, err error) {
	err = n.ask("version", addr, func(target *Service) error {
		n.m.mu.Lock()
		defer n.m.mu.Unlock()
		node := n.m.nodes[target.Groups.Self()]
		report = node.report
		report.ClusterID = node.cluster
		return nil
	})
	return report, err
}

func (n modelNodes) View(ctx context.Context, addr string) (node core.Node, err error) {
	err = n.ask("view", addr, func(target *Service) (err error) {
		node, err = target.View(ctx)
		return err
	})
	return node, err
}

func (n modelNodes) Welcome(ctx context.Context, addr string, w core.Welcome) (node core.Node, err error) {
	err = n.ask("welcome", addr, func(target *Service) (err error) {
		n.m.asked(target.Groups.Self())
		node, err = target.Welcome(ctx, w)
		return err
	})
	return node, err
}

func (n modelNodes) Take(ctx context.Context, addr string, group int, step core.Step) (after core.Group, err error) {
	err = n.ask(named(group, step), addr, func(target *Service) (err error) {
		after, err = target.Take(ctx, group, step)
		return err
	})
	return after, err
}

func (n modelNodes) Transferred(ctx context.Context, addr string, t core.Transferred) error {
	return n.ask(handOnCall, addr, func(target *Service) error {
		return n.m.recorded(ctx, target, audit.ClusterTransfer, "", func(ctx context.Context) error {
			_, err := target.Transferred(ctx, t)
			return err
		})
	})
}

func (n modelNodes) Remove(ctx context.Context, addr, id string, force bool) (outcome core.Outcome, err error) {
	err = n.ask("remove "+id, addr, func(target *Service) error {
		return n.m.recorded(ctx, target, audit.ClusterMemberRemove, id, func(ctx context.Context) (err error) {
			outcome, err = target.Remove(ctx, id, "", force)
			return err
		})
	})
	return outcome, err
}

// recorded runs the request of an action on a node behind the audit trail, as the
// server does. Only a node that leads a group can write the record.
func (m *model) recorded(ctx context.Context, on *Service, action audit.Action, target string, run func(ctx context.Context) error) error {
	entry := audit.Open(audit.Subject{Action: action, Target: target}, true, time.Now)
	err := run(audit.NewContext(ctx, entry))
	record, verdict := entry.Close(audit.Answer{Code: domain.CodeOf(err)})
	if verdict == audit.Silent {
		return err
	}
	words := []string{string(record.Action), record.Target, string(record.Outcome)}
	if record.Code != "" {
		words = append(words, record.Code)
	}
	for _, name := range slices.Sorted(maps.Keys(record.Detail)) {
		words = append(words, fmt.Sprintf("%s=%v", name, record.Detail[name]))
	}
	line := strings.Join(words, " ")
	if slices.Contains(m.leaders(), on.Groups.Self()) {
		m.trail = append(m.trail, line)
	} else {
		m.unwritten = append(m.unwritten, line)
	}
	return err
}
