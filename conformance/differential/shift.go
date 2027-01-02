package differential

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

// shift is a worker client that has come for the tasks of one claim. Its handlers keep them
// until the sequence says how they end, or until the run is over.
type shift struct {
	as     string
	client *workerclient.Client
	// enough makes the client ask for no more tasks. Its handlers go on.
	enough context.CancelFunc
	// came gets a task when its handler begins, and over what Run returns.
	came  chan *handled
	over  chan error
	tasks []*handled
}

// handled is a task in the hands of a handler, which waits for the ending. settled says what
// the server has answered to it.
type handled struct {
	task    workerclient.Task
	ctx     context.Context //nolint:containedctx // its end is what the server says about the task
	ending  chan workerclient.Result
	settled chan error
	ended   bool
}

// nobodyAsked is a queue that only offerNothing fills.
const nobodyAsked = "nothing"

// claimedAtOnce returns how many tasks a step claims over the streams, and 0 for any other.
func claimedAtOnce(op *Op, r *request) int {
	if b, ok := claimOf(op, r); ok {
		return b.Count
	}
	return 0
}

type claimBody struct {
	Commands                         []domain.Command
	LeaseSeconds, WaitSeconds, Count int
}

// claimOf reads a claim that a client can send. One that has no command, for example, asks a
// client for those in the token, and the server would refuse the same over HTTP.
func claimOf(op *Op, r *request) (b claimBody, ok bool) {
	route := op.Route()
	if route != "POST "+base+claimPath && route != "POST "+base+claimPath+"/batch" || !strictly(r.body, &b) {
		return b, false
	}
	if route == "POST "+base+claimPath {
		b.Count = 1
	}
	bad := func(command domain.Command) bool { return !domain.ValidCommand(command) }
	return b, len(b.Commands) > 0 && !slices.ContainsFunc(b.Commands, bad) && b.Count > 0 && b.Count <= 10 && b.LeaseSeconds >= 0 && b.WaitSeconds == 0
}

// offerNothing puts tasks into a queue that a claim looks at last. A worker on a stream is not
// told that there is nothing for it: the server keeps its request until there is. With these a
// worker gets one of them, and both servers have to agree that the other queues have no more.
// That needs a server with one shard: a claim goes through all queues in one shard before it
// looks into the next one.
func (r *run) offerNothing(ctx context.Context, op *Op, count int) error {
	as := producer
	if cast[op.As].tenant == tenantB {
		as = stranger
	}
	for i := range count {
		requests, err := r.fill(&Op{
			N: op.N, As: as, Method: http.MethodPost, Path: base + tasksPath,
			Body: fmt.Sprintf(`{"command":%q,"taskId":"{{run}}.nothing-%d-%d","payload":0}`, nobodyAsked, op.N, i),
		}, settle())
		if err != nil {
			return err
		}
		var answers [2]*answer
		r.pair.both(func(s side) { answers[s] = r.pair.servers[s].send(ctx, requests[s]) })
		for _, s := range sides {
			if answers[s].status != http.StatusAccepted {
				return fmt.Errorf("the server %v answers %v to a create", s, answers[s])
			}
			r.match.during(op.N, s, answers[s])
		}
	}
	return nil
}

func (c *clients) claimCall(op *Op, r *request) call {
	b, ok := claimOf(op, r)
	if !ok {
		return nil
	}
	return func(ctx context.Context) (any, error) {
		s, err := c.begin(op.As, &b)
		if err != nil {
			return nil, err
		}
		c.shifts = append(c.shifts, s)
		return s.take(ctx, b.Count)
	}
}

// begin starts a worker that has a place for each task of a claim.
func (c *clients) begin(as string, b *claimBody) (*shift, error) {
	token, err := c.token(as)
	if err != nil {
		return nil, err
	}
	commands := make([]string, 0, len(b.Commands)+1)
	for _, command := range b.Commands {
		commands = append(commands, string(command))
	}
	s := &shift{as: as, came: make(chan *handled, b.Count), over: make(chan error, 1)}
	s.client, err = workerclient.New(workerclient.Config{
		Addr: c.server.node.Worker, Token: token, WorkerID: cast[as].subject, Insecure: true, Logger: silent,
		Commands: append(commands, nobodyAsked), Concurrency: b.Count, LeaseSeconds: b.LeaseSeconds,
		DrainTimeout: time.Hour, // the sequence says when a handler is done
		OnSettled:    s.settled,
	})
	if err != nil {
		return nil, err
	}
	ctx, enough := context.WithCancel(context.Background())
	s.enough = enough
	go func() { s.over <- s.client.Run(ctx, s.handle) }()
	return s, nil
}

func (s *shift) handle(ctx context.Context, task workerclient.Task) workerclient.Result {
	h := &handled{task: task, ctx: ctx, ending: make(chan workerclient.Result, 1), settled: make(chan error, 1)}
	s.came <- h
	select {
	case result := <-h.ending:
		return result
	case <-ctx.Done():
	}
	if !errors.Is(context.Cause(ctx), workerclient.ErrCancelRequested) {
		return workerclient.Defer(0, "the worker has lost the task")
	}
	return <-h.ending // the sequence decides whether the handler gives in
}

// settled is called with the same task that the handler got.
func (s *shift) settled(task workerclient.Task, err error) {
	for _, h := range s.tasks {
		if h.task.ID == task.ID {
			h.settled <- err
		}
	}
}

// take waits until every place has a task, and has the client ask for no more.
func (s *shift) take(ctx context.Context, count int) (any, error) {
	for range count {
		select {
		case h := <-s.came:
			s.tasks = append(s.tasks, h)
		case err := <-s.over:
			s.over <- err
			return nil, err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	s.enough()
	slices.SortFunc(s.tasks, byPlace)
	tasks := []any{}
	for _, h := range s.tasks {
		if h.task.Command == nobodyAsked {
			if err := h.end(ctx, workerclient.Completed(nil)); err != nil {
				return nil, err
			}
			continue
		}
		tasks = append(tasks, struct {
			workerclient.Task
			Payload string // as text, and not as base64
		}{h.task, string(h.task.Payload)})
	}
	return map[string]any{tasksField: tasks}, nil
}

// end has the handler return, and waits for the answer of the server.
func (h *handled) end(ctx context.Context, result workerclient.Result) error {
	h.ended = true
	h.ending <- result
	select {
	case err := <-h.settled:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// leave has the workers of both servers go, one after the other. What a handler still has goes
// back to its queue, except for what somebody has asked to cancel.
func (r *run) leave(ctx context.Context, op *Op) error {
	if r.clients[judge] == nil {
		return nil
	}
	for i := range max(len(r.clients[judge].shifts), len(r.clients[candidate].shifts)) {
		settle()
		var answers [2]*answer
		r.pair.both(func(s side) {
			answers[s] = call(func(ctx context.Context) (any, error) { return r.clients[s].endShift(ctx, i) }).answer(ctx)
		})
		if !withinOneSecond(answers) {
			r.outcome.Torn = true
		}
		if err := r.judge(op, [2]*request{{}, {}}, answers); err != nil || !r.outcome.OK() {
			return err
		}
	}
	for _, c := range r.clients {
		c.shifts = nil
	}
	return nil
}

func (c *clients) endShift(ctx context.Context, i int) (any, error) {
	if i >= len(c.shifts) {
		return "no such worker", nil // the answers to the claim were different already
	}
	s := c.shifts[i]
	var says []string
	for _, h := range s.tasks {
		if h.ended {
			continue
		}
		result := workerclient.Defer(0, "the worker leaves")
		if errors.Is(context.Cause(h.ctx), workerclient.ErrCancelRequested) {
			result = workerclient.Cancelled()
		}
		says = append(says, h.task.ID+": "+fmt.Sprint(h.end(ctx, result)))
	}
	select {
	case err := <-s.over:
		s.over <- err
		return append(says, fmt.Sprint(err)), s.client.Close()
	case <-ctx.Done():
		return says, ctx.Err()
	}
}

// heard waits until the handler of a task knows that somebody has asked to cancel it, if an
// answer says that somebody has. The server tells it on the stream, a moment later.
func (r *run) heard(ctx context.Context, op *Op, requests [2]*request, answers [2]*answer) error {
	if r.clients[judge] == nil || op.Route() != "POST "+base+"/tasks/{id}/cancel" || !r.outcome.OK() {
		return nil
	}
	var causes [2]string
	err := r.await(ctx, "a handler to hear of a cancel", func(_ context.Context, s side) (bool, error) {
		h := r.clients[s].holder(pathID(requests[s].path))
		if h == nil || !strings.Contains(string(answers[s].body), `"IN_PROGRESS"`) {
			return true, nil
		}
		if h.ctx.Err() == nil {
			return false, nil
		}
		causes[s] = context.Cause(h.ctx).Error()
		return true, nil
	})
	if err != nil || !r.outcome.OK() {
		return err
	}
	if why := r.match.text(causes[judge], causes[candidate]); why != "" {
		r.differs(op.N, "what a handler hears of a cancel", why)
	}
	return nil
}

// holder returns a task that any of the workers has in hand.
func (c *clients) holder(id string) *handled {
	for _, s := range c.shifts {
		if h := c.inHands(s.as, id); h != nil {
			return h
		}
	}
	return nil
}

// inHands returns the task with an ID that a worker has got over a stream.
func (c *clients) inHands(as, id string) *handled {
	for _, s := range c.shifts {
		for _, h := range s.tasks {
			if s.as == as && h.task.ID == id && !h.ended {
				return h
			}
		}
	}
	return nil
}

// reportCall is what a handler does with its task. What it has no word for goes over HTTP,
// where the worker has the same name.
func (c *clients) reportCall(as, path, id, body string) call {
	h := c.inHands(as, id)
	if h == nil {
		return nil
	}
	if path == "/tasks/{id}/progress" {
		var b struct{ Progress json.RawMessage }
		if !strictly(body, &b) || len(b.Progress) == 0 {
			return nil
		}
		return func(ctx context.Context) (any, error) { return nil, h.task.ReportProgress(ctx, b.Progress) }
	}
	result, status, ok := endingOf(path, body)
	if !ok {
		return nil
	}
	return func(ctx context.Context) (any, error) {
		return map[string]string{statusField: status}, h.end(ctx, result)
	}
}

// endingOf returns what a handler returns to say the same as a request, and the status that the
// task has then, if it is known.
func endingOf(path, body string) (result workerclient.Result, status string, ok bool) {
	var b struct {
		Status, Error, Reason string
		Result                json.RawMessage
		DelaySeconds          int
		Backoff               bool
	}
	if body != "" && !strictly(body, &b) {
		return result, "", false
	}
	switch path + " " + b.Status {
	case "/tasks/{id}/result COMPLETED":
		return workerclient.Completed(object(b.Result)), b.Status, b.Error == ""
	case "/tasks/{id}/result FAILED":
		return workerclient.FailedWith(b.Error, object(b.Result)), b.Status, true
	case "/tasks/{id}/result CANCELLED":
		return workerclient.Cancelled(), b.Status, b.Result == nil
	case "/tasks/{id}/nack ":
		if !b.Backoff {
			return workerclient.Nack(b.DelaySeconds, b.Reason), "", true
		}
		return workerclient.NackWithBackoff(b.Reason), "", b.DelaySeconds == 0
	case "/tasks/{id}/defer ":
		return workerclient.Defer(b.DelaySeconds, b.Reason), "", true
	default:
		return result, "", false
	}
}

// object is the result of a handler, and nil when there is none.
func object(raw json.RawMessage) any {
	if raw == nil {
		return nil
	}
	return raw
}
