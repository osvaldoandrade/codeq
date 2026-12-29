package producerclient

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/osvaldoandrade/codeq/pkg/domain"
	"github.com/osvaldoandrade/codeq/pkg/internal/remote"
)

// PublishRequest is a message for the subscriptions of a topic. Topic is required.
type PublishRequest struct {
	Topic string
	// Payload is the JSON value that every handler gets. Empty means {}, and null is
	// refused.
	Payload []byte
	// Metadata is what the filters of the subscriptions look at, and each of the tasks
	// has it. domain.ValidateMetadata checks its bounds, as the server does.
	Metadata map[string]string

	// MessageID is the ID of the message, of at most 136 characters. The client chooses
	// one when it is empty.
	//
	// A publish with the ID of an earlier message creates no task twice. It gets the
	// answer of the first one again, or creates the tasks that are missing when that one
	// ended halfway. A subscription that is newer than the message does not get it. So
	// with an ID of your own, such as the number of an order, a publish can be repeated,
	// also by another process, for as long as the server keeps the tasks: until they have
	// finished, and then for the retention of their subscription. That is 24 hours by
	// default.
	//
	// Use an ID for one message only, in all topics of the tenant. The server refuses it
	// with domain.ErrTaskIDConflict for another payload or other metadata.
	MessageID string

	// Priority is one of the tiers of the topic. A subscription that is ordered has
	// one priority for all of its tasks.
	Priority int
	// Webhook is the URL that gets the result of each of the tasks.
	Webhook string
	// MaxAttempts is how many times each of the tasks is delivered at most. 0 means what
	// the policy of its subscription says.
	MaxAttempts int
	// ConcurrencyKey is what the message has in common with others, such as the customer
	// that they are about. It counts among the tasks of each subscription, and an ordered
	// one gets the messages of a key in the order of their publishes, if each of these
	// waits for the one before. Only a server with a single shard takes a key.
	ConcurrencyKey string
	// ConcurrencyLimit is 1 to 10000. 0 means what the policy of the subscription says,
	// or 1.
	ConcurrencyLimit int

	// These mean for each of the tasks what they mean in a CreateRequest.
	MaxDeferrals int
	RunAt        time.Time
	DelaySeconds int
	TraceParent  string
	TraceState   string
}

// Published says what became of a message.
type Published struct {
	// MessageID is the ID of the message. Its task for a subscription has the ID
	// "<message ID>:<subscription>".
	//
	// Next to an error it is there when some of the tasks may exist: a publish with it
	// creates the others. It is empty when there is none.
	MessageID string
	// Tasks is how many tasks the message has become: one for each subscription that
	// accepts it, so 0 when none does. It is also 0 next to an error.
	Tasks int
}

// Publish gives a message to every subscription of a topic whose filter accepts it, and
// returns once all of them have it. Each gets a task of its own, which its workers claim
// as the command "<topic>:<subscription>".
//
// It is no error when no subscription accepts the message. The server keeps nothing of it
// then. A topic that does not exist is refused with domain.ErrNotFound.
//
// The client sends the message again until all of the tasks are stored, as it does with a
// create. When ctx ends before that, the error can match domain.ErrPublishIncomplete: some
// subscriptions have the message then, and others may not have it.
func (c *Client) Publish(ctx context.Context, req PublishRequest) (Published, error) {
	if len(req.Payload) == 0 {
		req.Payload = []byte("{}")
	}
	if req.MessageID == "" {
		req.MessageID = uuid.NewString()
	}
	if err := req.check(); err != nil {
		return Published{}, named(err)
	}
	ctx, returned, err := c.life.Begin(ctx)
	if err != nil {
		return Published{}, named(err)
	}
	defer returned()
	tasks, err := c.out.publish(ctx, &req)
	switch {
	case err == nil:
		return Published{MessageID: req.MessageID, Tasks: tasks}, nil
	case remote.MayBeApplied(err):
		return Published{MessageID: req.MessageID}, named(err)
	default:
		return Published{}, named(err)
	}
}

// check refuses what would not reach the server as it is, like that of a create.
func (r *PublishRequest) check() error {
	// The name goes into a path, where "" or ".." would lead to another route. The name of
	// every topic is a command too.
	if !domain.ValidCommand(domain.Command(r.Topic)) {
		return domain.ErrInvalidRequest.Withf("%q is no name of a topic", r.Topic)
	}
	return sendable(r.Payload, r.Metadata,
		field{"webhook", r.Webhook}, field{"message ID", r.MessageID}, field{"concurrency key", r.ConcurrencyKey},
		field{"trace parent", r.TraceParent}, field{"trace state", r.TraceState})
}
