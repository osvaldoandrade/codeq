package workerclient

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/internal/remote"
)

const (
	tasksPath = "/v1/codeq/tasks"
	// workerHeader has the name of the worker. Its leases belong to that name inside
	// the tenant of its token.
	workerHeader = "X-Worker-Id"

	// longPoll is how long the server holds a claim that finds no task.
	longPoll = 30 * time.Second
	// claimTime is what a server needs to answer a claim for which it has a task.
	claimTime = 500 * time.Millisecond
	// reasonTimeout is how long the client tries to learn the reason of a cancel. Its
	// handler waits for that.
	reasonTimeout = 2 * time.Second
)

// overHTTP is the transport of a worker without a stream.
type overHTTP struct {
	api      *remote.HTTP
	log      *slog.Logger
	workerID string
	take     func([]delivery) []*holding
	// one and many are the bodies of the claims for one task and for a batch. many is
	// nil without a batch size.
	one, many []byte
	unnamed   sync.Once
}

func newOverHTTP(r *run, server *remote.Remote) *overHTTP {
	cfg := r.cfg
	t := &overHTTP{
		api:      server.HTTP(http.Header{workerHeader: {cfg.WorkerID}}),
		log:      server.Logger,
		workerID: cfg.WorkerID,
		take:     r.take,
		one:      encoded(claimBody{Commands: cfg.Commands, LeaseSeconds: cfg.LeaseSeconds, WaitSeconds: int(longPoll / time.Second)}),
	}
	if cfg.BatchSize > 1 {
		t.many = encoded(claimBody{Commands: cfg.Commands, LeaseSeconds: cfg.LeaseSeconds, WaitSeconds: int(longPoll / time.Second), Count: cfg.BatchSize})
	}
	return t
}

// The bodies that the worker sends.
type (
	claimBody struct {
		Commands     []string `json:"commands,omitempty"`
		LeaseSeconds int      `json:"leaseSeconds,omitempty"`
		WaitSeconds  int      `json:"waitSeconds,omitempty"`
		Count        int      `json:"count,omitempty"`
	}
	heartbeatBody struct {
		ExtendSeconds int `json:"extendSeconds"`
	}
	progressBody struct {
		Progress json.RawMessage `json:"progress"`
	}
	resultBody struct {
		Status domain.TaskStatus `json:"status"`
		Result json.RawMessage   `json:"result,omitempty"`
		Error  string            `json:"error,omitempty"`
	}
	returnBody struct {
		DelaySeconds int    `json:"delaySeconds"`
		Reason       string `json:"reason,omitempty"`
		Backoff      bool   `json:"backoff,omitempty"`
	}
)

// encoded returns the JSON of one of the bodies above. They hold nothing that has none.
func encoded(body any) []byte {
	out, _ := json.Marshal(body)
	return out
}

func (t *overHTTP) claim(ctx context.Context) ([]*holding, error) {
	if t.many != nil {
		began := time.Now()
		var batch struct{ Tasks []*domain.Task }
		_, err := t.ask(ctx, "/claim/batch", t.many, &batch)
		if len(batch.Tasks) > 0 || err != nil || ctx.Err() != nil || time.Since(began) > soon {
			return t.taken(batch.Tasks), err
		}
		// A server before v0.8.0 does not wait for a batch, but it does for one task. The
		// next claim is for a batch again.
	}
	task := &domain.Task{}
	if came, err := t.ask(ctx, "/claim", t.one, task); !came || err != nil {
		return nil, err
	}
	return t.taken([]*domain.Task{task}), nil
}

// ask sends one claim and reads the answer into v, if there is one with tasks. When ctx
// ends, a claim that is under way for longer than claimTime waits for a task and ends
// too. A younger one may have got one already, which would stay hidden until its lease
// was over.
func (t *overHTTP) ask(ctx context.Context, route string, body []byte, v any) (came bool, err error) {
	began := time.Now()
	request, cut := context.WithCancel(context.WithoutCancel(ctx))
	defer cut()
	defer context.AfterFunc(ctx, func() { time.AfterFunc(claimTime-time.Since(began), cut) })()
	answer, err := t.api.Try(request, remote.Request{Method: http.MethodPost, Path: tasksPath + route, Body: body, Wait: longPoll})
	if err != nil || answer.Status == http.StatusNoContent {
		return false, err
	}
	return true, answer.Decode(v)
}

// taken makes the tasks of an answer those of the worker.
func (t *overHTTP) taken(claimed []*domain.Task) []*holding {
	got := make([]delivery, len(claimed))
	for i, task := range claimed {
		t.checkName(task.WorkerID)
		until, _ := time.Parse(time.RFC3339, task.LeaseUntil)
		got[i] = deliveryOf(taskOf(task), claimedAt(task), until)
	}
	return t.take(got)
}

func claimedAt(t *domain.Task) time.Time {
	if t.ClaimedAt != nil {
		return *t.ClaimedAt
	}
	return t.UpdatedAt
}

// checkName warns when the server has the worker under another name: it is older than
// v0.8.0, or the token allows no name.
func (t *overHTTP) checkName(holder string) {
	if holder != t.workerID {
		t.unnamed.Do(func() {
			t.log.Warn("workerclient: the server does not use the name of this worker: processes whose tokens have the same subject are one worker for it, and may work on the same task",
				"workerId", t.workerID, "holder", holder)
		})
	}
}

// post sends what a holder of a lease has to say about its task.
func (t *overHTTP) post(ctx context.Context, taskID, route string, body any) (*remote.Answer, error) {
	return t.api.Try(ctx, remote.Request{Method: http.MethodPost, Path: tasksPath + "/" + url.PathEscape(taskID) + route, Body: encoded(body)})
}

// ofLease reads the answer to a heartbeat or to a progress. The one to a progress does not
// say when the lease ends.
func ofLease(answer *remote.Answer, err error) (renewal, error) {
	if err != nil {
		return renewal{}, err
	}
	var lease struct {
		LeaseUntil      time.Time `json:"leaseUntil"`
		CancelRequested bool      `json:"cancelRequested"`
	}
	err = answer.Decode(&lease)
	return renewal{until: lease.LeaseUntil, asked: lease.CancelRequested}, err
}

func (t *overHTTP) renew(ctx context.Context, taskID string, seconds int) (renewal, error) {
	return ofLease(t.post(ctx, taskID, "/heartbeat", heartbeatBody{ExtendSeconds: seconds}))
}

func (t *overHTTP) report(ctx context.Context, taskID string, value []byte) (bool, error) {
	said, err := ofLease(t.post(ctx, taskID, "/progress", progressBody{Progress: value}))
	return said.asked, err
}

// statuses are those of the outcomes that end a task. The others give it back.
var statuses = map[resultKind]domain.TaskStatus{
	resultCompleted: domain.StatusCompleted,
	resultFailed:    domain.StatusFailed,
	resultCancelled: domain.StatusCancelled,
}

func (t *overHTTP) settle(ctx context.Context, taskID string, o outcome) error {
	var err error
	switch status, ends := statuses[o.kind]; {
	case ends:
		_, err = t.post(ctx, taskID, "/result", resultBody{Status: status, Result: o.body, Error: o.reason})
	case o.kind == resultDeferred:
		_, err = t.post(ctx, taskID, "/defer", returnBody{DelaySeconds: o.delaySeconds, Reason: o.reason})
	default:
		_, err = t.post(ctx, taskID, "/nack", returnBody{
			DelaySeconds: o.delaySeconds, Reason: o.reason, Backoff: o.kind == resultNackedWithBackoff,
		})
	}
	return err
}

func (t *overHTTP) reason(ctx context.Context, taskID string) string {
	ctx, cancel := context.WithTimeout(ctx, reasonTimeout)
	defer cancel()
	answer, err := t.api.Try(ctx, remote.Request{Method: http.MethodGet, Path: tasksPath + "/" + url.PathEscape(taskID)})
	var task domain.Task
	if err != nil || answer.Decode(&task) != nil {
		return ""
	}
	return task.CancelReason
}

// close does nothing: the connections belong to the client.
func (t *overHTTP) close() {}
