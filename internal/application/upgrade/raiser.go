// Package upgrade raises the cluster version once every member of the
// cluster runs a build that supports the next one (ADR 0024).
package upgrade

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/osvaldoandrade/codeq/internal/core/clusterversion"
)

const (
	// defaultLook is how often the raiser looks whether it has work: whether
	// this node leads and the version can still rise. It costs two reads of
	// memory.
	defaultLook = 500 * time.Millisecond
	// defaultRetry separates two rounds of asking the members.
	defaultRetry = 5 * time.Second
	// reportTimeout bounds the answer of one member.
	reportTimeout = 2 * time.Second
	// raiseTimeout bounds one raise. A leader that has just won an election
	// may still be applying its log; the next round goes on where it is then.
	raiseTimeout = 10 * time.Second
	// repeatAfter is when the log repeats what the cluster is waiting for.
	repeatAfter = 10 * time.Minute
)

// Cluster is what the raiser needs to know about the cluster around it.
type Cluster interface {
	// IsLeader reports whether this node leads the group that holds the
	// cluster record. Only that leader raises the version.
	IsLeader() bool
	// Peers returns the ID of every other member, voter or not.
	Peers() ([]string, error)
}

// Reporter asks one member what its build supports.
type Reporter interface {
	Report(ctx context.Context, member string) (clusterversion.Report, error)
}

// Store keeps the cluster record.
type Store interface {
	// Raise brings the replicated record to version to. A cluster that has
	// no record gets one under newID. The node that has just won an election
	// reads the record only once it holds what its predecessor wrote.
	Raise(ctx context.Context, to clusterversion.Version, newID string) error
}

// Options tunes the raiser. Zero values select the defaults.
type Options struct {
	// Look is how often the raiser checks whether it has work.
	Look time.Duration
	// Retry separates two rounds of asking the members while one of them
	// holds the version back.
	Retry time.Duration
	Now   func() time.Time
	NewID func() string
	// Turn, if any, is held during a round. While something else has it the
	// version stays: a member that is being added was accepted for the version
	// the cluster is at.
	Turn   Turn
	Logger *slog.Logger
}

// Turn is what only one thing on this node can have at a time.
type Turn interface {
	Try() bool
	End()
}

// Raiser raises the cluster version from the node that leads.
type Raiser struct {
	self    func() clusterversion.Report
	cluster Cluster
	members Reporter
	store   Store
	opts    Options

	// The rest belongs to the goroutine of Run.

	// nextRound is when the members are asked again.
	nextRound time.Time
	// waitingFor is what the log last said the cluster is waiting for.
	waitingFor string
	loggedAt   time.Time
}

// NewRaiser builds a raiser. self is what this node reports about itself.
func NewRaiser(self func() clusterversion.Report, cluster Cluster, members Reporter, store Store, opts Options) *Raiser {
	if opts.Look <= 0 {
		opts.Look = defaultLook
	}
	if opts.Retry <= 0 {
		opts.Retry = defaultRetry
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.NewID == nil {
		opts.NewID = uuid.NewString
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	return &Raiser{self: self, cluster: cluster, members: members, store: store, opts: opts}
}

// Run raises the version whenever it can, until ctx ends.
func (r *Raiser) Run(ctx context.Context) {
	ticker := time.NewTicker(r.opts.Look)
	defer ticker.Stop()
	for {
		r.look(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// look starts a round when this node leads, its build and its pin allow a
// higher version, and the last round is long enough ago.
func (r *Raiser) look(ctx context.Context) {
	self := r.self()
	if self.Current >= self.Accepts() || !r.cluster.IsLeader() {
		// A node that takes over the leadership asks at once.
		r.nextRound, r.waitingFor = time.Time{}, ""
		return
	}
	now := r.opts.Now()
	if now.Before(r.nextRound) {
		return
	}
	if r.opts.Turn != nil {
		if !r.opts.Turn.Try() {
			return
		}
		defer r.opts.Turn.End()
	}
	r.nextRound = now.Add(r.opts.Retry)
	target, clusterID, holding := r.agree(ctx, self)
	if len(holding) > 0 {
		r.noteWaiting(now, self, holding)
		return
	}
	if err := r.raise(ctx, target, clusterID); err != nil && ctx.Err() == nil && r.cluster.IsLeader() {
		r.opts.Logger.Warn("the cluster version could not be raised; trying again",
			"clusterVersion", self.Current, "to", target, "err", err)
	}
}

// agree asks every other member what it accepts. It returns the highest
// version that all members accept, this node included, and the ID of the
// cluster if any of them knows one. Or it returns why the cluster has to stay
// where it is: one reason for each member that did not answer, does not
// accept a higher version, or belongs to another cluster.
//
// A member can know an ID that this node does not: the cluster lost the end
// of its log in a power failure, or that member ran without Raft before. The
// ID is kept, because that member would take any other for a strange cluster.
func (r *Raiser) agree(ctx context.Context, self clusterversion.Report) (target clusterversion.Version, clusterID string, holding []string) {
	peers, err := r.cluster.Peers()
	if err != nil {
		return self.Current, "", []string{err.Error()}
	}
	reports := make([]clusterversion.Report, len(peers))
	reasons := make([]string, len(peers))
	var asked sync.WaitGroup
	for i, peer := range peers {
		asked.Go(func() { reports[i], reasons[i] = r.ask(ctx, self, peer) })
	}
	asked.Wait()
	target, clusterID = self.Accepts(), self.ClusterID
	for i, report := range reports {
		if clusterID == "" {
			clusterID = report.ClusterID
		}
		switch {
		case report.ClusterID != "" && report.ClusterID != clusterID:
			holding = append(holding, peers[i]+" belongs to another cluster, "+report.ClusterID)
		case reasons[i] != "":
			holding = append(holding, reasons[i])
		default:
			target = min(target, report.Accepts())
		}
	}
	slices.Sort(holding)
	return target, clusterID, holding
}

// ask returns the report of one member, and the reason when it holds the
// cluster at its current version.
//
// One that holds nothing of the cluster keeps it at version 0. Above 0 every member has
// held something, so whoever is empty then has lost it (membership.FirstStart). If the
// version rose while a node of a new cluster has not found that out yet, the node would
// take itself for one that has lost its data. The raiser of v0.7.0 does not know the
// field, which matters only for a new cluster in which the two releases run together.
//
// Further up its build and its pin count, like those of any other member. It takes part
// again once it has been replaced, which needs version 3, and no older release starts on
// the directory of a node that waits for that (datadir.Joining).
func (r *Raiser) ask(ctx context.Context, self clusterversion.Report, member string) (clusterversion.Report, string) {
	ctx, cancel := context.WithTimeout(ctx, reportTimeout)
	defer cancel()
	report, err := r.members.Report(ctx, member)
	switch {
	case err != nil:
		return clusterversion.Report{}, member + " did not report its build: " + err.Error()
	case report.Max <= self.Current:
		return report, fmt.Sprintf("%s runs a build that supports cluster version %d at most", member, report.Max)
	case report.Accepts() <= self.Current:
		return report, fmt.Sprintf("%s sets raft.maxClusterVersion to %d", member, *report.Pin)
	case self.Current == 0 && report.Empty != nil && *report.Empty:
		return report, member + " holds nothing of the cluster yet"
	}
	return report, ""
}

// raise writes the new version, under a new ID when the cluster has none.
func (r *Raiser) raise(ctx context.Context, target clusterversion.Version, clusterID string) error {
	ctx, cancel := context.WithTimeout(ctx, raiseTimeout)
	defer cancel()
	if clusterID == "" {
		clusterID = r.opts.NewID()
	}
	return r.store.Raise(ctx, target, clusterID)
}

// noteWaiting logs what holds the version back: when it changes, and now and
// then while it does not.
func (r *Raiser) noteWaiting(now time.Time, self clusterversion.Report, holding []string) {
	reason := strings.Join(holding, "; ")
	if reason == r.waitingFor && now.Sub(r.loggedAt) < repeatAfter {
		return
	}
	r.waitingFor, r.loggedAt = reason, now
	r.opts.Logger.Info("the cluster version cannot rise yet",
		"clusterVersion", self.Current, "supported", self.Accepts(), "waitingFor", reason)
}
