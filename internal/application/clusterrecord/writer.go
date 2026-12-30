// Package clusterrecord writes the record of a cluster, which gives it its
// ID, once every member holds something of the cluster.
package clusterrecord

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/osvaldoandrade/codeq/internal/core/clusterid"
)

const (
	// defaultLook is how often the writer looks whether it has work: whether
	// this node leads and the cluster has no record. It costs two reads of
	// memory.
	defaultLook = 500 * time.Millisecond
	// defaultRetry separates two rounds of asking the members.
	defaultRetry = 5 * time.Second
	// reportTimeout bounds the answer of one member.
	reportTimeout = 2 * time.Second
	// writeTimeout bounds one write. A leader that has just won an election
	// may still be applying its log; the next round goes on where it is then.
	writeTimeout = 10 * time.Second
	// repeatAfter is when the log repeats what the cluster is waiting for.
	repeatAfter = 10 * time.Minute
)

// Cluster is what the writer needs to know about the cluster around it.
type Cluster interface {
	// IsLeader reports whether this node leads the group that holds the
	// cluster record. Only that leader writes it.
	IsLeader() bool
	// Peers returns the ID of every other member, voter or not.
	Peers() ([]string, error)
}

// Reporter asks one member what it says about itself.
type Reporter interface {
	Report(ctx context.Context, member string) (clusterid.Report, error)
}

// Store keeps the cluster record.
type Store interface {
	// Write replicates the record. A cluster that has none gets one under
	// newID. The node that has just won an election reads the record only once
	// it holds what its predecessor wrote.
	Write(ctx context.Context, newID string) error
}

// Options tunes the writer. Zero values select the defaults.
type Options struct {
	// Look is how often the writer checks whether it has work.
	Look time.Duration
	// Retry separates two rounds of asking the members while one of them
	// holds the record back.
	Retry time.Duration
	Now   func() time.Time
	NewID func() string
	// Turn, if any, is held during a round. While something else has it the
	// record waits: a member that is being added was accepted by the cluster
	// as it is.
	Turn   Turn
	Logger *slog.Logger
}

// Turn is what only one thing on this node can have at a time.
type Turn interface {
	Try() bool
	End()
}

// Writer writes the cluster record from the node that leads.
type Writer struct {
	self    func() clusterid.Report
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

// NewWriter builds a writer. self is what this node reports about itself.
func NewWriter(self func() clusterid.Report, cluster Cluster, members Reporter, store Store, opts Options) *Writer {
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
	return &Writer{self: self, cluster: cluster, members: members, store: store, opts: opts}
}

// Run writes the record whenever it can, until ctx ends.
func (w *Writer) Run(ctx context.Context) {
	ticker := time.NewTicker(w.opts.Look)
	defer ticker.Stop()
	for {
		w.look(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// look starts a round when this node leads, holds no record of its cluster,
// and the last round is long enough ago.
func (w *Writer) look(ctx context.Context) {
	self := w.self()
	if self.Formed || !w.cluster.IsLeader() {
		// A node that takes over the leadership asks at once.
		w.nextRound, w.waitingFor = time.Time{}, ""
		return
	}
	now := w.opts.Now()
	if now.Before(w.nextRound) {
		return
	}
	if w.opts.Turn != nil {
		if !w.opts.Turn.Try() {
			return
		}
		defer w.opts.Turn.End()
	}
	w.nextRound = now.Add(w.opts.Retry)
	clusterID, holding := w.agree(ctx, self)
	if len(holding) > 0 {
		w.noteWaiting(now, holding)
		return
	}
	if err := w.write(ctx, clusterID); err != nil && ctx.Err() == nil && w.cluster.IsLeader() {
		w.opts.Logger.Warn("the cluster record could not be written; trying again", "err", err)
	}
}

// agree asks every other member who it is. It returns the ID of the cluster
// if any of them knows one. Or it returns why the cluster has to wait for its
// record: one reason for each member that did not answer, holds nothing of the
// cluster, or belongs to another one.
//
// A member can know an ID that this node does not: the cluster lost the end
// of its log in a power failure, or that member ran without Raft before. The
// ID is kept, because that member would take any other for a strange cluster.
func (w *Writer) agree(ctx context.Context, self clusterid.Report) (clusterID string, holding []string) {
	peers, err := w.cluster.Peers()
	if err != nil {
		return "", []string{err.Error()}
	}
	reports := make([]clusterid.Report, len(peers))
	reasons := make([]string, len(peers))
	var asked sync.WaitGroup
	for i, peer := range peers {
		asked.Go(func() { reports[i], reasons[i] = w.ask(ctx, peer) })
	}
	asked.Wait()
	clusterID = self.ClusterID
	for i, report := range reports {
		if clusterID == "" {
			clusterID = report.ClusterID
		}
		switch {
		case report.ClusterID != "" && report.ClusterID != clusterID:
			holding = append(holding, peers[i]+" belongs to another cluster, "+report.ClusterID)
		case reasons[i] != "":
			holding = append(holding, reasons[i])
		}
	}
	slices.Sort(holding)
	return clusterID, holding
}

// ask returns the report of one member, and the reason when the record has to
// wait for it.
//
// One that holds nothing of the cluster keeps it without a record. With a
// record every member has held something, so whoever is empty then has lost it
// (membership.FirstStart). If the record came while a node of a new cluster has
// not found that out yet, the node would take itself for one that has lost its
// data.
func (w *Writer) ask(ctx context.Context, member string) (clusterid.Report, string) {
	ctx, cancel := context.WithTimeout(ctx, reportTimeout)
	defer cancel()
	report, err := w.members.Report(ctx, member)
	switch {
	case err != nil:
		return clusterid.Report{}, member + " did not say who it is: " + err.Error()
	case report.Empty != nil && *report.Empty:
		return report, member + " holds nothing of the cluster yet"
	}
	return report, ""
}

// write writes the record, under a new ID when the cluster has none.
func (w *Writer) write(ctx context.Context, clusterID string) error {
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	if clusterID == "" {
		clusterID = w.opts.NewID()
	}
	return w.store.Write(ctx, clusterID)
}

// noteWaiting logs what holds the record back: when it changes, and now and
// then while it does not.
func (w *Writer) noteWaiting(now time.Time, holding []string) {
	reason := strings.Join(holding, "; ")
	if reason == w.waitingFor && now.Sub(w.loggedAt) < repeatAfter {
		return
	}
	w.waitingFor, w.loggedAt = reason, now
	w.opts.Logger.Info("the cluster cannot get its record yet", "waitingFor", reason)
}
