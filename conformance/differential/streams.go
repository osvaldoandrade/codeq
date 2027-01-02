package differential

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/osvaldoandrade/codeq/pkg/producerclient"
	"github.com/osvaldoandrade/codeq/pkg/workerclient"
)

// On servers of the profile streamed the steps of producers and workers go over the gRPC
// streams, through the Go clients as everybody has them. The sequence does not say so: a step
// is the same request as over HTTP, and becomes the call of a client that does the same. What
// no client would send, such as a body that is no JSON, goes over HTTP as before.

// clients are the Go clients of a run that are connected with one server.
type clients struct {
	run    *run
	server *server
	// producers are by their name in cast, and shifts in the order of their claims.
	producers map[string]*producerclient.Client
	shifts    []*shift
}

// connect makes the clients of a run. None of them opens a stream before it has something to do.
func (r *run) connect() {
	if !r.pair.profile.streams {
		return
	}
	for _, s := range sides {
		r.clients[s] = &clients{run: r, server: r.pair.servers[s], producers: map[string]*producerclient.Client{}}
	}
}

func (r *run) disconnect() {
	for _, c := range r.clients {
		c.close()
	}
}

// close ends the clients without waiting for the tasks that they have.
func (c *clients) close() {
	if c == nil {
		return
	}
	for _, p := range c.producers {
		_ = p.Close()
	}
	for _, s := range c.shifts {
		for _, h := range s.tasks {
			if !h.ended {
				h.ending <- workerclient.Result{} // nobody hears of it any more
			}
		}
		_ = s.client.Close()
	}
}

// call is a step that a client does. What it returns is compared as JSON.
type call func(ctx context.Context) (any, error)

// overStreams sends a step through the clients, and reports false if they have no call for it.
func (r *run) overStreams(ctx context.Context, op *Op, requests [2]*request) (answers [2]*answer, sent bool, err error) {
	if r.clients[judge] == nil || len(op.Header) > 0 || op.Do != "" {
		return answers, false, nil
	}
	var calls [2]call
	for _, s := range sides {
		if calls[s] = r.clients[s].callFor(op, requests[s]); calls[s] == nil {
			return answers, false, nil
		}
	}
	if count := claimedAtOnce(op, requests[judge]); count > 0 { // there is a call for it
		if err := r.offerNothing(ctx, op, count); err != nil {
			return answers, false, err
		}
	}
	settle()
	r.pair.both(func(s side) { answers[s] = calls[s].answer(ctx) })
	r.outcome.Streamed++
	return answers, true, nil
}

// answer does the call and makes of it what the same request would have got over HTTP, as far
// as later steps look at it.
func (c call) answer(ctx context.Context) *answer {
	ctx, cancel := context.WithTimeout(ctx, patience)
	defer cancel()
	a := &answer{begin: time.Now(), header: http.Header{}, status: http.StatusOK}
	got, err := c(ctx)
	a.end = time.Now()
	switch {
	case ctx.Err() != nil:
		a.failure = errors.Join(ctx.Err(), err)
		return a
	case err != nil:
		a.status, got = http.StatusBadRequest, map[string]any{"error": err.Error(), "got": got}
	}
	a.body, a.failure = json.Marshal(got)
	return a
}

// callFor returns the call that does what a request says, or nil.
func (c *clients) callFor(op *Op, r *request) call {
	path, id := strings.TrimPrefix(op.Route(), "POST "+base), pathID(r.path)
	switch op.As {
	case worker, second, foreign: // narrow may not claim what offerNothing has
		if strings.HasPrefix(path, claimPath) {
			if c.run.pair.profile.shards > 1 {
				return nil
			}
			return c.claimCall(op, r)
		}
		return c.reportCall(op.As, path, id, r.body)
	case producer, admin, stranger:
		return c.produceCall(op.As, path, id, r.body)
	default:
		return nil
	}
}

func (c *clients) produceCall(as, path, id, body string) call {
	switch path {
	case tasksPath:
		return c.createCall(as, body)
	case tasksPath + "/batch":
		return c.batchCall(as, body)
	case "/topics/{topicName}/publish":
		return c.publishCall(as, id, body)
	case "/tasks/{id}/cancel":
		return c.cancelCall(as, id, body)
	default:
		return nil
	}
}

// pathID returns the name in the middle of a path.
func pathID(path string) string {
	parts := strings.Split(strings.TrimPrefix(path, base+"/"), "/")
	if len(parts) < 2 || strings.ContainsAny(parts[1], "%?") {
		return ""
	}
	return parts[1]
}

// strictly reads a body into v, and reports false if v has no room for something in it.
func strictly(body string, v any) bool {
	decoder := json.NewDecoder(strings.NewReader(body))
	decoder.DisallowUnknownFields()
	return decoder.Decode(v) == nil && strings.TrimSpace(body[decoder.InputOffset():]) == ""
}

// silent is the log of the clients. What they have to say is in the answers as well.
var silent = slog.New(slog.DiscardHandler)

func (c *clients) token(name string) (string, error) {
	token, err := c.run.pair.issuer.token(name, c.run.name, time.Now())
	return strings.TrimPrefix(token, "Bearer "), err
}

func (c *clients) producer(name string) (*producerclient.Client, error) {
	if c.producers[name] == nil {
		token, err := c.token(name)
		if err != nil {
			return nil, err
		}
		if c.producers[name], err = producerclient.New(producerclient.Config{Addr: c.server.node.Producer, Token: token, Insecure: true, Logger: silent}); err != nil {
			return nil, err
		}
	}
	return c.producers[name], nil
}

// createBody has the names of the HTTP API for the fields of a create.
type createBody struct {
	Command, Webhook                                         string
	Payload                                                  json.RawMessage
	Priority, MaxAttempts, MaxDeferrals, DelaySeconds        int
	RunAt, ExpiresAt                                         time.Time
	TaskID, IdempotencyKey, DeduplicationKey, ConcurrencyKey string
	ConcurrencyLimit                                         int
	Metadata                                                 map[string]string
	TraceParent, TraceState                                  string
}

func (b *createBody) request() producerclient.CreateRequest {
	return producerclient.CreateRequest{
		Command: b.Command, Webhook: b.Webhook, Payload: b.Payload, Priority: b.Priority, MaxAttempts: b.MaxAttempts,
		MaxDeferrals: b.MaxDeferrals, DelaySeconds: b.DelaySeconds, RunAt: b.RunAt, ExpiresAt: b.ExpiresAt,
		TaskID: b.TaskID, IdempotencyKey: b.IdempotencyKey, DeduplicationKey: b.DeduplicationKey, ConcurrencyKey: b.ConcurrencyKey,
		ConcurrencyLimit: b.ConcurrencyLimit, Metadata: b.Metadata, TraceParent: b.TraceParent, TraceState: b.TraceState,
	}
}

// sendable reports whether a client would send it. It has an opinion on the payload itself.
func (b *createBody) sendable() bool {
	return len(b.Payload) > 0 && !bytes.Equal(b.Payload, []byte(null))
}

func (c *clients) createCall(as, body string) call {
	var b createBody
	if !strictly(body, &b) || !b.sendable() {
		return nil
	}
	return func(ctx context.Context) (any, error) {
		p, err := c.producer(as)
		if err != nil {
			return nil, err
		}
		id, err := p.Produce(ctx, b.request())
		return map[string]string{"id": id}, err
	}
}

func (c *clients) batchCall(as, body string) call {
	var b struct{ Tasks []createBody }
	if !strictly(body, &b) || slices.ContainsFunc(b.Tasks, func(one createBody) bool { return !one.sendable() }) {
		return nil
	}
	return func(ctx context.Context) (any, error) {
		p, err := c.producer(as)
		if err != nil {
			return nil, err
		}
		creates := make([]producerclient.CreateRequest, len(b.Tasks))
		for i := range creates {
			creates[i] = b.Tasks[i].request()
		}
		all, err := p.ProduceBatch(ctx, creates)
		type result struct {
			Task  map[string]string `json:"task"`
			Error string            `json:"error"`
		}
		results := make([]result, len(all))
		for i, one := range all {
			results[i].Task = map[string]string{"id": one.TaskID}
			if one.Err != nil {
				results[i].Error = one.Err.Error()
			}
		}
		// The error says what the results say as well, and a batch with one is no failure.
		return map[string]any{"results": results, "says": fmt.Sprint(err)}, nil
	}
}

func (c *clients) publishCall(as, topic, body string) call {
	var b struct {
		createBody
		MessageID string
	}
	if topic == "" || !strictly(body, &b) || !b.sendable() || b.Command+b.TaskID+b.IdempotencyKey+b.DeduplicationKey != "" || !b.ExpiresAt.IsZero() {
		return nil
	}
	return func(ctx context.Context) (any, error) {
		p, err := c.producer(as)
		if err != nil {
			return nil, err
		}
		return p.Publish(ctx, producerclient.PublishRequest{
			Topic: topic, MessageID: b.MessageID, Payload: b.Payload, Metadata: b.Metadata, Priority: b.Priority, Webhook: b.Webhook,
			MaxAttempts: b.MaxAttempts, ConcurrencyKey: b.ConcurrencyKey, ConcurrencyLimit: b.ConcurrencyLimit, MaxDeferrals: b.MaxDeferrals,
			RunAt: b.RunAt, DelaySeconds: b.DelaySeconds, TraceParent: b.TraceParent, TraceState: b.TraceState,
		})
	}
}

func (c *clients) cancelCall(as, id, body string) call {
	var b struct{ Reason string }
	if id == "" || body != "" && !strictly(body, &b) {
		return nil
	}
	return func(ctx context.Context) (any, error) {
		p, err := c.producer(as)
		if err != nil {
			return nil, err
		}
		status, err := p.Cancel(ctx, id, b.Reason)
		return map[string]string{statusField: string(status)}, err
	}
}

// byPlace sorts the tasks of a claim. Its places ask at the same time, so chance decides which
// of them gets which task.
func byPlace(a, b *handled) int {
	return cmp.Or(
		cmp.Compare(b.task.Priority, a.task.Priority), strings.Compare(a.task.Command, b.task.Command),
		a.task.CreatedAt.Compare(b.task.CreatedAt), strings.Compare(a.task.ID, b.task.ID))
}
