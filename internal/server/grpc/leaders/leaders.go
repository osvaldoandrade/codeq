// Package leaders tells the gRPC streams of a node whether the node has anything to
// serve and, when it has not, where to go.
//
// Only the leader of a shard hands out its tasks and takes new ones. Over HTTP the
// other nodes of a Raft cluster send a request on to it. A stream stays on the node
// where its client has opened it, so the client has to go there itself.
package leaders

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/osvaldoandrade/codeq/internal/peerversion"
)

const (
	// interval is how often a watch looks at the Raft groups.
	interval = 100 * time.Millisecond
	// patience is how long the streams of a node that has lost its last shard stay
	// open while no other leader is known. An election is over in less, as a rule.
	// The streams then go on, or their clients are told where to go.
	patience = 5 * time.Second
	// askTimeout bounds the question to the leader. A client waits for its answer.
	askTimeout = time.Second
	// keepAnswer and keepFailure are how long the answer to it counts. All streams
	// of a node end together, and one question is enough for them.
	keepAnswer  = 10 * time.Second
	keepFailure = time.Second
)

// Group is a Raft group of the node, one for each shard. *raft.DB is one.
type Group interface {
	// IsLeader reports whether this node leads the group.
	IsLeader() bool
	// LeaderInfo returns who leads the group, and nothing while nobody is known to.
	LeaderInfo() (id, addr string)
}

// Watch observes which shards a node leads, for all streams of the process.
type Watch struct {
	groups []Group
	ask    func(ctx context.Context, node string) (peerversion.Streams, error)
	logger *slog.Logger

	mu sync.Mutex
	// serving is true from when the node leads a shard until its streams have to
	// end. over is done then, and end does that.
	serving bool
	over    context.Context
	end     context.CancelFunc
	// lostAt is when the node was first seen without a shard. It is zero while the
	// node leads one.
	lostAt time.Time

	// asking has room for one question to the leader. Whoever else needs to know
	// waits for its answer, which is known then.
	asking chan struct{}
	known  answer
}

// answer is what a leader has said about where it takes streams.
type answer struct {
	leader  string
	streams peerversion.Streams
	failed  bool
	until   time.Time
}

// NewWatch returns the watch of a node with these groups. ask returns the addresses at
// which another node takes streams.
func NewWatch(groups []Group, ask func(ctx context.Context, node string) (peerversion.Streams, error), logger *slog.Logger) *Watch {
	return &Watch{groups: groups, ask: ask, logger: logger, asking: make(chan struct{}, 1)}
}

// Run looks at the groups until ctx ends.
func (w *Watch) Run(ctx context.Context) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.look()
		}
	}
}

// look ends the streams of a node that has lost its last shard: as soon as another
// leader is known, or when nobody has become one for too long.
func (w *Watch) look() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.leads() {
		w.lead()
		return
	}
	if !w.serving {
		return
	}
	if w.lostAt.IsZero() {
		w.lostAt = time.Now()
	}
	leader := w.leader()
	// The node can have won an election between the two looks above. The groups
	// name it as their leader then, and it is no other node to send the clients to.
	if w.leads() {
		w.lead()
		return
	}
	if leader == "" && time.Since(w.lostAt) < patience {
		return
	}
	w.serving = false
	w.end()
	w.logger.Info("this node leads no shard any more; its streams end and their clients go to the leader",
		"event", "codeq_streams_not_leader", "leader", leader)
}

// lead notes that the node leads a shard.
func (w *Watch) lead() {
	w.lostAt = time.Time{}
	if !w.serving {
		w.serving = true
		w.over, w.end = context.WithCancel(context.Background())
	}
}

func (w *Watch) leads() bool { return slices.ContainsFunc(w.groups, Group.IsLeader) }

// leader returns the ID of the leader of the first shard that has one, or "".
func (w *Watch) leader() string {
	for _, group := range w.groups {
		if id, _ := group.LeaderInfo(); id != "" {
			return id
		}
	}
	return ""
}

// streams returns the addresses at which the leader takes streams. They are empty when
// nobody leads, when the leader cannot be asked or does not say, and when ctx has ended
// before it was asked.
func (w *Watch) streams(ctx context.Context) peerversion.Streams {
	select {
	case w.asking <- struct{}{}:
		defer func() { <-w.asking }()
	case <-ctx.Done():
		return peerversion.Streams{}
	}
	leader := w.leader()
	if leader == "" {
		return peerversion.Streams{}
	}
	last := w.known
	if last.leader == leader && time.Now().Before(last.until) {
		return last.streams
	}
	// The answer is for the others too, so it does not end with the stream that
	// asks.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), askTimeout)
	defer cancel()
	streams, err := w.ask(ctx, leader)
	w.known = answer{leader: leader, streams: streams, failed: err != nil, until: time.Now().Add(keepAnswer)}
	if err != nil {
		w.known.until = time.Now().Add(keepFailure)
		if last.leader != leader || !last.failed {
			w.logger.Warn("the leader does not say where it takes streams; clients are sent away without its address",
				"event", "codeq_streams_leader_address", "leader", leader, "err", err)
		}
	}
	return streams
}

// Guide is what the server of one kind of stream asks. A nil Guide is that of a node
// without Raft, which serves every stream.
type Guide struct {
	watch *Watch
	pick  func(peerversion.Streams) string
}

// Workers returns the guide for the streams of workers. A nil Watch has a nil one.
func (w *Watch) Workers() *Guide {
	return w.guide(func(s peerversion.Streams) string { return s.Worker })
}

// Producers returns the guide for the streams of producers. A nil Watch has a nil one.
func (w *Watch) Producers() *Guide {
	return w.guide(func(s peerversion.Streams) string { return s.Producer })
}

func (w *Watch) guide(pick func(peerversion.Streams) string) *Guide {
	if w == nil {
		return nil
	}
	return &Guide{watch: w, pick: pick}
}

// Serves reports whether the node leads a shard now, so that a stream has something to
// do here. over is done when the stream has to end because the node has lost its last
// one.
func (g *Guide) Serves() (over context.Context, ok bool) {
	if g == nil {
		return context.Background(), true
	}
	g.watch.mu.Lock()
	defer g.watch.mu.Unlock()
	if !g.watch.leads() {
		return nil, false
	}
	g.watch.lead()
	return g.watch.over, true
}

// Leads reports whether the node leads a shard now, for a question that opens no stream.
func (g *Guide) Leads() bool { return g == nil || g.watch.leads() }

// Leader returns the address, host:port, at which the leader takes these streams, or ""
// when this node does not know it. It can take a second to ask.
func (g *Guide) Leader(ctx context.Context) string {
	if g == nil {
		return ""
	}
	return g.pick(g.watch.streams(ctx))
}

// Successor is Leader for a stream that has to end although the node may still lead.
// There is no other address then: it returns "".
func (g *Guide) Successor(ctx context.Context) string {
	if g == nil || g.watch.leads() {
		return ""
	}
	return g.Leader(ctx)
}
