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

	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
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
type place struct {
	run *run
	// hand runs the handlers. There is none before the first task, and after a handler
	// that has not returned in time.
	hand *hand
	// gathers is the transport, if the endings of several tasks travel together on it.
	gathers gatherer
	// ended are the endings of the claim at hand that wait for those after them, and
	// told is what the server has heard of them once the claim is done.
	ended []*ending
	told  gathered
	// lull ends when the endings that wait have done so for long enough. It runs while
	// waits is true.
	lull  *time.Timer
	waits bool
	// settling counts the endings that have gone ahead of their claim, or by themselves.
	settling sync.WaitGroup
}

// lull is how long an ending waits for those of the tasks that were claimed with it, so
// that the server gets them in one message and stores them in one go. Handlers that take
// longer than that do not make each other wait.
const lull = time.Millisecond

func (r *run) place() {
	p := &place{run: r}
	p.gathers, _ = r.transport.(gatherer)
	defer p.leave()
	concluded := p.concluded
	for {
		tasks := r.claim(p.gathers, concluded)
		if len(tasks) == 0 {
			return
		}
		// Their endings are one piece of memory, as they are told together.
		endings := make([]ending, len(tasks))
		for i, h := range tasks {
			p.handle(h, &endings[i], i < len(tasks)-1)
		}
		p.tell()
	}
}

// handle runs the handler for a task and takes note of how it has ended, in room. more
// says that the claim has brought other tasks, which come after this one.
func (p *place) handle(h *holding, room *ending, more bool) {
	e, slow := p.work(h, room, more)
	switch {
	case e == nil:
	case p.gathers == nil:
		p.settling.Go(func() { p.run.conclude(e) })
	default:
		p.ended = append(p.ended, e)
		if slow && more {
			p.ahead() // the next handler may take as long
		}
	}
}

// tell lets the server know how the tasks of a claim have ended, those that it does not
// know of yet. The answers are for concluded.
func (p *place) tell() {
	if p.waits {
		p.lull.Stop()
		p.waits = false
	}
	if len(p.ended) > 0 {
		p.gathers.tell(&p.told, p.ended)
	}
}

// concluded returns when the server has answered everything about the tasks of the place,
// and their owner knows of it. The place calls it once its next claim is under way.
func (p *place) concluded() {
	if len(p.ended) > 0 {
		p.run.concludeAll(p.gathers, &p.told, p.ended, &p.settling)
		clear(p.ended)
		p.ended = p.ended[:0]
	}
	p.settling.Wait()
}

// ahead tells the server of the endings that wait, and does not wait for the rest of
// their claim.
func (p *place) ahead() {
	if len(p.ended) == 0 {
		return
	}
	ended, told := p.ended, &gathered{}
	p.ended = nil
	p.gathers.tell(told, ended)
	p.settling.Go(func() { p.run.concludeAll(p.gathers, told, ended, &p.settling) })
}

// leave is called when the place is not needed any more.
func (p *place) leave() {
	if p.hand != nil {
		close(p.hand.tasks)
	}
	if p.lull != nil {
		p.lull.Stop()
	}
}

// hand runs the handlers of a place, one at a time. It has a goroutine of its own, so
// that a handler that does not return holds up nothing but itself.
type hand struct {
	// tasks are those to run the handler for. The hand ends when it is closed.
	tasks chan *ending
	// done gets a value for each handler that has returned, and is closed when the
	// goroutine of the hand has ended: a handler can end it.
	done chan struct{}
}

func (r *run) newHand() *hand {
	hd := &hand{tasks: make(chan *ending), done: make(chan struct{}, 1)}
	go func() {
		defer close(hd.done)
		for e := range hd.tasks {
			r.invoke(e)
			hd.done <- struct{}{}
		}
	}()
	return hd
}

// invoke has the hand run the handler, and waits until that has returned or the run does
// not wait for its handlers any longer. slow says that the handler took longer than the
// lull.
func (p *place) invoke(e *ending, more bool) (returned, slow bool) {
	if p.hand == nil {
		p.hand = p.run.newHand()
	}
	hd := p.hand
	hd.tasks <- e
	// The lull that runs is that of the endings before this task. A new one tells how
	// long this handler takes.
	var over <-chan time.Time
	fresh := false
	if p.gathers != nil && (more || len(p.ended) > 0) {
		if fresh = !p.waits; fresh {
			p.wait()
		}
		over = p.lull.C
	}
	for {
		select {
		case _, alive := <-hd.done:
			if !alive {
				p.hand = nil
			}
			return true, slow
		case <-p.run.abandoned:
			p.hand = nil
			close(hd.tasks)
			select {
			case <-hd.done: // at the last moment
				return true, slow
			default:
				return false, slow
			}
		case <-over:
			p.waits = false
			p.ahead()
			if fresh {
				slow, over = true, nil
				continue
			}
			fresh = true
			p.wait()
		}
	}
}

// wait lets a lull begin.
func (p *place) wait() {
	if p.lull == nil {
		p.lull = time.NewTimer(lull)
	} else {
		p.lull.Reset(lull)
	}
	p.waits = true
}

// claim returns the next tasks of a place, and none when the run stops. It calls
// meanwhile once, when the first request is under way if the transport says when that is,
// and returns after it.
func (r *run) claim(gathers gatherer, meanwhile func()) []*holding {
	var pause remote.Backoff
	failed := 0 // tries in a row
	for r.stopping.Err() == nil {
		var got []*holding
		var err error
		began := time.Now()
		if gathers != nil {
			got, err = gathers.claimWhile(r.stopping, meanwhile)
		} else {
			got, err = r.transport.claim(r.stopping)
		}
		waited := time.Since(began)
		if meanwhile != nil && gathers == nil {
			meanwhile()
		}
		meanwhile = nil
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
	if meanwhile != nil {
		meanwhile()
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

// takeOff is take for the tasks that a stream has brought.
func (r *run) takeOff(tasks []*workerv1.Task) []*holding { return r.held.takeOff(r, tasks) }

// giveBack returns tasks to the server that no place waits for.
func (r *run) giveBack(got []*holding) {
	for _, h := range got {
		go r.held.do(func() { r.conclude(&ending{of: h, tell: outcome{kind: resultDeferred, reason: noPlace}}) })
	}
}

// work runs the handler for a task, unless there is no need for it any more. It
// returns nothing when there is nothing to say either, and room is for what there is.
// slow and more are those of invoke.
func (p *place) work(h *holding, room *ending, more bool) (e *ending, slow bool) {
	r := p.run
	switch {
	case h.isLost() != nil:
		r.log.Warn("workerclient: the lease of a task was lost before its handler began", h.attrs(h.isLost())...)
		h.release()
		return nil, false
	case r.stopping.Err() != nil:
		*room = ending{of: h, tell: outcome{kind: resultDeferred, reason: notBegun}}
		return room, false
	case h.isCancelled():
		*room = ending{of: h, tell: outcome{kind: resultCancelled}}
		return room, false
	}
	*room = ending{of: h, returned: true}
	returned, slow := p.invoke(room, more)
	h.end(nil)
	if returned {
		return r.checked(room), slow
	}
	// The handler still has the room.
	return &ending{
		of: h, tell: outcome{kind: resultDeferred, reason: notDone},
		why: fmt.Errorf("its handler has not returned: %w", context.Cause(r.handling)),
	}, slow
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
		err = cmp.Or(err, r.settle(e.of, e.tell))
	}
	r.concluded(e, err)
}

// concluded is called when it is known what became of a task: err is why it has not ended
// as its handler said.
func (r *run) concluded(e *ending, err error) {
	e.of.release()
	if err != nil {
		r.log.Warn("workerclient: a task did not end as its handler said", e.of.attrs(err)...)
	}
	if e.returned && r.cfg.OnSettled != nil {
		r.cfg.OnSettled(e.of.task, exported(err))
	}
}

// gatherer is a transport on which the endings of several tasks travel together.
type gatherer interface {
	// tell sends the server what became of tasks, in as few messages as that takes. It
	// does not wait for the answers.
	tell(told *gathered, ended []*ending)
	// heard waits for these answers. Each is that of one try, as settle returns it.
	heard(ctx context.Context, told *gathered)
	// claimWhile is claim for a place that has something to do while it waits: it calls
	// meanwhile, if there is one, when the request is on its way, and returns after it.
	claimWhile(ctx context.Context, meanwhile func()) ([]*holding, error)
}

// concludeAll is conclude for endings of which the server was told at once. Those that
// it has not taken go on by themselves, counted by later, so that they hold up nobody.
func (r *run) concludeAll(gathers gatherer, told *gathered, ended []*ending, later *sync.WaitGroup) {
	gathers.heard(r.wire, told)
	began := told.began
	for i, e := range ended {
		switch answer := told.answers[i]; {
		case e.silent, answer == nil:
			r.concluded(e, e.why)
		default:
			later.Go(func() { r.concluded(e, cmp.Or(e.why, r.settled(e.of, e.tell, began, answer))) })
		}
	}
}
