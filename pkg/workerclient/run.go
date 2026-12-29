package workerclient

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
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
	all := make([]*place, r.cfg.Concurrency)
	for i := range all {
		all[i] = r.newPlace(&places)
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
	for _, p := range all {
		p.abandon()
	}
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
//
// A place has one goroutine, in which its handlers run as well. When the run waits no
// longer for a handler, or a handler ends the goroutine, another goroutine goes on with
// the place, so that a handler that does not return holds up nothing but itself. When
// something else of the owner's ends the goroutine, the place is given up: see fallen.
type place struct {
	run *run
	// left is told when the place is not needed any more, once.
	left *sync.WaitGroup
	gone sync.Once
	// gathers is the transport, if the endings of several tasks travel together on it.
	gathers gatherer

	// tasks are those of the claim at hand, of which next is the first that has had no
	// handler, and endings has room for what becomes of each.
	tasks   []*holding
	next    int
	endings []ending
	// busy is the ending that a handler fills in this moment. The goroutine that takes
	// it away has the place from then on.
	busy atomic.Pointer[ending]
	// told is what the server has heard at the end of the claim before, and has not
	// answered, and settling counts the endings that have gone ahead of their claim, or by
	// themselves.
	told     gathered
	settling sync.WaitGroup

	// mu guards what the lull shares with the place.
	mu sync.Mutex
	// ended are the endings of the claim at hand that wait for those after them. lull
	// ends when they have waited long enough, and it runs while waits is true.
	ended []*ending
	lull  *time.Timer
	waits bool
}

// lull is how long an ending waits for those of the tasks that were claimed with it, so
// that the server gets them in one message and stores them in one go. Handlers that take
// longer than that do not make each other wait.
const lull = time.Millisecond

// newPlace returns a place that works.
func (r *run) newPlace(left *sync.WaitGroup) *place {
	p := &place{run: r, left: left}
	p.gathers, _ = r.transport.(gatherer)
	left.Add(1)
	go p.work()
	return p
}

// work runs the handlers of a place from where it is, until the run stops or another
// goroutine has the place.
func (p *place) work() {
	var kept [stackInUse]byte
	inUse(&kept)
	// calls is the ending that a handler fills which this goroutine has called and which
	// has not returned. returns says that the goroutine ends because the place has no
	// use for it, and not because something has ended it.
	var calls *ending
	returns := false
	defer func() {
		if !returns {
			p.fallen(calls)
		}
	}()
	concluded := p.concluded
	for {
		for p.next < len(p.tasks) {
			h, room := p.tasks[p.next], &p.endings[p.next]
			p.next++
			if !p.handle(h, room, p.next < len(p.tasks), &calls) {
				returns = true
				return
			}
		}
		p.tasks, p.next = p.run.claim(p.gathers, concluded, p.tell()), 0
		if len(p.tasks) == 0 {
			returns = true
			p.leave()
			return
		}
		// Their endings are one piece of memory, as they are told together.
		p.endings = make([]ending, len(p.tasks))
	}
}

// stackInUse is how much of its stack a place has in use while it waits for tasks. The
// collector halves a stack of which less than a quarter is in use, and the next handler
// that needs more has it grown again: that is a copy of the stack after every collection,
// for every place. With this much in use a stack does not get smaller than 8 kilobytes,
// which is enough to encode a result.
const stackInUse = 2 << 10

// inUse does nothing with a part of the stack, so that the compiler leaves it there.
//
//go:noinline
func inUse(*[stackInUse]byte) {}

// handle runs the handler for a task and takes note of how it has ended, in room. more
// says that the claim has brought other tasks, which come after this one. It reports
// false when the place belongs to another goroutine by now. calls is that of work.
func (p *place) handle(h *holding, room *ending, more bool, calls **ending) (mine bool) {
	r := p.run
	switch {
	case h.isLost() != nil:
		// The task is let go before the log has it, which is the owner's and can end the
		// goroutine.
		lost := h.attrs(h.isLost())
		h.release()
		r.log.Warn("workerclient: the lease of a task was lost before its handler began", lost...)
		return true
	case r.stopping.Err() != nil:
		*room = ending{of: h, tell: outcome{kind: resultDeferred, reason: notBegun}}
		p.note(room, false)
		return true
	case h.isCancelled():
		*room = ending{of: h, tell: outcome{kind: resultCancelled}}
		p.note(room, false)
		return true
	}
	*room = ending{of: h, returned: true}
	// A handler that takes longer than the lull sends its ending ahead: the next one may
	// take as long. Nobody looks at the clock for a task that came alone.
	var began time.Time
	if p.gathers != nil && more {
		began = time.Now()
	}
	switch p.invoke(room, calls) {
	case placeTaken:
		return false
	case hasReturned:
		h.end(nil)
		p.note(r.checked(room), more && time.Since(began) > lull)
	case runsOn:
		p.unfinished(h)
	}
	return true
}

// unfinished takes note of a task whose handler the run does not wait for any longer. The
// handler still has the room of its ending.
func (p *place) unfinished(h *holding) {
	h.end(nil)
	p.note(&ending{
		of: h, tell: outcome{kind: resultDeferred, reason: notDone},
		why: fmt.Errorf("its handler has not returned: %w", context.Cause(p.run.handling)),
	}, false)
}

// called is how a call of the handler has ended for the goroutine of its place.
type called int

const (
	// hasReturned is a handler that has returned.
	hasReturned called = iota
	// runsOn is one that has a goroutine of its own, because the run waits for no
	// handler any more.
	runsOn
	// placeTaken is one that has returned to a place that another goroutine has by now.
	placeTaken
)

// invoke runs the handler in the goroutine of the place. calls is that of work.
func (p *place) invoke(e *ending, calls **ending) called {
	p.busy.Store(e)
	if isClosed(p.run.abandoned) {
		// abandon may not have seen this handler.
		if !p.busy.CompareAndSwap(e, nil) {
			return placeTaken
		}
		go p.run.invoke(e)
		return runsOn
	}
	*calls = e
	p.run.invoke(e)
	*calls = nil
	if !p.busy.CompareAndSwap(e, nil) {
		return placeTaken
	}
	return hasReturned
}

// abandon is called when the run does not wait for its handlers any longer. The place of
// a handler that still runs goes on in another goroutine.
func (p *place) abandon() {
	e := p.busy.Load()
	if e == nil || !p.busy.CompareAndSwap(e, nil) {
		return
	}
	go func() {
		p.unfinished(e.of)
		p.work()
	}()
}

// fallen is called when something has ended the goroutine of a place, with the ending
// that a handler fills which it has called and which has not returned.
//
// If there is one, it is the handler that has ended the goroutine, as a test does that
// fails, and the place goes on in another goroutine with what the handler has left.
//
// Otherwise it was something else of the owner's that the place has called: the transport
// or the token source of a claim over HTTP, or the logger. The place is given up, as it
// would be the same again, and another goroutine sees to what it has begun.
func (p *place) fallen(e *ending) {
	switch {
	case e == nil:
		go p.giveUp()
	case p.busy.CompareAndSwap(e, nil):
		go func() {
			e.of.end(nil)
			p.note(p.run.checked(e), false)
			p.work()
		}()
	}
}

// giveUp ends a place whose goroutine is gone. The tasks that it has claimed and not begun
// go back, the server hears of those that are done, and the place waits for the answers as
// it would have.
func (p *place) giveUp() {
	defer p.leave() // whatever else ends this goroutine too
	rest := p.tasks[p.next:]
	p.next = len(p.tasks)
	p.run.giveBack(rest, noPlace)
	p.tell()
	p.concluded()
}

// note takes note of how a task has ended. With ahead the server is told at once, of this
// ending and of those that wait.
func (p *place) note(e *ending, ahead bool) {
	if p.gathers == nil {
		p.settling.Go(func() { p.run.conclude(e) })
		return
	}
	p.mu.Lock()
	p.ended = append(p.ended, e)
	var ended []*ending
	switch more := p.next < len(p.tasks); {
	case ahead:
		ended, p.ended = p.ended, nil
	case more && !p.waits:
		if p.waits = true; p.lull == nil {
			p.lull = time.AfterFunc(lull, p.lullOver)
		} else {
			p.lull.Reset(lull)
		}
	}
	p.mu.Unlock()
	if ended != nil {
		p.ahead(ended)
	}
}

// lullOver is called when the endings that wait have waited long enough.
func (p *place) lullOver() {
	p.mu.Lock()
	var ended []*ending
	if p.waits {
		p.waits = false
		if ended, p.ended = p.ended, nil; ended != nil {
			p.settling.Add(1) // before the place can wait for it
		}
	}
	p.mu.Unlock()
	if ended != nil {
		p.ahead(ended)
		p.settling.Done()
	}
}

// ahead tells the server of endings, and does not wait for the rest of their claim. They
// are in the queue of the writer when it returns.
func (p *place) ahead(ended []*ending) {
	told := &gathered{}
	p.gathers.tell(told, ended, time.Now())
	p.settling.Go(func() { p.run.concludeAll(p.gathers, told, ended, &p.settling) })
}

// tell lets the server know how the tasks of a claim have ended, those that it does not
// know of yet. The answers are for concluded. It returns the time, if it has read it.
func (p *place) tell() (now time.Time) {
	if p.gathers == nil {
		return now
	}
	p.mu.Lock()
	if p.waits {
		p.waits = false
		p.lull.Stop()
	}
	p.mu.Unlock()
	// Nobody else has the endings from here on.
	if len(p.ended) > 0 {
		now = time.Now()
		p.gathers.tell(&p.told, p.ended, now)
	}
	return now
}

// concluded returns when the server has answered everything about the tasks of the place,
// and their owner knows of it. The place calls it once its next claim is under way.
func (p *place) concluded() {
	// The endings are not the place's to tell any more, whatever ends this goroutine.
	ended := p.ended
	p.ended = nil
	switch {
	case len(ended) == 0:
	case p.run.cfg.OnSettled == nil:
		p.run.concludeAll(p.gathers, &p.told, ended, &p.settling)
	default:
		// What the owner of the client does there is not done in the goroutine of the
		// place: a test that fails ends its goroutine.
		p.settling.Go(func() { p.run.concludeAll(p.gathers, &p.told, ended, &p.settling) })
	}
	p.settling.Wait()
	clear(ended)
	p.ended = ended[:0]
}

// leave is called when the place is not needed any more.
func (p *place) leave() {
	p.gone.Do(func() {
		if p.lull != nil {
			p.lull.Stop()
		}
		p.left.Done()
	})
}

// claim returns the next tasks of a place, and none when the run stops. It calls
// meanwhile once, when the first request is under way if the transport says when that is,
// and returns after it. now is the time, if the caller has just read it.
func (r *run) claim(gathers gatherer, meanwhile func(), now time.Time) []*holding {
	var pause remote.Backoff
	failed := 0 // tries in a row
	for r.stopping.Err() == nil {
		began := now
		if now = (time.Time{}); began.IsZero() {
			began = time.Now()
		}
		got, waited, err := r.ask(gathers, meanwhile, began)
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

// ask is one try of claim, which began at that time. waited is how long it took when it
// has brought no task: nobody asks otherwise.
func (r *run) ask(gathers gatherer, meanwhile func(), began time.Time) (got []*holding, waited time.Duration, err error) {
	if gathers != nil {
		got, err = gathers.claimWhile(r.stopping, meanwhile)
	} else {
		got, err = r.transport.claim(r.stopping)
	}
	if len(got) == 0 {
		waited = time.Since(began)
	}
	if meanwhile != nil && gathers == nil {
		meanwhile()
	}
	return got, waited, err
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

// giveBack returns tasks to the server that no place takes, for this reason.
func (r *run) giveBack(got []*holding, reason string) {
	for _, h := range got {
		go r.held.do(func() { r.conclude(&ending{of: h, tell: outcome{kind: resultDeferred, reason: reason}}) })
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
	// tell sends the server what became of tasks, at this time, in as few messages as
	// that takes. It does not wait for the answers.
	tell(told *gathered, ended []*ending, now time.Time)
	// heard waits until the server has answered more of it, and puts the endings that it
	// has answered among those that are due. Each answer is that of one try, as settle
	// returns it.
	heard(ctx context.Context, told *gathered)
	// claimWhile is claim for a place that has something to do while it waits: it calls
	// meanwhile, if there is one, when the request is on its way, and returns after it.
	claimWhile(ctx context.Context, meanwhile func()) ([]*holding, error)
}

// concludeAll is conclude for endings of which the server was told at once. Each one is
// concluded when its own answer is there: the server can take its time for another. Those
// that it has not taken go on by themselves, counted by later, so that they hold up nobody.
//
// What the owner of the client does about an ending, in OnSettled or in its logger, can end
// the goroutine, as a test does that fails. The other endings then go on in another one.
func (r *run) concludeAll(gathers gatherer, told *gathered, ended []*ending, later *sync.WaitGroup) {
	defer func() {
		if told.next < len(told.due) || told.open > 0 {
			later.Go(func() { r.concludeAll(gathers, told, ended, later) })
		}
	}()
	for {
		for told.next < len(told.due) {
			i := told.due[told.next]
			told.next++
			e := ended[i]
			switch answer, began := told.answers[i], told.began; {
			case e.silent, answer == nil:
				r.concluded(e, e.why)
			case told.apart[i]:
				later.Go(func() { r.concluded(e, cmp.Or(e.why, r.settle(e.of, e.tell))) })
			default:
				later.Go(func() { r.concluded(e, cmp.Or(e.why, r.settled(e.of, e.tell, began, answer))) })
			}
		}
		if told.open == 0 {
			return
		}
		gathers.heard(r.wire, told)
	}
}
