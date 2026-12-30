// Package membership changes which nodes belong to a Raft cluster while it
// serves tasks, and moves its leadership (ADR 0023).
//
// Every shard is a Raft group with members of its own, and an operation walks
// through all of them. It can stop anywhere on the way: the process dies, the
// leadership moves, a node stops to answer. Two rules make every state it can
// leave behind harmless, and every operation safe to repeat.
//
// A node that votes in one group is a member of all of them and has caught up
// with each. So a node that joins becomes a member of every group before it
// votes in the first one, and a node that leaves loses its vote in every group
// before it leaves the first one. It serves requests from its first vote to its
// last.
//
// One node decides, the leader of the first group, one operation at a time. It
// changes a group in three steps. It writes the members into the log of the
// group as they are, which is a fence. It has a quorum confirm that it still
// leads the first group. Then it decides and makes the change, which names the
// fence and is refused when anything has changed the members since. When another
// node takes over, its first look writes a fence into every group. What the node
// before it has decided is refused from then on, however late it arrives, and
// that node cannot decide anything new.
package membership

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/osvaldoandrade/codeq/internal/core/clusterid"
	core "github.com/osvaldoandrade/codeq/internal/core/membership"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

const (
	// DefaultAddTimeout is how long an Add waits for the new member when the
	// caller does not say.
	DefaultAddTimeout = 2 * time.Minute
	// ChangeTimeout bounds a removal and a transfer. Both consist of a few log
	// entries for each group and wait for nobody who is healthy.
	ChangeTimeout = 30 * time.Second

	// defaultPoll separates two looks at something that has to get ready.
	defaultPoll = 200 * time.Millisecond
	// reportTimeout bounds the answer of one node that is only asked how it is.
	reportTimeout = 2 * time.Second
)

// Groups are the shard groups as this node is part of them.
type Groups interface {
	// Self returns the ID of this node, and Count how many groups there are.
	Self() string
	Count() int
	// Leader returns who leads a group as far as this node knows, or "".
	Leader(group int) string
	// Lead returns this node's leadership of the first group. On any other node
	// the error says who has it (domain.LeaderHint).
	Lead(ctx context.Context) (Lead, error)
	// View returns the part of this node in every group.
	View(ctx context.Context) (core.Node, error)
	// Take does one step in a group that this node leads, and returns the group
	// after it.
	Take(ctx context.Context, group int, step core.Step) (core.Group, error)
	// Admit lets this node take part in the groups as one that is being added:
	// it gets the log from the leaders that the welcome tells it to follow.
	// Arrived ends that, and what core.Node.Joining says with it.
	Admit(w core.Welcome) error
	Arrived() error
	// History returns the history of the cluster as this node knows it, with what
	// core.Node.Began and Losses say about the node.
	History() core.History
	// Stalled returns what this node knows about every group when it hears no
	// leader, and since when.
	Stalled() ([]core.Stalled, error)
	// Recovery returns what this node was told to do with its groups when it
	// starts the next time. The zero value is nothing. Plan replaces it.
	Recovery() (core.Recovery, error)
	Plan(r core.Recovery) error
}

// Lead is one leadership of the first group. It ends with the leadership and
// does not come back with the next one.
type Lead interface {
	// Confirm has a quorum confirm that the leadership has not ended.
	Confirm(ctx context.Context) error
	// Put and Delete write the record of a member. They fail once the
	// leadership has ended.
	Put(ctx context.Context, m core.Member) error
	Delete(ctx context.Context, id string) error
}

// Nodes are the other nodes, each at its HTTP base URL. Version asks one who it
// is, without credentials. The others call the method of Service with the same
// name on that node, with the credentials of the request the context belongs to.
type Nodes interface {
	Version(ctx context.Context, addr string) (clusterid.Report, error)
	View(ctx context.Context, addr string) (core.Node, error)
	Welcome(ctx context.Context, addr string, w core.Welcome) (core.Node, error)
	Take(ctx context.Context, addr string, group int, step core.Step) (core.Group, error)
	Remove(ctx context.Context, addr, id string, force bool) (core.Outcome, error)
	Transferred(ctx context.Context, addr string, t core.Transferred) error
}

// Config is what a Service works with.
type Config struct {
	Groups Groups
	Nodes  Nodes
	// Records returns the member records this node holds. Address returns the
	// HTTP address of a node, or "". It is the one that Configured returns, which
	// knows the settings of this node alone, and else the one in the record.
	Records    func() (map[string]core.Member, error)
	Address    func(id string) string
	Configured func(id string) string
	// AddressIn returns the Raft address of a node in a group, from the one it
	// has in the first group.
	AddressIn func(raftAddr string, group int) (string, error)
	// Cluster returns the record of the cluster, and DataFormat the format of
	// the data that its builds read and write.
	Cluster    func() clusterid.State
	DataFormat int
	// Formed reports whether the cluster has its record, and with it its ID.
	Formed func() bool
	// Turn is shared with everything else that must not run while the members
	// change.
	Turn   *Turn
	Logger *slog.Logger
	// Poll separates two looks at something that has to get ready. Zero selects
	// the default.
	Poll time.Duration
}

// Service carries out what an operator asks for.
type Service struct {
	Config
}

// NewService builds the service.
func NewService(cfg Config) *Service {
	if cfg.Poll <= 0 {
		cfg.Poll = defaultPoll
	}
	return &Service{Config: cfg}
}

// errNoRecord refuses to change or to show the members of a cluster that has no
// ID yet: its nodes name the cluster by it when they ask something of each other.
var errNoRecord = domain.ErrFeatureUnavailable.Withf("the cluster has no ID yet; it gets one as soon as its leader has heard from every member, see GET /version")

// Available returns an error while the cluster cannot change its members, or
// show them, because it has no ID yet.
func (s *Service) Available() error {
	if !s.Formed() {
		return errNoRecord
	}
	return nil
}

// View returns the part of this node in every group, as it sees them. Another
// node asks for it when it changes the members.
func (s *Service) View(ctx context.Context) (core.Node, error) { return s.Groups.View(ctx) }

// Welcome tells this node that it is a member of every group. From then on it gets
// the log. Once it holds the entries of the welcome it does not wait to be added
// any more, and serves as soon as it has a vote. Until then it only reports how far
// it is. A node that has started again since needs another welcome, so the one who
// adds it repeats them.
func (s *Service) Welcome(ctx context.Context, w core.Welcome) (core.Node, error) {
	if err := w.Validate(); err != nil {
		return core.Node{}, err
	}
	node, err := s.Groups.View(ctx)
	if err != nil {
		return core.Node{}, err
	}
	if node.Cluster != "" && node.Cluster != w.Cluster {
		return core.Node{}, &core.MisdirectedStepError{Meant: w.Cluster, Here: node.Cluster}
	}
	if err := w.CheckLayout(len(node.Groups)); err != nil {
		return core.Node{}, err
	}
	if !node.Joining {
		return node, nil
	}
	if !w.Held(node) {
		if err := s.Groups.Admit(w); err != nil {
			return core.Node{}, err
		}
		return node, nil
	}
	if err := s.Groups.Arrived(); err != nil {
		return core.Node{}, err
	}
	node.Joining = false
	return node, nil
}

// Take does one step in a group that this node leads, for the node that changes
// the members. That one has decided it, and has asked whether the cluster has
// its ID.
func (s *Service) Take(ctx context.Context, group int, step core.Step) (core.Group, error) {
	if err := step.Validate(); err != nil {
		return core.Group{}, err
	}
	if here := s.Cluster().ID; step.Cluster != here {
		return core.Group{}, &core.MisdirectedStepError{Meant: step.Cluster, Here: here}
	}
	if group < 0 || group >= s.Groups.Count() {
		return core.Group{}, domain.ErrNotFound.Withf("there is no group %d", group)
	}
	return s.Groups.Take(ctx, group, step)
}

// Members returns who belongs to the cluster, group by group. The leader of the
// first group answers it. While that group has no leader any node does, with
// what it knows: who the members are, and which of them answer.
func (s *Service) Members(ctx context.Context) (core.Overview, error) {
	if err := s.Available(); err != nil {
		return core.Overview{}, err
	}
	if err := s.elsewhere(ctx); err != nil {
		return core.Overview{}, err
	}
	own, err := s.Groups.View(ctx)
	if err != nil {
		return core.Overview{}, err
	}
	records, err := s.Records()
	if err != nil {
		return core.Overview{}, err
	}
	overview := core.NewOverview(own, s.reports(ctx, own), s.Address, records)
	overview.Recovery, err = s.planned()
	return overview, err
}

// elsewhere returns the error that names the leader of the first group when
// that is another node.
func (s *Service) elsewhere(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, reportTimeout)
	defer cancel()
	_, err := s.Groups.Lead(ctx)
	var hint domain.LeaderHint
	if errors.As(err, &hint) && hint.LeaderHTTPAddr() != "" {
		return err
	}
	return nil
}

// reports asks every other member how far it is, all at once.
func (s *Service) reports(ctx context.Context, own core.Node) map[string]core.Report {
	ctx, cancel := context.WithTimeout(ctx, reportTimeout)
	defer cancel()
	var (
		mu    sync.Mutex
		asked sync.WaitGroup
	)
	reports := map[string]core.Report{}
	for id := range own.Members() {
		if id == own.ID {
			continue
		}
		asked.Go(func() {
			r := s.report(ctx, id)
			mu.Lock()
			defer mu.Unlock()
			reports[id] = r
		})
	}
	asked.Wait()
	return reports
}

func (s *Service) report(ctx context.Context, id string) core.Report {
	addr := s.Address(id)
	if addr == "" {
		return core.Report{Problem: "its HTTP address is not known"}
	}
	node, err := s.Nodes.View(ctx, addr)
	if err != nil {
		return core.Report{Problem: err.Error()}
	}
	return core.Report{Node: node}
}
