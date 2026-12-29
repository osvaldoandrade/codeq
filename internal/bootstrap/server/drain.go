package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	auditapp "github.com/osvaldoandrade/codeq/internal/application/audit"
	"github.com/osvaldoandrade/codeq/internal/readiness"
)

// The times of a node that stops. docs/cluster-operations.md tells an operator about
// them.
const (
	// balancerTime is how long a node goes on serving HTTP after it has said that it is
	// not ready. A load balancer or a Kubernetes Service sends it requests until it has
	// noticed, and that takes some seconds.
	balancerTime = 5 * time.Second
	// producerTime is what the producers on the streams get to leave, after the workers.
	producerTime = 5 * time.Second
	// emptyTime is how long a gRPC server may take to end once it has no stream, and
	// emptyLook how often awaitStreams looks whether it has one.
	emptyTime = time.Second
	emptyLook = emptyTime / 10
	// actionTime bounds the wait for the administrative actions under way.
	actionTime = 5 * time.Second
	// handoverTime bounds the handover of the shards. When it fails, the others elect a
	// leader, as they do for a node that is killed.
	handoverTime = 5 * time.Second
	// requestTime bounds the wait for the requests in flight.
	requestTime = 10 * time.Second
	// closeTime bounds the flush of buffered spans, and the wait for the streams of a
	// node that could not drain them.
	closeTime = 5 * time.Second
	// hurryTime is what the stores get to close after a second signal.
	hurryTime = 2 * time.Second
	// lastSyncTime is what the last sync of a node that ends without closing its stores
	// gets on top of the grace period. A sync takes milliseconds as a rule, but the node has
	// to end as well when its disk does not answer.
	lastSyncTime = 2 * time.Second
	// silentTime is how long that sync takes after a second signal before the log says what
	// the node waits for.
	silentTime = time.Second
	// restTime is what the steps after the workers get together.
	restTime = 15 * time.Second
)

// eventDrain marks what the log says about a node that stops.
const eventDrain = "codeq_drain"

// handoverShutdown says in the metric and in the log why the shards of a node that
// stops go to another one.
const handoverShutdown = "shutdown"

// UnfinishedStopError reports that the time was over before a node had closed its
// stores. What the node has acknowledged is on the disk, and the next start reads it,
// unless an UnsyncedStopError comes with this one.
type UnfinishedStopError struct {
	After time.Duration
}

func (e *UnfinishedStopError) Error() string {
	return fmt.Sprintf("the server has not closed its stores within %s and ends without that", e.After.Round(time.Millisecond))
}

// UnsyncedStopError reports that the last sync of a store has failed, or has not ended
// before the node did. What the node has acknowledged since the sync before can be lost.
type UnsyncedStopError struct {
	Err error
}

func (e *UnsyncedStopError) Error() string { return "the last writes can be lost: " + e.Err.Error() }

func (e *UnsyncedStopError) Unwrap() error { return e.Err }

// errSlowSync reports that the time was over before the stores were synced.
var errSlowSync = errors.New("the sync of the stores has not ended in time")

// Drain ends the service of an application that is told to stop, and returns when
// everything is closed. Before that it lets the clients go: the workers on the streams
// report what they have, another node takes over the shards, and HTTP is served until
// load balancers have noticed. All of it lasts for the grace period at most, and two
// seconds more when the disk does not answer to the last sync. ctx ends every wait but
// the one for that sync, for whoever does not want to wait any more. why says in the log
// what has stopped the server.
//
// srv is what serves the HTTP API of the application.
func (app *Application) Drain(ctx context.Context, srv *http.Server, why string) error {
	return app.drain.run(ctx, srv, why)
}

// Shutdown ends an application that cannot go on: its listener has failed, or the node
// cannot stay in its cluster. It waits for the requests in flight and for nothing else.
func (app *Application) Shutdown(ctx context.Context, srv *http.Server, why string) error {
	s := app.drain.begin(ctx, why)
	s.endClaims()
	return s.finish(srv)
}

// nodeDrain ends the service of a node.
type nodeDrain struct {
	rt    *pebbleRuntime
	ready *readiness.State
	// workers and producers are the servers of the streams, or nil.
	workers, producers *grpcServerHandle
	// trail has the administrative actions under way.
	trail *auditapp.Trail
	// close closes the streams, Raft and the stores.
	close func(ctx context.Context) error
	// balancer is balancerTime. A test has no load balancer.
	balancer time.Duration
}

// run drains the node and closes it. The order is the point of it:
//
//  1. The node says that it is not ready. Everything else goes on as before.
//  2. The streams end while the node still leads, because what a worker reports on
//     its stream is stored by a leader and not passed on. A finished task would run
//     again otherwise. The producers stay until the workers have left: a create on a
//     stream is not passed on either, so nobody else could take theirs until then.
//  3. The background work ends BEFORE THE LEADERSHIP GOES. Whatever a loop does as the
//     leader and records afterwards, the next leader would do again. The callbacks are an
//     example: no other one is sent, and those on their way have some seconds to arrive.
//     A backup that a client is loading breaks off. Like every administrative action it
//     leaves a record at its end, which only the leader can write.
//  4. Claims end, and another node takes the shards over.
//  5. HTTP goes on for a moment. The node passes on what it gets.
//  6. HTTP, Raft and the stores close.
//
// A node without others hands out no more tasks from the beginning on. Nobody could
// take over, so it stops as soon as it can.
func (d *nodeDrain) run(ctx context.Context, srv *http.Server, why string) error {
	s := d.begin(ctx, why)
	alone := !d.rt.hasOthers()
	if alone {
		s.endClaims()
	}
	s.endStreams()
	s.endBackground()
	if !alone {
		s.endClaims()
		s.awaitActions()
		s.handOver()
		s.awaitBalancers()
	}
	return s.finish(srv)
}

// begin says that the node stops, first of all to those who ask whether it is ready.
func (d *nodeDrain) begin(ctx context.Context, why string) *stopping {
	d.ready.SetDraining(true)
	d.workers.leave()
	d.producers.leave()
	d.rt.leaving.Store(true)
	context.AfterFunc(ctx, d.rt.endCallbacks)
	grace := d.rt.cfg.Shutdown.GracePeriod()
	s := &stopping{nodeDrain: d, ctx: ctx, began: time.Now(), logger: d.rt.logger.With("event", eventDrain)}
	s.until = deadlinesOf(s.began, grace)
	s.logger.Info("this node stops, a second signal ends every wait but the one for the disk", "step", "begin", "why", why, "gracePeriod", grace.String())
	return s
}

// deadlines say until when a part of the stop can last at most. Each part begins as
// soon as the one before has ended, which is long before that as a rule.
type deadlines struct {
	workers, producers, handover, requests, end time.Time
}

func deadlinesOf(began time.Time, grace time.Duration) deadlines {
	rest := min(restTime, grace/2)
	end := began.Add(grace)
	before := func(fifteenths time.Duration) time.Time { return end.Add(-rest * fifteenths / 15) }
	return deadlines{workers: before(15), producers: before(13), handover: before(9), requests: before(5), end: end}
}

// stopping is one stop of a node.
type stopping struct {
	*nodeDrain
	// ctx ends when nobody wants to wait any more.
	ctx    context.Context
	began  time.Time
	until  deadlines
	logger *slog.Logger
}

// within returns a context that ends after a time, and not later than until.
func (s *stopping) within(limit time.Duration, until time.Time) (context.Context, context.CancelFunc) {
	if by := time.Now().Add(limit); by.Before(until) {
		until = by
	}
	return context.WithDeadline(s.ctx, until)
}

// did writes to the log what a step came to and how long it took.
func (s *stopping) did(level slog.Level, step string, began time.Time, what string, about ...any) {
	s.logger.Log(context.WithoutCancel(s.ctx), level, what, append([]any{"step", step, "tookMs", time.Since(began).Milliseconds()}, about...)...)
}

// endClaims has this node hand out no more tasks. A claim that waits gets its answer now.
func (s *stopping) endClaims() {
	began := time.Now()
	s.rt.endClaims()
	s.did(slog.LevelInfo, "claims", began, "this node hands out no more tasks")
}

// endStreams has the workers on the streams report what they have, and the producers leave
// after them. A worker can take long, and until the last one has left the producers find
// no other node that takes their tasks.
func (s *stopping) endStreams() {
	began := time.Now()
	workers, _ := s.workers.streams()
	producers, _ := s.producers.streams()
	about := []any{"workers", workers, "producers", producers}
	ctx, cancel := context.WithDeadline(s.ctx, s.until.workers)
	awaitStreams(ctx, s.workers)
	cancel()
	ctx, cancel = s.within(producerTime, s.until.producers)
	awaitStreams(ctx, s.producers)
	cancel()
	switch workers, producers := unfinished(s.workers), unfinished(s.producers); {
	case workers > 0:
		s.did(slog.LevelWarn, "streams", began, "the time was over before all workers had left, and a task whose result did not come runs again; "+
			"a longer shutdown.gracePeriodSeconds gives them more time", append(about, "workersCut", workers, "producersCut", producers)...)
	case producers > 0:
		s.did(slog.LevelWarn, "streams", began, "the time was over before all producers had left; one whose client does not know the event Drain goes on until then",
			append(about, "producersCut", producers)...)
	default:
		s.did(slog.LevelInfo, "streams", began, "the streams have ended", about...)
	}
}

// awaitStreams has the clients on the streams of a server leave, and refuses new streams.
// It cuts those that are left when ctx ends. The work that one has in progress goes on
// then, and closeAll waits for it before it closes the stores.
//
// gRPC also waits for a connection that has not said a word yet, for connectTimeout, and
// for one whose client is gone. Nobody on it has anything to report, so awaitStreams
// returns when the last stream has ended emptyTime ago, and the caller ends ctx.
func awaitStreams(ctx context.Context, server *grpcServerHandle) {
	ended := make(chan struct{})
	go func() { stopGRPCServer(ctx, server); close(ended) }()
	look := time.NewTicker(emptyLook)
	defer look.Stop()
	for empty := time.Now(); time.Since(empty) < emptyTime; {
		select {
		case <-ended:
			return
		case <-ctx.Done():
			select {
			case <-ended:
			case <-time.After(cutTime):
			}
			return
		case <-look.C:
			if open, _ := server.streams(); open > 0 {
				empty = time.Now()
			}
		}
	}
}

// unfinished counts the streams that had something left to say when their time was over.
func unfinished(server *grpcServerHandle) int64 {
	open, cut := server.streams()
	return open + cut
}

// endBackground stops the loops. It leaves some of the time to the handover.
func (s *stopping) endBackground() {
	began := time.Now()
	ctx, cancel := s.within(time.Until(s.until.handover)/2, s.until.handover)
	defer cancel()
	ended := make(chan struct{})
	go func() { s.rt.stopLoops(); close(ended) }()
	select {
	case <-ended:
		s.did(slog.LevelInfo, "background", began, "the background work has ended")
	case <-ctx.Done():
		// The next leader sends a callback again that has not arrived by now.
		s.rt.endCallbacks()
		s.did(slog.LevelWarn, "background", began, "some background work goes on until the stores close")
	}
}

// awaitActions waits for the records of the administrative actions under way.
func (s *stopping) awaitActions() {
	began := time.Now()
	ctx, cancel := s.within(min(actionTime, time.Until(s.until.handover)/2), s.until.handover)
	defer cancel()
	if s.trail.Settled(ctx) != nil {
		s.did(slog.LevelWarn, "actions", began, "an administrative action goes on, and what this node has done of it is only in the log")
		return
	}
	s.did(slog.LevelInfo, "actions", began, "no administrative action is under way")
}

// handOver gives the shards of this node to another one.
func (s *stopping) handOver() {
	began := time.Now()
	ctx, cancel := s.within(handoverTime, s.until.handover)
	defer cancel()
	left := s.rt.handover().Leave(ctx, handoverShutdown)
	switch {
	case len(left.Kept) > 0:
		s.did(slog.LevelWarn, "handover", began, "no other node could take over all shards of this one, they elect a leader when it is gone",
			"moved", left.Moved, "to", left.To, "kept", left.Kept, "err", left.Why)
	case left.Why != nil:
		s.did(slog.LevelWarn, "handover", began, "this node could not find out what it leads, the shards elect a leader when it is gone", "err", left.Why)
	case left.Moved > 0:
		s.did(slog.LevelInfo, "handover", began, "another node leads the shards of this one", "moved", left.Moved, "to", left.To)
	default:
		s.did(slog.LevelInfo, "handover", began, "this node leads no shard")
	}
}

// awaitBalancers goes on serving HTTP until load balancers have noticed that this node
// is not ready, if the node can pass the requests on to another one.
func (s *stopping) awaitBalancers() {
	began := time.Now()
	if !s.rt.replaced() {
		s.did(slog.LevelInfo, "wait", began, "no other node can take the requests of this one, so it does not wait for load balancers")
		return
	}
	ctx, cancel := s.within(time.Until(s.began.Add(s.balancer)), s.until.handover)
	defer cancel()
	<-ctx.Done()
	s.did(slog.LevelInfo, "wait", began, "load balancers had the time to notice that this node is not ready")
}

// finish ends HTTP and closes the node.
func (s *stopping) finish(srv *http.Server) error {
	s.endRequests(srv)
	return s.closeAll()
}

// endRequests waits for the requests in flight. A claim that this node has passed on can
// wait on the leader for much longer than that, so it ends without a task.
func (s *stopping) endRequests(srv *http.Server) {
	began := time.Now()
	s.rt.endPassedOn()
	ctx, cancel := s.within(requestTime, s.until.requests)
	defer cancel()
	if srv.Shutdown(ctx) == nil {
		s.did(slog.LevelInfo, "http", began, "the requests in flight have ended")
		return
	}
	// The wait is over. Closing the connections that are still open cancels their
	// requests, so no handler goes on using the stores that close next.
	_ = srv.Close()
	s.did(slog.LevelWarn, "http", began, "some requests in flight were cut off")
}

// closeAll closes the streams, Raft and the stores. A loop or a request that does not
// end holds them open, and a store waits for its compaction. When that takes too long,
// the process ends without it.
func (s *stopping) closeAll() error {
	began := time.Now()
	var failed error // of the close, to be read when closed has ended
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		ctx, cancel := s.within(closeTime, s.until.end)
		defer cancel()
		failed = s.close(ctx)
	}()
	over := time.NewTimer(time.Until(s.until.end))
	defer over.Stop()
	hurried := make(chan struct{})
	defer context.AfterFunc(s.ctx, func() { time.AfterFunc(hurryTime, func() { close(hurried) }) })()
	var unsynced error
	select {
	case <-closed:
	case <-over.C:
		unsynced = s.lastSync()
	case <-hurried:
		unsynced = s.lastSync()
	}
	took := time.Since(s.began)
	select {
	case <-closed:
		s.did(slog.LevelInfo, "close", began, "Raft and the stores are closed")
		s.logger.Info("this node has stopped", "step", "end", "tookMs", took.Milliseconds())
		return failed
	default:
		return errors.Join(&UnfinishedStopError{After: took}, unsynced)
	}
}

// lastSync syncs the stores of a node that ends without closing them. What it has
// acknowledged may be nowhere but in the memory of the process. So this is the one wait
// that a second signal does not end: a disk that is behind gets the rest of the grace
// period. Whoever has sent that signal expects the end by now, and learns what is missing.
func (s *stopping) lastSync() error {
	began := time.Now()
	synced := make(chan error, 1)
	go func() { synced <- s.rt.syncStores() }()
	until := s.until.end.Add(lastSyncTime)
	over := time.NewTimer(time.Until(until))
	defer over.Stop()
	var silent <-chan time.Time
	if s.ctx.Err() != nil {
		silent = time.After(silentTime)
	}
	for {
		select {
		case err := <-synced:
			return err
		case <-silent:
			s.did(slog.LevelWarn, "sync", began, "this node waits for its disk, which does not have all yet that the node has acknowledged; "+
				"another signal ends the process at once and can lose the last writes", "until", until)
		case <-over.C:
			return &UnsyncedStopError{Err: errSlowSync}
		}
	}
}

// hasOthers reports whether another node votes in a shard group of this one.
func (rt *pebbleRuntime) hasOthers() bool {
	if !rt.cfg.Raft.Enabled {
		return false
	}
	for _, group := range rt.raftNodes {
		members, err := group.Configuration()
		if err != nil {
			return true // it may have some
		}
		for _, m := range members {
			if m.Voter && m.ID != rt.cfg.Raft.SelfID {
				return true
			}
		}
	}
	return false
}

// replaced reports whether another node leads every shard, so that this one can pass
// on what it gets. One that is no member passes nothing on.
func (rt *pebbleRuntime) replaced() bool {
	if !rt.cfg.Raft.Enabled || rt.checkServing() != nil {
		return false
	}
	groups := shardGroups{rt: rt}
	for group := range groups.Count() {
		if leader := groups.Leader(group); leader == "" || leader == groups.Self() {
			return false
		}
	}
	return true
}
