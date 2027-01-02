package differential

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

// Outcome is what became of a run.
type Outcome struct {
	// Found says what was different, and is empty when nothing was.
	Found []string
	// Class says what kind of difference it is, without what changes from run to run.
	// A shorter sequence has to fail in the same class to take the place of a longer one.
	Class string
	// At is the number of the step that failed, and 0 for a difference in what is stored.
	At int
	// Torn says that the servers did a step in two different seconds, or that the clock was
	// set. The run says nothing then, and has to be done again.
	Torn bool
	// Trace has the requests of the reference and both answers.
	Trace []string
	// Streamed counts the steps that went over a stream.
	Streamed int
	// Answers counts the answers of the reference by route, status and code.
	Answers map[string]int
	// before is what the stores had before the run.
	before [2]dump
	// pinned are the references of each step that stand for an ID in a list.
	pinned map[int]map[string]string
}

// OK reports whether the run was compared and nothing was different.
func (o *Outcome) OK() bool { return !o.Torn && len(o.Found) == 0 }

// run is one execution of a sequence.
type run struct {
	pair    *Pair
	name    string
	match   *matcher
	mem     [2]*memory
	tokens  map[string]string
	outcome *Outcome
	// pending is the request that StepBegin has sent and StepEnd has not waited for yet.
	pending *heldBack
	// beat is when the last StepPass ended.
	beat time.Time
	// lent has the tasks that workers have got since the last round, see takenBack.
	lent [2][]lent
	// clients are there for servers of the profile streamed.
	clients [2]*clients
	// seen is when clockWasSet last looked.
	seen time.Time
}

// Run sends the steps of a sequence to both servers and compares the answers, and then
// what both have stored. It ends with the first step that is different. An error says
// that there was nothing to compare, as when a server has ended.
func (p *Pair) Run(ctx context.Context, sequence *Sequence) (*Outcome, error) {
	if p.before[judge] == nil {
		var err error
		if p.before, err = p.dumps(); err != nil {
			return nil, err
		}
	}
	r := p.begin(sequence)
	r.outcome.before, p.before = p.before, [2]dump{}
	p.spoiled = p.profile.slack > 0
	defer r.disconnect()
	// A shortened sequence may have workers that nobody has told to leave.
	const last = 1_000_000
	if err := r.steps(ctx, append(slices.Clone(sequence.Ops), Op{N: last, Do: StepLeave})); err != nil || !r.outcome.OK() {
		p.spoiled = p.spoiled || err != nil
		return r.outcome, err
	}
	if err := r.deliver(ctx); err != nil {
		return r.outcome, err
	}
	return r.outcome, r.compareStores()
}

// compareStores compares what has reached the receiver of the callbacks, and what is stored.
func (r *run) compareStores() error {
	p, before := r.pair, r.outcome.before
	now, err := p.dumps()
	if err != nil {
		return err
	}
	if r.clockWasSet() || p.walks() {
		r.outcome.Torn = true
		return nil
	}
	r.compareCallbacks()
	r.compareStates([2][]*entry{now[judge].since(before[judge]), now[candidate].since(before[candidate])})
	p.before = now
	return nil
}

func (p *Pair) begin(sequence *Sequence) *run {
	name := runName(len(p.ran))
	p.ran = append(p.ran, fmt.Sprintf("%s: seed %d, %d steps", name, sequence.Seed, len(sequence.Ops)))
	r := &run{
		pair: p, name: name, match: newMatcher(p.profile.slack), mem: [2]*memory{newMemory(), newMemory()},
		tokens:  map[string]string{},
		seen:    time.Now(),
		outcome: &Outcome{Answers: map[string]int{}, pinned: map[int]map[string]string{}},
	}
	p.receiver.expect(r.name)
	r.connect()
	return r
}

func (r *run) steps(ctx context.Context, ops []Op) error {
	if err := r.inStep(ctx); err != nil {
		return err
	}
	for i := range ops {
		if err := r.step(ctx, &ops[i]); err != nil {
			return fmt.Errorf("step %v: %w", &ops[i], err)
		}
		if !r.outcome.OK() {
			return nil
		}
	}
	return nil
}

func (r *run) step(ctx context.Context, op *Op) error {
	switch op.Do {
	case "":
		return r.request(ctx, op)
	case StepRestart:
		return r.restart(ctx, op)
	case StepDeliver:
		return r.deliver(ctx)
	case StepLeave:
		return r.leave(ctx, op)
	default:
		return r.passTime(ctx, op)
	}
}

// restart ends both servers and starts them again. The clients of a stream do not stay over it:
// a server that ends waits for the handlers of its workers, and a client that has lost its
// connection comes back after a pause of random length.
func (r *run) restart(ctx context.Context, op *Op) error {
	if err := r.leave(ctx, op); err != nil || !r.outcome.OK() {
		return err
	}
	r.disconnect()
	r.note("restart")
	if failures := r.pair.restart(); failures != [2]error{} {
		return r.onlyOne(failures)
	}
	r.connect()
	return nil
}

// guard is how long before the end of a second no step starts any more. Most steps take
// less than a millisecond.
const guard = 25 * time.Millisecond

// settle waits for the next second if this one is nearly over, and returns the time.
func settle() time.Time {
	now := time.Now()
	if left := now.Truncate(time.Second).Add(time.Second).Sub(now); left < guard {
		time.Sleep(left + time.Millisecond)
		now = time.Now()
	}
	return now
}

// request sends a step to both servers at the same time and compares the answers.
func (r *run) request(ctx context.Context, op *Op) error {
	steered := r.steered(op)
	if steered {
		// Two servers that are the same begin at the same shard. So that this is no
		// condition, the one under test goes on by some shards.
		if err := r.claimNothing(ctx, candidate, op.N%r.pair.profile.shards); err != nil {
			return err
		}
	}
	requests, err := r.fill(op, settle())
	if err != nil {
		return err
	}
	answers, sent, err := r.overStreams(ctx, op, requests)
	switch {
	case err != nil:
		return err
	case sent:
	case steered:
		if answers, err = r.claimTwice(ctx, requests); err != nil {
			return err
		}
	default:
		r.pair.both(func(s side) { answers[s] = r.pair.servers[s].send(ctx, requests[s]) })
	}
	if err := r.judge(op, requests, answers); err != nil {
		return err
	}
	return r.heard(ctx, op, requests, answers)
}

// clockWasSet reports whether somebody has set the clock of this machine since the last call,
// as the daemon does that keeps the time. A time of a server can lie outside of the step that
// it is from then. A clock that is only made slower or faster moves by less than that.
func (r *run) clockWasSet() bool {
	const most = 2 * time.Millisecond
	now := time.Now()
	wall, steady := now.Round(0).Sub(r.seen.Round(0)), now.Sub(r.seen)
	r.seen = now
	return (wall - steady).Abs() > most
}

// fill makes the requests of a step.
func (r *run) fill(op *Op, now time.Time) (requests [2]*request, err error) {
	if _, has := r.tokens[op.As]; !has {
		if r.tokens[op.As], err = r.pair.issuer.token(op.As, r.name, now); err != nil {
			return requests, err
		}
	}
	for _, s := range sides {
		e := &expansion{as: op.As, run: r.name, hook: r.pair.receiver.server.URL, at: now, mem: r.mem[s], pinned: map[string]string{}}
		requests[s] = requestOf(op, r.tokens[op.As], e)
		if s == judge {
			r.outcome.pinned[op.N] = e.pinned
		}
	}
	return requests, nil
}

// judge compares the two answers to a step.
func (r *run) judge(op *Op, requests [2]*request, answers [2]*answer) error {
	r.note(fmt.Sprintf("%v\n  %s\n  reference:  %v\n  under test: %v", op,
		curl(r.pair.servers[judge].node.Address, op.As, requests[judge]), answers[judge], answers[candidate]))
	var failures [2]error
	if r.clockWasSet() || op.Do == "" && !withinOneSecond(answers) {
		r.outcome.Torn = true
	}
	for _, s := range sides {
		failures[s] = answers[s].failure
		r.take(op, s, requests[s], answers[s])
	}
	if failures[judge] != nil {
		return fmt.Errorf("the reference does not answer: %w\n%s", failures[judge], r.pair.servers[judge].log)
	}
	if failures[candidate] != nil && r.pair.servers[candidate].ends() {
		r.pair.servers[candidate].told = true
		r.differs(op.N, op.Route()+": "+hasEnded, r.pair.servers[candidate].log.String())
		return nil
	}
	r.outcome.Answers[op.Route()+" "+answers[judge].code()]++
	if why := r.match.answers(answers[judge], answers[candidate]); why != nil && !r.outcome.Torn {
		r.differs(op.N, op.Route()+": "+why.class, why.detail)
	}
	return nil
}

// take keeps what an answer of a server says.
func (r *run) take(op *Op, s side, sent *request, a *answer) {
	if r.pair.profile.shards > 1 || r.pair.profile.streams {
		a.body = parked.ReplaceAll(a.body, nil)
	}
	r.match.during(op.N, s, a)
	r.mem[s].learn(op, sent.path, a)
	r.lease(op, s)
}

// withinOneSecond reports whether both servers had the same second on their clocks all the
// time.
func withinOneSecond(answers [2]*answer) bool {
	a, b := answers[judge], answers[candidate]
	return min(a.begin.Unix(), b.begin.Unix()) == max(a.end.Unix(), b.end.Unix())
}

func (r *run) differs(at int, class string, found ...string) {
	if len(found) > 0 && r.outcome.Class == "" {
		r.outcome.At, r.outcome.Class = at, class
	}
	r.outcome.Found = append(r.outcome.Found, found...)
}

func (r *run) note(text string) { r.outcome.Trace = append(r.outcome.Trace, text) }

// deliver waits until both servers have told every webhook of the run.
func (r *run) deliver(ctx context.Context) error {
	if !strings.Contains(strings.Join(r.outcome.Trace, "\n"), "webhook") {
		return nil
	}
	const pending = base + "/admin/callbacks?state=pending&limit=1"
	return r.await(ctx, "its callbacks to arrive", func(ctx context.Context, s side) (bool, error) {
		for _, name := range []string{admin, stranger} {
			a, err := r.ask(ctx, s, name, pending)
			if err != nil || !strings.Contains(string(a.body), `"callbacks":[]`) {
				return false, err
			}
		}
		return true, nil
	})
}

// ask sends a request that is no step, to find out how far a server is.
func (r *run) ask(ctx context.Context, s side, name, path string) (*answer, error) {
	token, err := r.pair.issuer.token(name, r.name, time.Now())
	if err != nil {
		return nil, err
	}
	a := r.pair.servers[s].send(ctx, &request{method: http.MethodGet, path: path, header: http.Header{authorization: {token}}})
	if a.failure != nil {
		return nil, a.failure
	}
	if a.status != http.StatusOK {
		return nil, fmt.Errorf("the server %v answers %v to GET %s", s, a, path)
	}
	return a, nil
}

// patience is how long a server may take for what it does by itself.
const patience = 20 * time.Second

// await polls both servers until a condition holds on each of them.
func (r *run) await(ctx context.Context, what string, holds func(ctx context.Context, s side) (bool, error)) error {
	var failures [2]error
	until := time.Now().Add(patience)
	r.pair.both(func(s side) {
		for pause := time.Millisecond; ; pause = min(2*pause, 100*time.Millisecond) {
			done, err := holds(ctx, s)
			if failures[s] = err; done || err != nil {
				return
			}
			if time.Now().After(until) {
				failures[s] = fmt.Errorf("the server %v: %w: waited %s for %s", s, errTooLong, patience, what)
				return
			}
			time.Sleep(pause)
		}
	})
	return r.onlyOne(failures)
}

var errTooLong = errors.New("it took too long")

// onlyOne makes a difference of what only one of the servers has failed to do.
func (r *run) onlyOne(failures [2]error) error {
	if failures[judge] == nil && failures[candidate] == nil {
		return nil
	}
	if failures[judge] != nil && !errors.Is(failures[judge], errTooLong) || failures[judge] != nil && failures[candidate] != nil {
		return errors.Join(failures[:]...)
	}
	r.pair.servers[candidate].told = r.pair.servers[candidate].down()
	r.differs(0, "only one server got there", errors.Join(failures[:]...).Error())
	return nil
}

func (r *run) compareCallbacks() {
	r.differs(0, "callbacks", r.match.callbacks(r.pair.receiver.take(r.name))...)
}

func (r *run) compareStates(stores [2][]*entry) {
	for _, found := range append(misplaced(stores, max(r.pair.profile.shards, 1)), r.match.states(stores)...) {
		r.differs(0, "state: "+found.class, found.class+": "+found.detail)
	}
}
