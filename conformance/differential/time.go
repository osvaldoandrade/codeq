package differential

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"time"
)

// heldBack is a request whose answer has not been waited for yet.
type heldBack struct {
	op       *Op
	requests [2]*request
	answers  chan [2]*answer
}

// passTime does the steps that have to do with time.
func (r *run) passTime(ctx context.Context, op *Op) error {
	switch op.Do {
	case StepRest:
		return r.rest(ctx)
	case StepUntil:
		return r.until(ctx, op)
	case StepPass:
		return r.pass(ctx, op.Seconds)
	case StepBegin:
		return r.hold(ctx, op)
	case StepEnd:
		held := r.pending
		if held == nil {
			return nil // the step that began it was taken away
		}
		r.pending = nil
		return r.judge(held.op, held.requests, <-held.answers)
	default:
		return fmt.Errorf("there is no step %q", op.Do)
	}
}

// punctual is how late a round may begin. The slots of schedules are further away than that.
const punctual = 500 * time.Millisecond

// pass waits for the next beat. The beats lie a quarter of a second behind a full second, and
// each one is as far from the one before as its step says, however long the steps between
// them have taken. Only if they have taken longer than that is the beat late, because the
// disk is slow or the machine is busy. The slots of schedules are then in another place than
// the scenes expect, so a run with schedules does not count.
func (r *run) pass(ctx context.Context, seconds int) error {
	if r.beat.IsZero() {
		r.beat = time.Now().Truncate(time.Second).Add(250 * time.Millisecond)
	}
	r.beat = r.beat.Add(time.Duration(seconds+1) * time.Second)
	late := time.Now().After(r.beat)
	for time.Now().After(r.beat) {
		r.beat = r.beat.Add(time.Second)
	}
	time.Sleep(time.Until(r.beat))
	if err := r.takenBack(ctx); err != nil || !r.outcome.OK() {
		return err
	}
	r.outcome.Torn = r.pair.profile == timed && (late || time.Since(r.beat) > punctual)
	return nil
}

// claimed is the body of a claim, and its queue.
var claimed = regexp.MustCompile(`"commands":\["([^"]+)"\],.*"leaseSeconds":`)

// lent is a task that a worker has got since the last round.
type lent struct{ id, queue string }

func (r *run) lease(op *Op, s side) {
	if claim := claimed.FindStringSubmatch(op.Body); claim != nil {
		for _, id := range r.mem[s].ids[op.N] {
			r.lent[s] = append(r.lent[s], lent{id, claim[1]})
		}
	}
}

// takenBack waits until no worker has a task any more whose lease has run out, or whose
// deadline has passed. A server looks for these every two seconds, and no two servers do so
// at the same time.
func (r *run) takenBack(ctx context.Context) error {
	return r.await(ctx, "the tasks that no worker may have any longer", func(ctx context.Context, s side) (bool, error) {
		for len(r.lent[s]) > 0 {
			held, err := r.held(ctx, s, r.lent[s][0])
			if held || err != nil {
				return false, err
			}
			r.lent[s] = r.lent[s][1:]
		}
		return true, nil
	})
}

// held reports whether a task is with a worker, and not for long. One with a long lease stays
// there, and a round does not wait for it. A task whose deadline has passed cannot be read,
// but its queue still counts it.
func (r *run) held(ctx context.Context, s side, one lent) (bool, error) {
	token, err := r.pair.issuer.token(admin, r.name, time.Now())
	if err != nil {
		return false, err
	}
	a := r.pair.servers[s].send(ctx, &request{method: http.MethodGet, path: base + "/tasks/" + one.id, header: http.Header{authorization: {token}}})
	if a.failure != nil {
		return false, a.failure
	}
	if a.status != http.StatusOK {
		queue, err := r.ask(ctx, s, admin, base+"/admin/queues/"+one.queue)
		return err == nil && unrest.Match(queue.body), err
	}
	var task struct {
		Status     string
		LeaseUntil time.Time
	}
	if err := json.Unmarshal(a.body, &task); err != nil {
		return false, nil //nolint:nilerr // the next step that reads the task shows what is wrong
	}
	return task.Status == "IN_PROGRESS" && time.Until(task.LeaseUntil) < 10*time.Second, nil
}

// hold sends a request and goes on. It returns when the servers have had the time to take
// the request in.
func (r *run) hold(ctx context.Context, op *Op) error {
	requests, err := r.fill(op, settle())
	if err != nil {
		return err
	}
	held := &heldBack{op: op, requests: requests, answers: make(chan [2]*answer, 1)}
	r.pending = held
	go func() {
		var answers [2]*answer
		r.pair.both(func(s side) { answers[s] = r.pair.servers[s].send(ctx, requests[s]) })
		held.answers <- answers
	}()
	// Nothing outside of a server shows that a request waits in it. One that has not
	// arrived after this time makes a claim that finds its task at once, with the same
	// answer.
	time.Sleep(50 * time.Millisecond)
	return nil
}

// until repeats a request until it is answered with 200, on each server by itself, and
// compares those answers.
func (r *run) until(ctx context.Context, op *Op) error {
	requests, err := r.fill(op, time.Now())
	if err != nil {
		return err
	}
	var answers [2]*answer
	err = r.await(ctx, op.String(), func(ctx context.Context, s side) (bool, error) {
		answers[s] = r.pair.servers[s].send(ctx, requests[s])
		return answers[s].status == http.StatusOK, answers[s].failure
	})
	if err != nil || !r.outcome.OK() {
		return err
	}
	return r.judge(op, requests, answers)
}

// unrest is in the answer about a queue that has a task in the hands of a worker. A server
// counts these twice, and takes a task whose deadline has passed out of inProgress first and
// out of inFlight a moment later.
var unrest = regexp.MustCompile(`"(?:inProgress|inFlight)":[1-9]`)

// rest waits until no task of the run is in progress. Delayed tasks are at rest: a server
// moves them only when a worker asks for them.
func (r *run) rest(ctx context.Context) error {
	var busy [2]string
	err := r.await(ctx, "its tasks to come to rest", func(ctx context.Context, s side) (bool, error) {
		busy[s] = ""
		for _, name := range []string{admin, stranger} {
			a, err := r.ask(ctx, s, name, base+"/admin/queues?limit=500")
			if err != nil {
				return false, err
			}
			if unrest.Match(a.body) {
				busy[s] += short(string(a.body), 600)
			}
		}
		return busy[s] == "", nil
	})
	if err != nil {
		return fmt.Errorf("%w: %q and %q", err, busy[judge], busy[candidate])
	}
	return nil
}
