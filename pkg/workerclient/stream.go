package workerclient

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/timestamppb"

	workerv1 "github.com/osvaldoandrade/codeq/pkg/api/codeq/worker/v1"
	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/internal/remote"
)

// overStream is the transport of a worker with a stream.
//
// The places of the worker wait here for their tasks, and not at a link: the links come
// and go, and each new one gets a Ready for every place that waits.
type overStream struct {
	*stream
	cfg    Config
	timing timing
	log    *slog.Logger
	outage *outage
	held   *holdings
	// take makes the worker hold the tasks that have come, and giveBack returns those that
	// no place waits for.
	take     func([]*workerv1.Task) []*holding
	giveBack func(got []*holding, reason string)
	// run ends when the run is to stop, and unhook ends what the transport does about
	// that.
	run    context.Context
	unhook func() bool
	// ready is the message with which every place asks for tasks. Nobody changes it.
	ready *workerv1.WorkerEvent
	// alone says that the server has refused results that came together.
	alone atomic.Bool
	// claims are the channels at which places have waited for tasks that came, for the
	// next claims.
	claims sync.Pool

	// The lock of the stream guards the rest.

	// waiting are the places that wait for a task, the first one first.
	waiting []chan claimed
	// readys counts the Readys without an answer for each link that has got one and has
	// not ended. No other link can hand out a task.
	readys map[*link]int
	// stopping says that the worker takes no more tasks. No link can hand one out once
	// drained is closed.
	stopping bool
	drained  chan struct{}
	// leaving is the last link whose node has said that it gives no more tasks. It stays the
	// current one for as long as the tasks that the worker holds keep it there.
	leaving *link
}

// claimed is the answer to a Ready.
type claimed struct {
	tasks []*holding
	err   error
}

// opener opens the worker stream of a node.
type opener = func(context.Context, *grpc.ClientConn) (grpc.BidiStreamingClient[workerv1.WorkerEvent, workerv1.ServerEvent], error)

func newOverStream(r *run, server *remote.Remote, open opener) *overStream {
	t := &overStream{
		cfg: r.cfg, timing: r.timing, log: r.log, outage: &r.outage, held: &r.held, take: r.takeOff, giveBack: r.giveBack, run: r.stopping,
		readys: map[*link]int{}, drained: make(chan struct{}),
	}
	t.ready = &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: &workerv1.Ready{
		Commands: r.cfg.Commands, LeaseSeconds: wireInt32(r.cfg.LeaseSeconds), Count: wireInt32(r.cfg.BatchSize),
	}}}
	t.stream = remote.NewStream(r.wire, server, r.timing.silence, protocol{
		Kind: "worker", Open: open, Greeting: greeting, Final: final,
		Hello: func(token string) *workerv1.WorkerEvent {
			return &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: token, WorkerId: r.cfg.WorkerID}}}
		},
		Together: func(messages []*message, into []*workerv1.WorkerEvent) []*workerv1.WorkerEvent {
			return together(messages, t.alone.Load(), into)
		},
		Event: t.event, Attached: t.attached, Ended: t.ended, Refused: t.refused, Failed: t.outage.failed,
	})
	t.unhook = context.AfterFunc(r.stopping, t.noMore)
	return t
}

// noMore is called when the run is to stop. A place that waits for a task can be busy
// with the answers to its results then, and the server is to hand out no more tasks all
// the same. A place that comes to wait after this asks for none: see wait.
func (t *overStream) noMore() {
	t.Lock()
	waits := len(t.waiting) > 0
	t.Unlock()
	if waits {
		t.stopClaiming()
	}
}

func (t *overStream) claim(ctx context.Context) ([]*holding, error) { return t.claimWhile(ctx, nil) }

func (t *overStream) claimWhile(ctx context.Context, meanwhile func()) ([]*holding, error) {
	came, _ := t.claims.Get().(chan claimed)
	if came == nil {
		came = make(chan claimed, 1)
	}
	t.wait(came)
	if meanwhile != nil {
		// It is the owner's logger, at the least, that meanwhile can call, and that can end
		// the goroutine. Nobody waits at came then.
		returned := false
		defer func() {
			if !returned {
				t.left(came)
			}
		}()
		meanwhile()
		returned = true
	}
	select {
	case got := <-came:
		t.claims.Put(came) // no link has it any more
		return got.tasks, got.err
	case <-ctx.Done():
	}
	t.stopClaiming()
	select {
	case got := <-came:
		return got.tasks, got.err
	case <-t.drained:
	}
	select {
	case got := <-came: // it came with the last link
		return got.tasks, got.err
	default:
		return nil, nil
	}
}

// left takes a place away that waits for a task and whose goroutine is gone. The Ready
// that it has sent is one that has nobody waiting from now on, and the tasks that have
// come for it go back.
func (t *overStream) left(came chan claimed) {
	t.Lock()
	if i := slices.Index(t.waiting, came); i >= 0 {
		t.waiting = slices.Delete(t.waiting, i, i+1)
	}
	t.Unlock()
	select {
	case got := <-came:
		t.giveBack(got.tasks, noPlace)
	default:
	}
}

// wait makes a place wait for a task. It takes over a Ready that has nobody waiting, if
// there is one: a late task of an earlier link leaves one behind. Once the run is to stop
// it asks for none: the place may not look at what comes for some time.
func (t *overStream) wait(came chan claimed) {
	t.Lock()
	defer t.Unlock()
	t.waiting = append(t.waiting, came)
	switch l := t.Current(); {
	case t.stopping, t.run.Err() != nil:
	case l == nil:
		t.Connect()
	case l == t.leaving: // the next link gets a Ready
	case t.readys[l] < len(t.waiting):
		t.askFor(l)
	}
}

// askFor sends one more Ready (locked).
func (t *overStream) askFor(l *link) {
	t.readys[l]++
	l.Post(t.ready)
}

// stopClaiming lets the server hand out no more tasks. The current link closes, and the
// next one gets no Ready. A link that gives no more tasks anyway stays for the reports.
func (t *overStream) stopClaiming() {
	t.Lock()
	defer t.Unlock()
	if t.stopping {
		return
	}
	t.stopping = true
	if l := t.Current(); l != nil && l != t.leaving {
		t.Detach(l, t.timing.farewell)
	}
	t.checkDrained()
}

// checkDrained is called when a link gives no more tasks, and when the claims stop
// (locked).
func (t *overStream) checkDrained() {
	if t.stopping && len(t.readys) == 0 && !isClosed(t.drained) {
		close(t.drained)
	}
}

func isClosed(c chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// attached sends a Ready for every place that waits (locked).
func (t *overStream) attached(l *link) {
	t.outage.excuse(time.Time{})
	t.outage.worked()
	if t.stopping || t.run.Err() != nil {
		return
	}
	for range t.waiting {
		t.askFor(l)
	}
}

// refused tells the places that the server does not accept the worker (locked).
func (t *overStream) refused(err error) {
	for _, came := range t.waiting {
		came <- claimed{err: err}
	}
	t.waiting = nil
}

// ended is called when a link has ended (locked).
func (t *overStream) ended(l *link) {
	delete(t.readys, l)
	if !t.stopping && len(t.waiting) > 0 {
		t.Connect()
	}
	t.checkDrained()
}

// event does what the server says on a link.
func (t *overStream) event(l *link, event *workerv1.ServerEvent) {
	switch e := event.Event.(type) {
	case *workerv1.ServerEvent_Task:
		t.assign(l, []*workerv1.Task{e.Task.GetTask()}, nil)
	case *workerv1.ServerEvent_TaskBatch:
		t.assign(l, e.TaskBatch.GetTasks(), nil)
	case *workerv1.ServerEvent_ReadyRefused:
		t.assign(l, nil, remote.WhyNot(false, e.ReadyRefused.GetRefusal()))
	case *workerv1.ServerEvent_TaskCancel:
		t.held.cancel(e.TaskCancel.GetTaskId(), e.TaskCancel.GetReason())
	case *workerv1.ServerEvent_Drain:
		t.drain(l, e.Drain.GetLeaderAddr(), time.Duration(e.Drain.GetGraceSeconds())*time.Second)
	case *workerv1.ServerEvent_Error:
		t.failed(l, e.Error)
	default:
		if !t.acknowledged(l, event) {
			// A later release can have events that this one does not know.
			t.log.Debug("workerclient: an unknown event of the server", "addr", l.Node)
		}
	}
}

// succession is how long it can take, after the streams of a node that stops have ended,
// until the worker is at the next leader. The node has 15 seconds for the rest of its stop.
// If it could not hand its shards over in that time, the others elect a leader, within
// about 5 seconds. The worker looks for that one every remote.LongestPause, which is 5
// seconds as well. The rest is for connections that take their time.
const succession = 30 * time.Second

// drain is called when the node of a link gives the worker no more tasks, because it stops
// or has left its cluster. When another node leads already, the worker goes there with its
// tasks.
//
// Otherwise the node leads until its last stream has ended, which it waits for no longer
// than grace. Until then no other node renews a lease or stores a result. So the worker
// leaves at once when its leases last for longer than that: a handler that takes long does
// not hold up everybody else, and its result goes to the next leader. When a lease is too
// short for that, the worker stays, renews and reports here, and leaves once the leases
// last or it holds no task any more.
func (t *overStream) drain(l *link, leader string, grace time.Duration) {
	t.Lock()
	current := l == t.Current()
	if current {
		t.leaving = l
	}
	delete(t.readys, l) // no task comes after a Drain
	t.checkDrained()
	t.Unlock()
	switch {
	case !current: // the worker has left it already
		return
	case leader != "":
		t.MoveOn(l, leader, false)
		return
	}
	until := time.Now().Add(grace + succession)
	t.log.Info("workerclient: the node stops, the worker goes on with the next leader", "addr", l.Node, "within", grace+succession)
	t.outage.excuse(until)
	t.held.renewFor(until)
	t.Go(func() {
		look := time.NewTicker(100 * time.Millisecond)
		defer look.Stop()
		for !t.canLeave(until) {
			select {
			case <-look.C:
			case <-l.Over():
				return // and the worker goes on as after every link that has ended
			}
		}
		t.MoveOn(l, "", false)
	})
}

// canLeave reports whether the worker can do without a leader until then. When it stops
// itself, it may not have the time to wait for the next one with its last results.
func (t *overStream) canLeave(until time.Time) bool {
	return t.run.Err() == nil && t.held.keptUntil(until)
}

// failed takes note of a failure that is not the answer to a message.
func (t *overStream) failed(l *link, e *workerv1.ServerError) {
	err := remote.WhyNot(false, e.GetRefusal())
	if errors.Is(err, domain.ErrNotLeader) {
		t.MoveOn(l, e.GetLeaderAddr(), true)
		return
	}
	t.log.Warn("workerclient: the server reports a failure", "addr", l.Node, "err", err)
}

// assign finds a place for the tasks with which the server answers a Ready. When none
// waits, they go back. The worker holds them from now on, before it hears what the server
// says next.
//
// They go back as well once the run is to stop, and at once: the place that would get them
// may wait for the answers to its results, and would only give them back after that.
func (t *overStream) assign(l *link, tasks []*workerv1.Task, err error) {
	got := claimed{tasks: t.take(tasks), err: err}
	switch stopped := t.run.Err() != nil && err == nil; {
	case t.answered(l, got, !stopped):
	case stopped:
		t.giveBack(got.tasks, notBegun)
	default:
		t.giveBack(got.tasks, noPlace)
	}
}

// answered takes note of the answer to a Ready and, if it is to, hands it to the place
// that has waited longest. It reports whether it has done so, which takes a place that
// waits. It does not matter which one it is: the Readys of a worker are all the same.
// Once drained is closed, the places have gone.
func (t *overStream) answered(l *link, got claimed, hand bool) bool {
	t.Lock()
	defer t.Unlock()
	if n, asked := t.readys[l]; asked {
		t.readys[l] = n - 1
	}
	if !hand || len(t.waiting) == 0 || isClosed(t.drained) {
		return false
	}
	t.waiting[0] <- got
	t.waiting = t.waiting[1:]
	return true
}

// call sends a message about a task and returns the answer.
func (t *overStream) call(ctx context.Context, m *message) (ack, error) {
	a, err := t.Call(ctx, m)
	if err != nil {
		return nil, err
	}
	return a, remote.WhyNot(a.GetOk(), a.GetRefusal())
}

func (t *overStream) renew(ctx context.Context, taskID string, seconds int) (renewal, error) {
	a, err := t.call(ctx, &message{Key: key{aboutLease, taskID}, Body: &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Heartbeat{
		Heartbeat: &workerv1.Heartbeat{TaskId: taskID, ExtendSeconds: wireInt32(seconds)},
	}}})
	said := renewal{asked: asked(a)}
	if beat, is := a.(*workerv1.HeartbeatAck); is {
		said.until = timeOf(beat.GetLeaseUntil())
	}
	return said, err
}

func (t *overStream) report(ctx context.Context, taskID string, value []byte) (bool, error) {
	a, err := t.call(ctx, &message{Key: key{aboutProgress, taskID}, Body: &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Progress{
		Progress: &workerv1.Progress{TaskId: taskID, Value: value},
	}}})
	return asked(a), err
}

// asked reports whether an ack says that somebody has asked to cancel the task.
func asked(a ack) bool {
	of, can := a.(interface{ GetCancelRequested() bool })
	return can && of.GetCancelRequested()
}

// gathered is what the server was told about several tasks at once, and what it has
// answered so far. One goroutine at a time looks at it.
type gathered struct {
	batch remote.Batch[workerv1.WorkerEvent, workerv1.ServerEvent, key, ack]
	// began is when it was told.
	began time.Time
	// index has the ending that each message of the batch is about.
	index []int
	// answers has what the server said about each ending, in their order: nil when it has
	// taken it. apart says that the answer can be about the other results that went out
	// with this one, so that the server is to be told of it again, by itself.
	answers []error
	apart   []bool
	// due are the endings that can be concluded, because their answers are there or they
	// need none, and next is the first of them that nobody has taken yet. open counts the
	// endings whose answers have not come.
	due  []int
	next int
	open int
}

func (t *overStream) tell(told *gathered, ended []*ending, now time.Time) {
	told.began, told.next = now, 0
	told.index, told.answers, told.apart, told.due = told.index[:0], told.answers[:0], told.apart[:0], told.due[:0]
	told.batch.Messages = told.batch.Messages[:0]
	// What is sent is not used again: it is in one piece, and that is all.
	wires := make([]wire, len(ended))
	for i, e := range ended {
		told.answers, told.apart = append(told.answers, nil), append(told.apart, false)
		if e.silent {
			told.due = append(told.due, i)
			continue
		}
		told.batch.Messages, told.index = append(told.batch.Messages, wires[i].of(e)), append(told.index, i)
	}
	told.open = len(told.index)
	t.Send(&told.batch)
}

func (t *overStream) heard(ctx context.Context, told *gathered) {
	replied := t.Wait(ctx, &told.batch)
	slices.Sort(replied) // those that were answered together are due in the order of their claim
	for _, at := range replied {
		m, i := told.batch.Messages[at], told.index[at]
		if told.answers[i] = answerOf(m); m.InBatch && notTogether(told.answers[i]) {
			t.alone.Store(true)
			told.apart[i] = true
		}
		told.due = append(told.due, i)
	}
	told.open -= len(replied)
}

// answerOf returns what the server has said to a message of a batch that was waited for.
func answerOf(m *message) error {
	a, err := m.Answer()
	if err != nil {
		return err
	}
	return remote.WhyNot(a.GetOk(), a.GetRefusal())
}

// notTogether reports whether the refusal of a result that went out with others can be
// about that and not about the result: the server bounds how many come together, and
// their size.
func notTogether(err error) bool {
	return isOneOf(err, domain.ErrInvalidRequest, domain.ErrPayloadTooLarge)
}

// wire is the message of one ending, with what a result needs in the same piece of memory.
type wire struct {
	message message
	event   workerv1.WorkerEvent
	is      workerv1.WorkerEvent_Result
	result  workerv1.Result
}

// of makes w the message of an ending as its handler has left it: its texts are UTF-8,
// because the task ID has come from the server and shortened has seen the reason.
func (w *wire) of(e *ending) *message {
	id := e.of.task.ID
	w.message.Key, w.message.Sound = key{aboutSettling, id}, true
	status, ends := statuses[e.tell.kind]
	if !ends {
		w.message.Body = endingOnStream(id, e.tell)
		return &w.message
	}
	w.result.TaskId, w.result.Status, w.result.ResultJson, w.result.Error = id, string(status), e.tell.body, e.tell.reason
	w.is.Result, w.event.Event, w.message.Body = &w.result, &w.is, &w.event
	return &w.message
}

func (t *overStream) settle(ctx context.Context, taskID string, o outcome) error {
	m := &message{Key: key{aboutSettling, taskID}, Body: endingOnStream(taskID, o)}
	_, err := t.call(ctx, m)
	if m.InBatch && notTogether(err) {
		t.alone.Store(true)
		_, err = t.call(ctx, &message{Key: m.Key, Body: m.Body})
	}
	return err
}

func endingOnStream(taskID string, o outcome) *workerv1.WorkerEvent {
	event := &workerv1.WorkerEvent{}
	switch status, ends := statuses[o.kind]; {
	case ends:
		event.Event = &workerv1.WorkerEvent_Result{Result: &workerv1.Result{TaskId: taskID, Status: string(status), ResultJson: o.body, Error: o.reason}}
	case o.kind == resultDeferred:
		event.Event = &workerv1.WorkerEvent_Defer{Defer: &workerv1.Defer{TaskId: taskID, DelaySeconds: wireInt32(o.delaySeconds), Reason: o.reason}}
	default:
		event.Event = &workerv1.WorkerEvent_Nack{Nack: &workerv1.Nack{
			TaskId: taskID, DelaySeconds: wireInt32(o.delaySeconds), Reason: o.reason, Backoff: o.kind == resultNackedWithBackoff,
		}}
	}
	return event
}

// reason returns nothing: a TaskCancel has the reason, and an ack has not.
func (t *overStream) reason(context.Context, string) string { return "" }

func (t *overStream) close() {
	t.unhook()
	t.Close()
}

func claimedOnStream(p *workerv1.Task) time.Time {
	if at := p.GetClaimedAt(); at != nil {
		return at.AsTime()
	}
	return timeOf(p.GetUpdatedAt())
}

// leaseText returns the end of the lease of a task as HTTP has it, or nothing when it has
// none.
func leaseText(p *workerv1.Task) string {
	if until := p.GetLeaseUntil(); until != nil {
		return until.AsTime().Format(time.RFC3339Nano)
	}
	return ""
}

func timeOf(t *timestamppb.Timestamp) time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.AsTime()
}

// taskOnStream returns the task that the stream has assigned, but for its LeaseUntil.
func taskOnStream(p *workerv1.Task) Task {
	task := Task{
		ID:               p.GetId(),
		Command:          p.GetCommand(),
		Payload:          p.GetPayload(),
		Priority:         int(p.GetPriority()),
		Attempts:         int(p.GetAttempts()),
		MaxAttempts:      int(p.GetMaxAttempts()),
		Deferrals:        int(p.GetDeferrals()),
		MaxDeferrals:     int(p.GetMaxDeferrals()),
		TenantID:         p.GetTenantId(),
		Webhook:          p.GetWebhook(),
		CreatedAt:        timeOf(p.GetCreatedAt()),
		Metadata:         p.GetMetadata(),
		TraceParent:      p.GetTraceParent(),
		TraceState:       p.GetTraceState(),
		ConcurrencyKey:   p.GetConcurrencyKey(),
		ConcurrencyLimit: int(p.GetConcurrencyLimit()),
		MessageID:        p.GetMessageId(),
		Subscription:     p.GetSubscription(),
	}
	if at := p.GetExpiresAt(); at != nil {
		deadline := at.AsTime()
		task.ExpiresAt = &deadline
	}
	if origin := p.GetDeadLetter(); origin != nil {
		task.DeadLetter = &DeadLetter{
			SourceCommand: origin.GetSourceCommand(),
			TaskID:        origin.GetTaskId(),
			Attempts:      int(origin.GetAttempts()),
			Error:         origin.GetError(),
			FailedAt:      timeOf(origin.GetFailedAt()),
			Path:          origin.GetPath(),
		}
	}
	return task
}
