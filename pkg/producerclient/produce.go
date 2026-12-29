package producerclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/internal/remote"
)

// CreateRequest describes a task. Command is required.
type CreateRequest struct {
	Command string
	// Payload is the JSON value that the handler gets. Empty means {}, and null is
	// refused.
	Payload  []byte
	Priority int
	// Webhook is the URL that gets the result of the task.
	Webhook string
	// MaxAttempts is how many times the task is delivered at most. 0 means what the
	// topic or the server says.
	MaxAttempts int
	// MaxDeferrals bounds how often the task may be given back unused before that
	// counts as a delivery. 0 means the default of the server.
	MaxDeferrals int

	// RunAt and DelaySeconds say when the task can be claimed: at a time, or that
	// long after its creation. Set at most one. Without either it is at once.
	RunAt        time.Time
	DelaySeconds int
	// ExpiresAt is the absolute deadline of the task. Only a topic with such
	// deadlines takes one. Nothing is left of such a task once it is done, so a
	// create that is sent again after that makes a second one.
	ExpiresAt time.Time

	// TaskID is the ID of the task. The client chooses one when the request has no
	// key either. A create with the ID of a task that the server has returns that task
	// and makes no other one. So with an ID of your own, such as the number of an
	// order, a create can be repeated, also by another process, for as long as the
	// server keeps the task: until it has finished, and then for the retention of its
	// topic. That is 24 hours by default, and longer for a dead letter.
	//
	// TaskID excludes the other three keys. With ConcurrencyKey only a server with
	// a single shard takes it.
	TaskID string
	// IdempotencyKey does the same, and for as long, for a producer that does not want
	// to choose the ID: a create with a key that was used returns the task of the first
	// one.
	IdempotencyKey string
	// DeduplicationKey collapses the create into a task with the same command and
	// key that still waits to be claimed. It is the one key under which a create
	// that is sent again can make a second task: when the answer to the first one
	// got lost and a worker has claimed that task in the meantime.
	DeduplicationKey string

	// ConcurrencyKey is what the task has in common with other tasks of the same
	// command, of which only ConcurrencyLimit are in progress at once. It does not
	// make a create safe to repeat, so add an IdempotencyKey if you want to repeat
	// one yourself. The other keys count within it.
	//
	// On a topic that is ordered the tasks of a key run one at a time, in the order
	// of their creation: that of a ProduceBatch, or that of calls of Produce of
	// which each waits for the one before.
	ConcurrencyKey string
	// ConcurrencyLimit is 1 to 10000. 0 means what the topic says, or 1.
	ConcurrencyLimit int

	// Metadata is stored with the task and returned to every reader and worker.
	// domain.ValidateMetadata checks its bounds, as the server does.
	Metadata map[string]string
	// TraceParent and TraceState are the W3C trace context the task belongs to,
	// spelled like the headers traceparent and tracestate. The handler and the
	// callback continue that trace. The client does not take them from the context
	// of the call, because whoever may read the task can read them.
	TraceParent string
	TraceState  string
}

// Produce creates a task and returns its ID, once the server has stored it.
//
// It returns an ID next to an error when the task may exist all the same: the
// context ended, or the client was closed, before the answer came. A create with
// this TaskID then makes sure of it and does not make a second task. The ID is empty
// when nothing was created, and also for a request with one of the other keys, whose
// ID only the server knows.
func (c *Client) Produce(ctx context.Context, req CreateRequest) (taskID string, err error) {
	r := newCreate(req)
	c.create(ctx, []*create{r})
	got := r.result()
	return got.TaskID, got.Err
}

// BatchResult is what became of one request of a ProduceBatch. TaskID and Err mean
// what Produce returns.
type BatchResult struct {
	TaskID string
	Err    error
}

// ProduceBatch creates several tasks with one request, in the order of reqs. The
// server writes them together, so this takes about as long as one Produce. A request
// that is refused does not stop the ones after it, unless the server refuses the
// batch: more creates than its limits.maxCreateBatch, 100 unless the operator changed
// it, or more payload than its limits.maxBodyBytes.
//
// The client sends a request again that no leader could take, but not behind a later
// one with the same ConcurrencyKey: that would change their order. It is left with its
// error.
//
// It always returns one result for each request, in their order. err is nil only
// when every task was created. Otherwise it wraps the first error of the results
// and says how many there are.
func (c *Client) ProduceBatch(ctx context.Context, reqs []CreateRequest) (results []BatchResult, err error) {
	all, creates := make([]create, len(reqs)), make([]*create, len(reqs))
	for i, req := range reqs {
		creates[i] = all[i].of(req)
	}
	c.create(ctx, slices.Clone(creates))
	results = make([]BatchResult, len(creates))
	failed, first := 0, 0
	for i, r := range creates {
		if results[i] = r.result(); results[i].Err == nil {
			continue
		}
		if failed++; failed == 1 {
			first = i
		}
	}
	if failed == 0 {
		return results, nil
	}
	return results, named(fmt.Errorf("%d of %d creates failed, first that of request %d: %w", failed, len(reqs), first, creates[first].failure()))
}

// create is a CreateRequest on its way to the server.
type create struct {
	CreateRequest

	// id is the ID of the task once the server has answered with it. err is why it has
	// not, or why the request was not sent.
	id  string
	err error
	// unclear says that the task may exist although the server has not said so.
	unclear bool
}

// newCreate returns the request as it is sent: with a payload, and so that it can be sent
// again.
func newCreate(req CreateRequest) *create { return new(create).of(req) }

// of makes r the create of a request.
func (r *create) of(req CreateRequest) *create {
	r.CreateRequest = req
	if len(r.Payload) == 0 {
		r.Payload = []byte("{}")
	}
	if r.err = r.check(); r.err != nil {
		return r
	}
	switch {
	case r.TaskID != "" || r.IdempotencyKey != "" || r.DeduplicationKey != "":
	case r.ConcurrencyKey != "":
		// A server with several shards keeps the tasks of a concurrency key together, and
		// looks for a task by its ID in the shard that the ID belongs to. It refuses a task
		// with both.
		r.IdempotencyKey = uuid.NewString()
	default:
		r.TaskID = uuid.NewString()
	}
	return r
}

// check refuses what would not reach the server as it is.
func (r *create) check() error {
	return sendable(r.Payload, r.Metadata,
		field{"command", r.Command}, field{"webhook", r.Webhook}, field{"task ID", r.TaskID},
		field{"idempotency key", r.IdempotencyKey}, field{"deduplication key", r.DeduplicationKey}, field{"concurrency key", r.ConcurrencyKey},
		field{"trace parent", r.TraceParent}, field{"trace state", r.TraceState})
}

// field is a text of a request.
type field struct{ name, text string }

// sendable returns why these parts of a request would not reach the server as they are.
// Everything else is for the server to judge.
func sendable(payload []byte, metadata map[string]string, texts ...field) error {
	if !json.Valid(payload) {
		return domain.ErrInvalidRequest.Withf("the payload is not JSON")
	}
	if string(bytes.TrimSpace(payload)) == "null" {
		return domain.ErrInvalidRequest.Withf("the payload is null")
	}
	for _, f := range texts {
		if !utf8.ValidString(f.text) {
			return domain.ErrInvalidRequest.Withf("the %s is not UTF-8", f.name)
		}
	}
	for key, value := range metadata {
		if !utf8.ValidString(key) || !utf8.ValidString(value) {
			return domain.ErrInvalidRequest.Withf("the metadata %q is not UTF-8", key)
		}
	}
	return nil
}

// answered notes what the server has answered.
func (r *create) answered(id string, err error) {
	r.id, r.err = id, err
	r.unclear = r.unclear || err != nil && remote.MayBeApplied(err)
}

// failure is why there is no task, as far as the client knows.
func (r *create) failure() error { return remote.Marked(r.err, r.unclear) }

// result returns what the caller gets.
func (r *create) result() BatchResult {
	switch {
	case r.err == nil:
		return BatchResult{TaskID: r.id}
	case r.unclear:
		return BatchResult{TaskID: r.TaskID, Err: named(r.failure())}
	default:
		return BatchResult{Err: named(r.err)}
	}
}

// create sends the creates until the server has answered each of them for good, or until
// ctx ends. Those that are not valid are not sent.
func (c *Client) create(ctx context.Context, creates []*create) {
	left := slices.DeleteFunc(creates, func(r *create) bool { return r.err != nil })
	if len(left) == 0 {
		return
	}
	if err := c.life.Enter(); err != nil {
		fail(left, err)
		return
	}
	defer c.life.Leave()
	// The first try at a stream ends with the client by itself. Everything else needs a
	// context that ends with it: a request over HTTP, and the pause before another try.
	var release func()
	if !c.out.closes() {
		ctx, release = c.life.Bound(ctx)
		defer release()
	}
	var past *remote.Tries
	for {
		err := c.out.create(ctx, left)
		if err != nil && remote.MayBeApplied(err) {
			for _, r := range left {
				r.unclear = true
			}
		}
		if err == nil {
			left, err = again(left)
		}
		if err == nil {
			return
		}
		if past == nil {
			past = remote.NewTries(c.out.nodes())
		}
		if release == nil {
			ctx, release = c.life.Bound(ctx)
			defer release()
		}
		if err := past.Next(ctx, err); err != nil {
			fail(left, err)
			return
		}
	}
}

func fail(creates []*create, err error) {
	for _, r := range creates {
		r.err = err
	}
}

// line is what the creates have in common whose tasks can have to run in their order.
type line struct{ command, key string }

// again returns the creates that are to be sent once more, and why the first of them was
// refused. All of them were answered.
//
// On an ordered topic the tasks of a concurrency key run in the order of their creation.
// So a create with such a key is not sent again behind the task of a later one: its caller
// has asked for another order, and has to decide.
func again(answered []*create) (left []*create, first error) {
	if !slices.ContainsFunc(answered, func(r *create) bool { return r.err != nil && remote.Passes(r.err) }) {
		return nil, nil
	}
	exists := map[line]bool{} // or may exist
	for _, r := range slices.Backward(answered) {
		of := line{r.Command, r.ConcurrencyKey}
		if r.err != nil && remote.Passes(r.err) && !exists[of] {
			left, first = append(left, r), r.err
		}
		if r.ConcurrencyKey != "" && (r.err == nil || r.unclear) {
			exists[of] = true
		}
	}
	slices.Reverse(left)
	return left, first
}

// wrongAnswer is the error of an answer that does not fit its request.
func wrongAnswer(format string, args ...any) error {
	return &remote.Failure{Sent: true, Err: fmt.Errorf(format, args...)}
}

// notHere reports whether another node may take one of the creates that were answered.
func notHere(answered []*create) bool {
	return slices.ContainsFunc(answered, func(r *create) bool { return errors.Is(r.err, domain.ErrLeaderUnavailable) })
}
