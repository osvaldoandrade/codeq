package pebble

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/bytedance/sonic"

	"github.com/osvaldoandrade/codeq/internal/core/fanout"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// This file stores the messages that are published to a topic (ADR 0025): one
// task for each subscription that accepts the message. The rules are in
// internal/core/fanout.
//
// A publish holds the lock of its topic for reading, so the subscriptions stay as
// they are until its last commit (topicLocks), and the stripes of the task IDs of
// its copies when the publisher chose them. Everything that can refuse the
// message is asked before the first write.

// errSeveralShards refuses a publish on a store whose tasks do not share a batch.
var errSeveralShards = domain.ErrFeatureUnavailable.Withf("a server with more than one shard cannot publish to a topic")

// Publisher stores messages for the subscriptions of the topics of a catalog.
type Publisher struct {
	catalog *TopicStore
	shards  []*TaskRepository
}

// NewPublisher builds the publisher over a catalog and the shards that hold the
// tasks, in the order of the sharded repository.
func NewPublisher(catalog *TopicStore, shards ...*TaskRepository) *Publisher {
	return &Publisher{catalog: catalog, shards: shards}
}

// Publish stores a copy of m for every subscription of its topic that accepts it.
//
// When the publisher chose the ID of the message and a copy of it is there, the
// message was published before. The subscriptions that were to get it then are
// the ones that get it, whatever changed since, and a copy that was stored is not
// stored again. It fails with domain.ErrTaskIDConflict, and writes nothing, when
// the ID names a message with other content or a copy cannot have its ID.
//
// The answer says what the message has become also when Publish fails.
func (p *Publisher) Publish(ctx context.Context, m fanout.Message) (fanout.Published, error) {
	w := &publish{Publisher: p, m: m, out: fanout.Published{MessageID: m.ID, Tasks: []fanout.Copy{}}}
	if len(p.shards) != 1 {
		return w.out, errSeveralShards
	}
	lock := p.catalog.publishing.of(m.TenantID, m.Topic)
	lock.RLock()
	defer lock.RUnlock()
	err := w.run(ctx)
	return w.out, err
}

// publish is one call of Publish.
type publish struct {
	*Publisher
	m    fanout.Message
	subs []queuetopic.Subscription
	// epoch is the leadership in which the message is decided.
	epoch uint64
	// copies are the copies of the message that are there, by subscription, and
	// taken the subscriptions whose copy cannot have its ID, because another task
	// has it. Both are empty when the server chose the ID, which is a new one.
	copies map[string]*domain.Task
	taken  map[string]bool
	// places has the places of each group of copies that is left, in the order of
	// the groups.
	places [][]*place
	out    fanout.Published
}

func (w *publish) run(ctx context.Context) error {
	repo := w.shards[0]
	w.epoch = repo.db.leadershipEpoch()
	topic, subs, err := w.catalog.published(ctx, w.m.TenantID, w.m.Topic)
	if err != nil {
		return err
	}
	w.subs = subs
	if w.m.Named {
		defer repo.db.keyStripes.lockAll(w.copyKeys()).Unlock()
	}
	if err := repo.ensureLeaderDispatch(ctx); err != nil {
		return err
	}
	if err := w.lookup(ctx); err != nil {
		return err
	}
	recipients, left := w.plan()
	defer w.giveBack()
	if err := w.admit(ctx, topic.Policy, left); err != nil {
		return err
	}
	for i, group := range left {
		if err := w.store(repo, group, recipients, w.places[i]); err != nil {
			return err
		}
	}
	return nil
}

// copyKeys returns the names of the stripes of the copies, as a create with an ID
// has them: the key under which the store has or would have the copy of each
// subscription.
func (w *publish) copyKeys() []string {
	keys := make([]string, len(w.subs))
	for i, sub := range w.subs {
		keys[i] = string(KeyTask(fanout.CopyID(w.m.ID, sub.Name)))
	}
	return keys
}

// lookup finds out what is stored under the IDs of the copies. Nothing is when
// the server chose the ID of the message.
func (w *publish) lookup(ctx context.Context) error {
	if !w.m.Named {
		return nil
	}
	w.copies, w.taken = map[string]*domain.Task{}, map[string]bool{}
	for _, sub := range w.subs {
		if err := w.look(ctx, sub); err != nil {
			return err
		}
	}
	return nil
}

func (w *publish) look(ctx context.Context, sub queuetopic.Subscription) error {
	id, repo := fanout.CopyID(w.m.ID, sub.Name), w.shards[0]
	task, err := repo.Get(ctx, id)
	if errors.Is(err, domain.ErrTaskNotFound) {
		// A task with a deadline leaves a record that keeps its ID for a while.
		if err = repo.db.replayRetired(id, w.m.TenantID, sub.Command, w.m.Payload); err == nil {
			return nil
		}
	}
	if errors.Is(err, domain.ErrTaskExpired) || errors.Is(err, domain.ErrTaskIDConflict) {
		w.taken[sub.Name] = true
		return nil
	}
	if err != nil {
		return fmt.Errorf("look up the copy %s of a message: %w", id, err)
	}
	copied, err := w.m.IsCopy(task, sub.Name)
	switch {
	case err != nil:
		return err
	case copied:
		w.copies[sub.Name] = task
	default:
		w.taken[sub.Name] = true
	}
	return nil
}

// plan decides who gets the message, and which groups of them are left to be
// stored. A subscription that was deleted since the first publish of the message
// gets nothing any more.
func (w *publish) plan() (recipients fanout.Recipients, left [][]string) {
	if len(w.copies) == 0 {
		recipients = w.group(w.m.Accepting(w.subs))
	}
	for _, task := range w.copies {
		recipients = task.Recipients
		break // every copy has the same
	}
	written := recipients.Written(func(name string) bool { return w.copies[name] != nil })
	w.out.Repeated = written > 0
	for _, group := range recipients[:written] {
		w.out.Add(group...)
	}
	for _, group := range recipients[written:] {
		group = slices.DeleteFunc(slices.Clone(group), func(name string) bool { return w.subscription(name) == nil })
		if len(group) > 0 {
			left = append(left, group)
		}
	}
	return recipients, left
}

// group splits the subscriptions that get the message into the groups whose
// copies share a batch.
func (w *publish) group(names []string) fanout.Recipients {
	if len(names) == 0 {
		return nil
	}
	return fanout.Recipients{names}
}

func (w *publish) subscription(name string) *queuetopic.Subscription {
	i := slices.IndexFunc(w.subs, func(sub queuetopic.Subscription) bool { return sub.Name == name })
	if i < 0 {
		return nil
	}
	return &w.subs[i]
}

// admit asks whether the message may be published, and whether all copies that
// are left can be stored. It takes their places in the queues.
//
// The policy of the topic is the contract with the publisher, so it is asked also
// when nobody gets the message. A repeat was accepted before, and has to be able to
// finish.
func (w *publish) admit(ctx context.Context, policy queuetopic.Policy, left [][]string) error {
	if !w.out.Repeated {
		if err := checkPriority(policy, w.m.Priority); err != nil {
			return err
		}
	}
	if len(left) == 0 {
		return nil
	}
	queues := make([][]domain.Command, len(left))
	for i, group := range left {
		for _, name := range group {
			if w.taken[name] {
				return domain.ErrTaskIDConflict.Withf("another task has the ID %q, which the copy for the subscription %q would get", fanout.CopyID(w.m.ID, name), name)
			}
			queues[i] = append(queues[i], queuetopic.SubscriptionCommand(w.m.Topic, name))
		}
	}
	db := w.shards[0].db
	if err := db.admitCreate(); err != nil {
		return err
	}
	var err error
	w.places, err = db.waiting.tasks.takePlaces(ctx, queues, w.m.TenantID)
	return err
}

// giveBack gives back the places that have not become tasks.
func (w *publish) giveBack() {
	for _, p := range slices.Concat(w.places...) {
		p.giveBack()
	}
}

// store writes the copies of one group in one batch and makes them claimable.
func (w *publish) store(repo *TaskRepository, group []string, recipients fanout.Recipients, places []*place) error {
	now := repo.now()
	arrivals := make([]*arrival, len(group))
	for i, name := range group {
		task := w.m.Copy(*w.subscription(name), recipients, now)
		body, err := sonic.Marshal(task)
		if err != nil {
			return fmt.Errorf("encode the copy %s of a message: %w", task.ID, err)
		}
		arrivals[i] = &arrival{task: task, body: body, visibleAt: w.m.VisibleAt, delayed: w.m.Delayed(now), place: places[i], epoch: w.epoch}
	}
	if err := repo.commitArrivals(arrivals); err != nil {
		return fmt.Errorf("the copies of a message: %w", err)
	}
	w.out.Add(group...)
	w.out.Stored += len(group)
	for _, a := range arrivals {
		repo.announceEnqueue(a.task, a.delayed, a.seq)
	}
	return nil
}
