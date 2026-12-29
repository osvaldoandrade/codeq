package workerclient

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"

	"github.com/osvaldoandrade/codeq/pkg/internal/remote"
)

// timing are the times that are not settings.
type timing struct {
	// grace is how long a handler has to return after its context has ended because
	// the run stops.
	grace time.Duration
	// goodbye is how long the run then waits for the last answers of the server.
	goodbye time.Duration
	// patience is how long a task is settled again, at least, when the server
	// answers that it has failed.
	patience time.Duration
	// quiet is outage.quiet.
	quiet time.Duration
	// silence is how long the server may take to accept a stream, and to answer a
	// message on it that is not a Ready.
	silence time.Duration
	// farewell is how long a stream stays that was closed because the run stops. The
	// server needs it to say which tasks it has handed out.
	farewell time.Duration
}

var usual = timing{
	grace: time.Second, goodbye: 3 * time.Second, patience: 30 * time.Second, quiet: remote.LongestPause,
	silence: 15 * time.Second, farewell: 3 * time.Second,
}

// soon is a time in which only a server answers that does not wait for a task.
const soon = time.Second

// run is one call of Client.Run.
type run struct {
	cfg       Config
	timing    timing
	handler   Handler
	tracer    trace.Tracer
	log       *slog.Logger
	transport transport
	outage    outage
	held      holdings

	// life is that of the client. When it ends the handlers get no time to finish.
	life context.Context
	// stopping ends when the run is to take no more tasks. Its cause is why.
	stopping context.Context
	stop     context.CancelCauseFunc
	// handling ends when the handlers have had their time. Their contexts come from
	// it.
	handling  context.Context
	interrupt context.CancelCauseFunc
	// abandoned is closed when the run does not wait for its handlers any longer.
	abandoned chan struct{}
	// wire is the context of every request but the claims. It ends last.
	wire   context.Context
	hangUp context.CancelFunc

	// lacking has the scope codeq:heartbeat logged once.
	lacking sync.Once
}

// ended is why a run stops although the context of Run goes on.
type ended struct {
	run *run // so that the end of another one is not taken for it
	error
}

func (e ended) Unwrap() error { return e.error }

func newRun(ctx context.Context, c *Client, h Handler) *run {
	r := &run{
		cfg:       c.cfg,
		timing:    c.timing,
		handler:   h,
		log:       c.remote.Logger,
		outage:    outage{log: c.remote.Logger, quiet: c.timing.quiet},
		life:      c.life,
		abandoned: make(chan struct{}),
	}
	provider := c.cfg.TracerProvider
	if provider == nil {
		provider = otel.GetTracerProvider()
	}
	r.tracer = provider.Tracer(tracerName)
	r.stopping, r.stop = context.WithCancelCause(ctx)
	// What a handler finds in its context comes from that of Run, and so does the
	// trace of the requests. The end of the context does not reach them.
	values := context.WithoutCancel(ctx)
	r.handling, r.interrupt = context.WithCancelCause(values)
	r.wire, r.hangUp = context.WithCancel(values)
	r.transport = c.open(r)
	return r
}

// work runs the handlers until the run is stopped, and returns once nothing of it
// goes on but handlers that do not return. The error is nil when it was the context
// of Run that has ended.
func (r *run) work() error {
	unhook := context.AfterFunc(r.life, func() { r.stop(ended{r, remote.ErrClosed}) })
	defer unhook()

	var places sync.WaitGroup
	for range r.cfg.Concurrency {
		places.Go(r.place)
	}
	done := make(chan struct{})
	go func() {
		places.Wait()
		<-r.held.none() // some may be on their way back
		close(done)
	}()

	<-r.stopping.Done()
	why := context.Cause(r.stopping)
	await(done, r.life.Done(), r.cfg.DrainTimeout)
	r.interrupt(why)
	await(done, nil, r.timing.grace)
	close(r.abandoned)
	await(done, nil, r.timing.goodbye)
	r.hangUp()
	<-done // nothing holds up a place now
	r.held.close()
	r.transport.close()
	r.outage.close()

	var early ended
	if errors.As(why, &early) && early.run == r {
		return early.error
	}
	return nil
}

// await returns when done or cut is closed, and after d at the latest.
func await(done, cut <-chan struct{}, d time.Duration) {
	timer := time.NewTimer(max(d, 0))
	defer timer.Stop()
	select {
	case <-done:
	case <-cut:
	case <-timer.C:
	}
}

// place is the room for one handler at a time. It claims tasks and runs the handler
// for one after the other.
//
// The server is told what became of them while the place claims the next ones, which
// saves the time of a request. No handler begins before the answers are there: if the
// server took no results, the worker would otherwise collect more and more of them.
func (r *run) place() {
	var settling sync.WaitGroup
	for {
		tasks := r.claim()
		settling.Wait()
		if len(tasks) == 0 {
			return
		}
		for _, h := range tasks {
			if e := r.handle(h); e != nil {
				settling.Go(func() { r.conclude(e) })
			}
		}
	}
}

// claim returns the next tasks of a place, and none when the run stops.
func (r *run) claim() []*holding {
	var pause remote.Backoff
	failed := 0 // tries in a row
	for r.stopping.Err() == nil {
		began := time.Now()
		got, err := r.transport.claim(r.stopping)
		waited := time.Since(began)
		if waited > remote.LongestPause {
			failed = 0 // it has worked for a while
			pause.Reset()
		}
		switch {
		case len(got) > 0:
			r.outage.worked()
			return got
		case r.stopping.Err() != nil:
			return nil
		case err == nil:
			failed = 0
			r.outage.worked()
			if waited > soon {
				continue
			}
			// A server that has no task says so when the time of the request is over.
			// One that answers at once could be asked without an end.
		default:
			failed++
			r.claimFailed(err, failed)
		}
		_, atLeast := remote.Judge(err)
		pause.Wait(r.stopping, atLeast)
	}
	return nil
}

// claimFailed notes that a claim has failed, for a place for which this has happened
// that often in a row. When the next one would get the same answer, the run stops.
func (r *run) claimFailed(err error, inARow int) {
	if refusedForGood(err) && !isSourceError(err) {
		r.stop(ended{r, fmt.Errorf("the server refused the claim: %w", err)})
		return
	}
	// One connection that breaks is no outage: the next try may go through at once.
	if verdict, _ := remote.Judge(err); verdict == remote.Later || inARow > 1 {
		r.outage.failed(err)
	}
}

// isSourceError reports whether err is that of the token source of the client. It
// can have wrapped anything, and passes like every failure of a server.
func isSourceError(err error) bool {
	var failed *remote.SourceError
	return errors.As(err, &failed)
}

// ending is what there is to say about a task that needs no handler any more.
type ending struct {
	of *holding
	// tell is what the server is told. It is told nothing when silent.
	tell   outcome
	silent bool
	// why says why the task does not end as its handler has said.
	why error
	// returned says that a handler has returned.
	returned bool
}

const (
	notBegun = "the worker stopped before a handler took the task"
	notDone  = "the worker stopped before the handler was done"
	noPlace  = "the worker had no place for the task any more"
)

// take makes the tasks that the server has handed out those of the worker.
func (r *run) take(got []delivery) []*holding { return r.held.take(r, got) }

// giveBack returns tasks to the server that no place waits for.
func (r *run) giveBack(got []*holding) {
	for _, h := range got {
		go r.held.do(func() { r.conclude(&ending{of: h, tell: outcome{kind: resultDeferred, reason: noPlace}}) })
	}
}

// handle runs the handler for a task, unless there is no need for it any more. It
// returns nothing when there is nothing to say either.
func (r *run) handle(h *holding) *ending {
	switch {
	case h.isLost() != nil:
		r.log.Warn("workerclient: the lease of a task was lost before its handler began", h.attrs(h.isLost())...)
		h.release()
		return nil
	case r.stopping.Err() != nil:
		return &ending{of: h, tell: outcome{kind: resultDeferred, reason: notBegun}}
	case h.isCancelled():
		return &ending{of: h, tell: outcome{kind: resultCancelled}}
	}
	// The handler has a goroutine of its own, so that one that does not return
	// holds up nothing but itself.
	e, done := &ending{of: h, returned: true}, make(chan struct{})
	go func() {
		defer close(done)
		r.invoke(e)
	}()
	select {
	case <-done:
	case <-r.abandoned:
	}
	h.end(nil)
	select {
	case <-done:
		return r.checked(e)
	default:
		return &ending{
			of: h, tell: outcome{kind: resultDeferred, reason: notDone},
			why: fmt.Errorf("its handler has not returned: %w", context.Cause(r.handling)),
		}
	}
}

// checked returns the ending of a task whose handler has returned: another one than
// the handler wants, if the task is no longer the worker's or the handler had no time
// to finish.
func (r *run) checked(e *ending) *ending {
	if err := e.of.isLost(); err != nil {
		return &ending{of: e.of, silent: true, why: err, returned: true}
	}
	finished := e.tell.kind == resultCompleted || e.tell.kind == resultCancelled && e.of.isCancelled()
	if r.handling.Err() == nil || finished {
		return e
	}
	return &ending{
		of: e.of, tell: outcome{kind: resultDeferred, reason: notDone}, returned: true,
		why: fmt.Errorf("%s: %w", notDone, context.Cause(r.handling)),
	}
}

// conclude tells the server how a task has ended, and then the owner of the client
// what became of that.
func (r *run) conclude(e *ending) {
	err := e.why
	if !e.silent {
		// What the server says about the ending comes after why there is another one.
		if failed := r.settle(e.of, e.tell); failed != nil {
			err = cmp.Or(err, failed)
		}
	}
	e.of.release()
	if err != nil {
		r.log.Warn("workerclient: a task did not end as its handler said", e.of.attrs(err)...)
	}
	if e.returned && r.cfg.OnSettled != nil {
		r.cfg.OnSettled(e.of.task, exported(err))
	}
}
