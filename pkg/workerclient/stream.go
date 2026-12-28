package workerclient

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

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
	ready  *workerv1.Ready
	// alone says that the server has refused results that came together.
	alone atomic.Bool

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
}

// claimed is the answer to a Ready.
type claimed struct {
	tasks []delivery
	err   error
}

func newOverStream(r *run, server *remote.Remote) *overStream {
	t := &overStream{
		cfg: r.cfg, timing: r.timing, log: r.log, outage: &r.outage, held: &r.held,
		ready:  &workerv1.Ready{Commands: r.cfg.Commands, LeaseSeconds: wireInt32(r.cfg.LeaseSeconds), Count: wireInt32(r.cfg.BatchSize)},
		readys: map[*link]int{}, drained: make(chan struct{}),
	}
	t.stream = remote.NewStream(r.wire, server, r.timing.silence, protocol{
		Kind: "worker", Open: openStream, Greeting: greeting, Final: final,
		Hello: func(token string) *workerv1.WorkerEvent {
			return &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Hello{Hello: &workerv1.Hello{Token: token, WorkerId: r.cfg.WorkerID}}}
		},
		Together: func(messages []*message) []*workerv1.WorkerEvent { return together(messages, t.alone.Load()) },
		Event:    t.event, Attached: t.attached, Ended: t.ended, Refused: t.refused, Failed: t.outage.failed,
	})
	return t
}

func (t *overStream) claim(ctx context.Context) ([]delivery, error) {
	came := make(chan claimed, 1)
	t.wait(came)
	select {
	case got := <-came:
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

// wait makes a place wait for a task. It takes over a Ready that has nobody waiting, if
// there is one: a late task of an earlier link leaves one behind.
func (t *overStream) wait(came chan claimed) {
	t.Lock()
	defer t.Unlock()
	t.waiting = append(t.waiting, came)
	switch l := t.Current(); {
	case t.stopping:
	case l == nil:
		t.Connect()
	case t.readys[l] < len(t.waiting):
		t.askFor(l)
	}
}

// askFor sends one more Ready (locked).
func (t *overStream) askFor(l *link) {
	t.readys[l]++
	l.Post(&workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Ready{Ready: t.ready}})
}

// stopClaiming lets the server hand out no more tasks. The current link closes, and the
// next one gets no Ready.
func (t *overStream) stopClaiming() {
	t.Lock()
	defer t.Unlock()
	if t.stopping {
		return
	}
	t.stopping = true
	if l := t.Current(); l != nil {
		t.Detach(l, t.timing.farewell)
	}
	t.checkDrained()
}

// checkDrained is called when a link has ended or the claims stop (locked).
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
	t.outage.worked()
	if t.stopping {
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
		t.MoveOn(l, e.Drain.GetLeaderAddr(), false)
	case *workerv1.ServerEvent_Error:
		t.failed(l, e.Error)
	default:
		if !acknowledged(l, event) {
			// A later release can have events that this one does not know.
			t.log.Debug("workerclient: an unknown event of the server", "addr", l.Node)
		}
	}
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

// assign hands the answer to a Ready to the place that has waited longest. It does not
// matter which one it is: the Readys of a worker are all the same. When none waits, a task
// goes back at once.
func (t *overStream) assign(l *link, tasks []*workerv1.Task, err error) {
	got := claimed{err: err}
	for _, task := range tasks {
		got.tasks = append(got.tasks, delivery{task: taskOnStream(task), lease: leaseOf(leaseText(task), claimedOnStream(task))})
	}
	t.Lock()
	defer t.Unlock()
	t.readys[l]--
	if len(t.waiting) > 0 {
		t.waiting[0] <- got
		t.waiting = t.waiting[1:]
		return
	}
	for _, d := range got.tasks {
		t.Go(func() {
			if err := t.settle(t.Life(), d.task.ID, outcome{kind: resultDeferred, reason: "the worker had no place for it any more"}); err != nil {
				t.log.Debug("workerclient: a task comes back when its lease is over", "taskId", d.task.ID, "err", err)
			}
		})
	}
}

// call sends a message about a task and returns the answer.
func (t *overStream) call(ctx context.Context, m *message) (ack, error) {
	a, err := t.Call(ctx, m)
	if err != nil {
		return nil, err
	}
	return a, remote.WhyNot(a.GetOk(), a.GetRefusal())
}

func (t *overStream) renew(ctx context.Context, taskID string, seconds int) (bool, error) {
	a, err := t.call(ctx, &message{Key: key{aboutLease, taskID}, Body: &workerv1.WorkerEvent{Event: &workerv1.WorkerEvent_Heartbeat{
		Heartbeat: &workerv1.Heartbeat{TaskId: taskID, ExtendSeconds: wireInt32(seconds)},
	}}})
	return asked(a), err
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

func (t *overStream) settle(ctx context.Context, taskID string, o outcome) error {
	m := &message{Key: key{aboutSettling, taskID}, Body: endingOnStream(taskID, o)}
	_, err := t.call(ctx, m)
	if m.InBatch && isOneOf(err, domain.ErrInvalidRequest, domain.ErrPayloadTooLarge) {
		// This can be about the batch and not about this result: the server bounds how many
		// come together, and their size.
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

func (t *overStream) close() { t.Close() }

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

// taskOnStream returns the task that the stream has assigned.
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
		LeaseUntil:       leaseText(p),
		CreatedAt:        timeOf(p.GetCreatedAt()),
		Metadata:         p.GetMetadata(),
		TraceParent:      p.GetTraceParent(),
		TraceState:       p.GetTraceState(),
		ConcurrencyKey:   p.GetConcurrencyKey(),
		ConcurrencyLimit: int(p.GetConcurrencyLimit()),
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
