package pebble

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/bytedance/sonic"

	"github.com/osvaldoandrade/codeq/internal/core/fanout"
	"github.com/osvaldoandrade/codeq/internal/core/queuetopic"
	"github.com/osvaldoandrade/codeq/pkg/domain"
)

// This file stores the messages that are published to a topic (ADR 0025): one
// task for each subscription that accepts the message. The rules are in
// internal/core/fanout.
//
// Every copy lives on the shard that owns its task ID. The copies of one shard
// share a batch, and the batches are written one after the other. When one of them
// fails, some subscriptions have the message and others do not. A publisher that
// repeats it completes it: every copy records who was to get the message and what
// was written together.
//
// The copies of one subscription take their sequences in the order of the messages,
// as far as there is one: a message that is published after the answer to another
// one comes behind it. So an ordered queue delivers the messages of a concurrency
// key in the order in which they were published.
//
// A publish holds the lock of its topic for reading, so the subscriptions stay as
// they are until its last commit (topicLocks), and the stripes of the task IDs of
// its copies when the publisher chose them. Everything that can refuse the
// message is asked of every shard before the first write.
//
// A message is known by its copies, and by nothing else: no record says that it was
// published. The ID of a copy begins with that of its message, so a publish finds
// the copies by their IDs, on every shard, whatever subscriptions the topic has
// by then (#1005).

// maxGroupBytes bounds the payloads of the copies that share a batch, unless one
// copy alone is larger. In Raft mode a batch is one entry of the log, and this is
// as much as the body of one create can have there (config.MaxRaftBodyBytes). With
// the default limits the copies of a shard are one batch.
const maxGroupBytes = 16 << 20

// maxAlike bounds how many task IDs that begin like the copies of a message a
// publish looks at on one shard. A message has a copy for each of at most a hundred
// subscriptions. More IDs than that begin so only when somebody has named other
// tasks or other messages after this one, "<messageId>:...", and a publish that
// read them all would cost what they decide. It is refused.
const maxAlike = 1024

// errTooManyAlike refuses a message whose ID too many other IDs begin with.
var errTooManyAlike = domain.ErrTaskIDConflict.Withf("more than %d task IDs begin with the 'messageId' and a colon; the server cannot tell in time which of them are tasks of the message, so give it another ID", maxAlike)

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
// stored again.
//
// It fails with domain.ErrTaskIDConflict, and writes nothing, when the ID names a
// message with other content or a copy cannot have its ID, and with
// domain.ErrPublishIncomplete when some of the copies are there and the others
// could not be stored now. The answer says what the message has become also when
// Publish fails.
func (p *Publisher) Publish(ctx context.Context, m fanout.Message) (fanout.Published, error) {
	w := &publish{Publisher: p, m: m, out: fanout.Published{MessageID: m.ID, Tasks: []fanout.Copy{}}}
	if m.ConcurrencyKey != "" && len(p.shards) > 1 {
		return w.out, fanout.ErrKeyOnShards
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
	// epochs has the leadership of each shard from before anything was read. What
	// was read in it is not true any more in a later one.
	epochs []uint64
	// copies are the copies of the message that are there, by subscription, also
	// those for subscriptions that the topic does not have any more. taken are the
	// subscriptions whose copy cannot have its ID, because another task has it.
	// Both are empty when the server chose the ID, which is a new one.
	copies map[string]*domain.Task
	taken  map[string]bool
	// reads are the shards that decide who gets the message.
	reads shardReads
	out   fanout.Published
}

func (w *publish) run(ctx context.Context) error {
	for _, shard := range w.shards {
		w.epochs = append(w.epochs, shard.db.leadershipEpoch())
	}
	if err := w.reads.begin(ctx, w.shards[0].db); err != nil { // it holds the catalog
		return err
	}
	topic, subs, err := w.catalog.published(ctx, w.m.TenantID, w.m.Topic)
	if err != nil {
		return err
	}
	w.subs = subs
	candidates := w.byShard(w.candidates())
	if w.m.Named {
		defer w.lockCopies(candidates)()
	}
	if err := w.lead(ctx, candidates); err != nil {
		return err
	}
	if err := w.lookup(ctx); err != nil {
		return err
	}
	recipients, left := w.plan()
	if err := w.check(topic.Policy, left); err != nil || len(left) == 0 {
		return err
	}
	return w.complete(ctx, left, recipients)
}

// complete stores the copies that are left.
//
// Before the first one is written, this node confirms that it leads the shards it has
// the subscriptions and the other copies from. A write to one shard succeeds also when
// another node has taken over the catalog and added a subscription, and the publisher
// would hear that everybody has the message.
func (w *publish) complete(ctx context.Context, left [][]string, recipients fanout.Recipients) error {
	if err := w.reads.confirm(ctx, w.shards[w.shardOf(left[0][0])].db); err != nil {
		return err
	}
	if err := w.storeAll(ctx, left, recipients); err != nil {
		return w.incomplete(err)
	}
	if !w.out.Repeated {
		// The answer names only what was written just now. That of a repeat names
		// copies that were read as well, which a majority has to bear out.
		w.shards[0].db.stored(ctx)
	}
	return nil
}

// candidates returns the subscriptions that have a copy of the message or may get
// one. A message that was published before can have a copy also where the filter
// does not let it through now.
func (w *publish) candidates() []string {
	if !w.m.Named {
		return w.m.Accepting(w.subs)
	}
	names := make([]string, len(w.subs))
	for i, sub := range w.subs {
		names[i] = sub.Name
	}
	return names
}

// byShard sorts subscriptions by the shard of their copies.
func (w *publish) byShard(names []string) [][]string {
	shards := make([][]string, len(w.shards))
	for _, name := range names {
		i := w.shardOf(name)
		shards[i] = append(shards[i], name)
	}
	return shards
}

// shardOf returns which shard has or gets the copy for a subscription.
func (w *publish) shardOf(name string) int {
	return shardOf(fanout.CopyID(w.m.ID, name), len(w.shards))
}

// lockCopies holds the stripes of the IDs that the copies have or would have, as a
// create with an ID holds the one of its task, and returns the unlock. Whoever takes
// stripes of several shards takes them in the order of the shards, so no two wait for
// each other.
func (w *publish) lockCopies(candidates [][]string) (unlock func()) {
	held := make([]heldStripes, len(candidates))
	for i, names := range candidates {
		keys := make([]string, len(names))
		for j, name := range names {
			keys[j] = string(KeyTask(fanout.CopyID(w.m.ID, name)))
		}
		held[i] = w.shards[i].db.keyStripes.lockAll(keys)
	}
	return func() {
		for _, stripes := range held {
			stripes.Unlock()
		}
	}
}

// lead passes the leader gate of every shard that the publish depends on. A node
// that does not lead a shard that may get a copy could not finish the message, so
// it does not begin.
//
// A message that the publisher named may have been published before, and a copy of
// it can be on any shard: the hash of its ID decides, and the subscription it is
// for may be gone. A shard that this node does not lead may have one that its store
// here lacks, and a repeat that missed it would take the message for a new one, or
// answer with a part of its tasks. So such a message needs a node that leads every
// shard. One that the server named was never published, and nobody looks for it.
func (w *publish) lead(ctx context.Context, candidates [][]string) error {
	for i, names := range candidates {
		if len(names) > 0 {
			if err := w.shards[i].ensureLeaderDispatch(ctx); err != nil {
				return err
			}
		}
		if i == 0 || !w.m.Named {
			continue
		}
		if err := w.reads.begin(ctx, w.shards[i].db); err != nil {
			return err
		}
	}
	return nil
}

// lookup finds out what is stored of the message. Nothing is when the server chose
// its ID.
//
// Under the ID that the copy for a subscription of the topic has or would have, it
// looks at whatever is there, because another task with that ID keeps the copy from
// being stored. For the subscriptions that are gone it looks for the copies
// themselves, on every shard.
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
	for _, shard := range w.shards {
		if _, err := w.search(shard); err != nil {
			return err
		}
	}
	return nil
}

// search finds the copies of the message on one shard that are for subscriptions the
// topic does not have any more, and returns how many IDs it has looked at.
//
// The tasks are stored by their IDs, and the ID of a copy is that of its message, a
// colon and the name of a subscription, which has no colon. So the copies of a
// message are next to each other, and a message without one costs the shard one
// seek. The IDs of other messages can begin in the same way, "<messageId>:x:y". All
// that share the next part are stepped over at once, and when there are more parts
// than a message can have copies, the publish is refused (maxAlike).
func (w *publish) search(repo *TaskRepository) (int, error) {
	prefix := KeyTask(fanout.CopyID(w.m.ID, ""))
	it, err := repo.db.Iter(prefix, prefixUpper(prefix))
	if err != nil {
		return 0, fmt.Errorf("look for the copies of the message %s: %w", w.m.ID, err)
	}
	defer it.Close()
	looked := 0
	for valid := it.First(); valid; looked++ {
		if looked == maxAlike {
			return looked, errTooManyAlike
		}
		name := string(it.Key()[len(prefix):])
		if part, _, deeper := strings.Cut(name, ":"); deeper {
			// The smallest key behind every ID that goes on with this part and a colon.
			valid = it.SeekGE(append(bytes.Clone(prefix), part+";"...))
			continue
		}
		if w.subscription(name) == nil {
			if err := w.found(name, it.Value()); err != nil {
				return looked, err
			}
		}
		valid = it.Next()
	}
	if err := it.Error(); err != nil {
		return looked, fmt.Errorf("look for the copies of the message %s: %w", w.m.ID, err)
	}
	return looked, nil
}

// found takes a task whose ID is the one a copy of the message would have for a
// subscription that the topic does not have. A task of somebody else that happens to
// have such an ID is none of the message, and keeps nothing from being stored.
func (w *publish) found(name string, stored []byte) error {
	// What the task says of itself comes first. A task of somebody else can be as
	// large as a task may be, and its payload is nothing to look at.
	var says struct {
		TenantID     string `json:"tenantId"`
		MessageID    string `json:"messageId"`
		Subscription string `json:"subscription"`
	}
	id := fanout.CopyID(w.m.ID, name)
	if err := sonic.Unmarshal(stored, &says); err != nil {
		return fmt.Errorf("look up the copy %s of a message: %w", id, err)
	}
	if says.TenantID != w.m.TenantID || says.MessageID != w.m.ID || says.Subscription != name {
		return nil
	}
	var task domain.Task
	// The iterator owns what it returns, and a decoded string may point into it.
	if err := sonic.Unmarshal(bytes.Clone(stored), &task); err != nil {
		return fmt.Errorf("look up the copy %s of a message: %w", id, err)
	}
	copied, err := w.m.IsCopy(&task, name)
	if copied {
		w.copies[name] = &task
	}
	return err
}

func (w *publish) look(ctx context.Context, sub queuetopic.Subscription) error {
	id, repo := fanout.CopyID(w.m.ID, sub.Name), w.shards[w.shardOf(sub.Name)]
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
// stored. A subscription that was deleted before it got the message is none of
// the recipients any more.
//
// While a copy is there, the message was published before, and the subscriptions of
// then are the ones that get it, whether the topic still has them or not. The answer
// names every copy that is there. One can be missing in the list of the newest copy:
// a release before v1.0.0 did not find the copy of a subscription that was deleted,
// and went on without it.
func (w *publish) plan() (recipients fanout.Recipients, left [][]string) {
	if last := w.lastCopy(); last != nil {
		recipients = last.Recipients
	} else {
		recipients = w.group(w.m.Accepting(w.subs))
	}
	written := recipients.Written(func(name string) bool { return w.copies[name] != nil })
	w.out.Repeated = len(w.copies) > 0
	named := map[string]bool{}
	for _, group := range recipients[:written] {
		w.out.Add(group...)
		for _, name := range group {
			named[name] = true
		}
	}
	for name := range w.copies {
		if !named[name] {
			w.out.Add(name)
		}
	}
	for _, group := range recipients[written:] {
		group = slices.DeleteFunc(slices.Clone(group), func(name string) bool { return w.subscription(name) == nil })
		if len(group) > 0 {
			left = append(left, group)
		}
	}
	return slices.Concat(recipients[:written], left), left
}

// lastCopy returns the newest copy of the message, or nil when there is none. It
// knows the recipients best: a repeat that completes a message leaves out those
// that are gone, and once no copy was left the message can have been published as a
// new one, to others.
func (w *publish) lastCopy() *domain.Task {
	var last *domain.Task
	for _, task := range w.copies {
		if last == nil || task.CreatedAt.After(last.CreatedAt) {
			last = task
		}
	}
	return last
}

// group splits the subscriptions that get the message into the groups whose
// copies share a batch.
func (w *publish) group(names []string) fanout.Recipients {
	size := max(1, maxGroupBytes/max(1, len(w.m.Payload)))
	var groups fanout.Recipients
	for _, held := range w.byShard(names) {
		groups = slices.AppendSeq(groups, slices.Chunk(held, size))
	}
	return groups
}

func (w *publish) subscription(name string) *queuetopic.Subscription {
	i := slices.IndexFunc(w.subs, func(sub queuetopic.Subscription) bool { return sub.Name == name })
	if i < 0 {
		return nil
	}
	return &w.subs[i]
}

// check refuses a message that a repeat could not bring through either.
//
// The policy of the topic is the contract with the publisher, so it is asked also
// when nobody gets the message. A repeat was accepted before, and has to be able to
// finish.
func (w *publish) check(policy queuetopic.Policy, left [][]string) error {
	if !w.out.Repeated {
		if err := checkPriority(policy, w.m.Priority); err != nil {
			return err
		}
	}
	for _, name := range slices.Concat(left...) {
		if w.taken[name] {
			return domain.ErrTaskIDConflict.Withf("another task has the ID %q, which the copy for the subscription %q would get", fanout.CopyID(w.m.ID, name), name)
		}
	}
	return nil
}

// storeAll stores the groups that are left, one after the other, and stops when one
// of them fails. All of them have their places in the queues before the first one
// is written. From then on it does not matter whether somebody waits for the
// answer.
func (w *publish) storeAll(ctx context.Context, left [][]string, recipients fanout.Recipients) error {
	places, err := w.admit(ctx, left)
	if err != nil {
		return err
	}
	defer func() {
		for _, p := range slices.Concat(places...) {
			p.giveBack()
		}
	}()
	for i, group := range left {
		if err := w.store(group, recipients, places[i]); err != nil {
			return err
		}
	}
	return nil
}

// admit asks whether the copies that are left can be stored now, and takes their
// places in the queues, those of each group for its batch.
func (w *publish) admit(ctx context.Context, left [][]string) ([][]*place, error) {
	queues := make([][]domain.Command, len(left))
	for i, group := range left {
		if err := w.shards[w.shardOf(group[0])].db.admitCreate(); err != nil {
			return nil, err
		}
		for _, name := range group {
			queues[i] = append(queues[i], queuetopic.SubscriptionCommand(w.m.Topic, name))
		}
	}
	return w.shards[0].db.waiting.tasks.takePlaces(ctx, queues, w.m.TenantID)
}

// store writes the copies of one group in one batch and makes them claimable.
func (w *publish) store(group []string, recipients fanout.Recipients, places []*place) error {
	shard := w.shardOf(group[0])
	repo := w.shards[shard]
	now := repo.now()
	arrivals := make([]*arrival, len(group))
	for i, name := range group {
		task := w.m.Copy(*w.subscription(name), recipients, now)
		body, err := sonic.Marshal(task)
		if err != nil {
			return fmt.Errorf("encode the copy %s of a message: %w", task.ID, err)
		}
		arrivals[i] = &arrival{task: task, body: body, visibleAt: w.m.VisibleAt, delayed: w.m.Delayed(now), place: places[i], epoch: w.epochs[shard]}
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

// incomplete is what the publisher hears when err kept copies of the message from
// being stored. While nobody has the message that is err itself.
//
// The answer does not wrap err, because err can say that another node leads the
// shard. A request that ends so is sent to that node as one that has changed
// nothing.
func (w *publish) incomplete(err error) error {
	if len(w.out.Tasks) == 0 {
		return err
	}
	answer := domain.ErrPublishIncomplete
	return fmt.Errorf("%w (%s)", answer.Withf("%s: %s", answer.Message, domain.AsError(err).Message), err.Error())
}
