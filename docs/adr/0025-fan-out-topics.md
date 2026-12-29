# ADR 0025: Fan-out topics with subscriptions; retiring queue-ready subscriptions

- **Status**: Accepted
- **Date**: 2026-12-25
- **Deciders**: @osvaldoandrade (maintainer)
- **Tracks**: [roadmap to 1.0](../roadmap-1.0.md) items M1 and M2

Code references are to `main` at `095589c`.

## Context

A task goes to exactly one worker. A "topic" in codeQ today is the policy
of one queue (ADR 0020), not something several consumers can read
independently. A system where billing, search indexing and audit all need
every order event must create three tasks itself and keep that list of
consumers in the producer. Sous, which offers topics to its tenants on top
of codeQ, allows one subscription per topic for this reason.

The word "subscription" is already taken by something else.
`POST /v1/codeq/workers/subscriptions` registers a URL that codeQ calls
when a queue has work, as a hint that a worker should claim. It dates from
the Redis design and has aged badly:

- the call is made inside task creation
  (`internal/services/scheduler_service.go:189`), through an HTTP client
  with a 15-second timeout, so a slow receiver delays the producer;
- it is one attempt, with no retry (`notifier_service.go:132-184`);
- it fires on an immediate create and on a dead-letter requeue
  (`scheduler_service.go:401`, `:422`), not when a delayed task becomes
  ready or a retry is requeued.

Once a waiting claim wakes when a task arrives (roadmap item D5), a worker
that holds a long-poll or a stream needs no hint.

## Decision

**A topic can have subscriptions, and each subscription is a queue.**

`PUT /v1/codeq/admin/topics/{topic}/subscriptions/{name}` creates or
updates one, with the same idempotent contract as a topic. Its body is a
queue policy (ADR 0020). `GET` reads one or lists them; `DELETE` needs
`deletionPolicy=Delete` and answers `409` while tasks of the subscription
wait, unless `purge=true`. The routes need `codeq:topics:manage`, and a
deletion with `purge=true` also needs `codeq:queues:manage` (answer 18).

The queue of a subscription has the command `<topic>:<name>`. Topic and
subscription names use lowercase letters, digits and `-`, so the `:` is
unambiguous, and the result is a valid command (ADR 0017). Workers claim it
like any command, with a grant that names it.

**Publishing is its own operation.**

`POST /v1/codeq/topics/{topic}/publish` takes what a create takes, without
`command`, and answers:

```json
{"messageId": "m-42", "tasks": [
  {"subscription": "billing", "id": "m-42:billing"},
  {"subscription": "search",  "id": "m-42:search"}]}
```

- One task is written per subscription, with the same payload, priority,
  metadata, concurrency key and schedule. Each task records `messageId` and
  `subscription`.
- The task of a subscription has the ID `<messageId>:<name>`. The message
  ID is the `messageId` the publisher chose, or one the server generates. It
  has at most 136 characters, so that every copy has a valid task ID.
  Repeating a publish with the same message ID creates nothing twice,
  through the replay rule of client-chosen IDs (ADR 0008).
- A topic with no subscription accepts the publish and creates nothing; the
  response has an empty `tasks` list.
- `POST /v1/codeq/tasks` is unchanged: it enqueues one task on the queue
  named by `command`, whether or not a topic of that name has
  subscriptions.
- The producer stream gains `Publish` and its ack.

**Everything after the publish is the task model.** Each copy is claimed,
leased, retried, deferred, dead-lettered, cancelled and finished on its
own, with its own result and callback. A subscription can be paused,
purged, capped and throttled like any queue (ADR 0020, ADR 0021).

**A subscription starts empty.** It receives messages published after it
exists. There is no replay of earlier messages.

**A subscription can filter.** An optional `filter` holds metadata pairs
(ADR 0017); a message is copied to the subscription only when its metadata
contains all of them.

**Bounds.** A topic has at most `limits.maxSubscriptionsPerTopic`
subscriptions (default 16). The payload is stored once per copy, so a
publish costs as many task writes as there are matching subscriptions.

**Atomicity.** On a store with one shard the copies are written in one
replicated batch, unless their payloads are more than 16 MiB together
(answer 14). With several shards the copies hash to different shards
and cannot share a batch: the server writes them shard by shard and
answers only when all are written. If a shard is unavailable the publish
fails, and repeating it with the same message ID completes the missing
copies without duplicating the others.

**Queue-ready worker subscriptions are retired.** The routes
`POST /workers/subscriptions` and `POST /workers/subscriptions/{id}/heartbeat`,
the scope `codeq:subscribe`, and the settings
`subscriptionMinIntervalSeconds` and `subscriptionCleanupIntervalSeconds`
are deprecated in v0.8.0, where their responses carry a `Deprecation`
header and the server logs their use, and removed in v0.9.0, the release
that introduces topic subscriptions. From then on the word has one
meaning.

## Consequences

- A producer publishes once and does not know its consumers. Adding a
  consumer is an administrative change.
- Sous can map each of its subscriptions to one of codeQ's and lift its
  limit of one per topic.
- Storage and write cost grow with the number of subscriptions. The bound
  and the body limit of ADR 0017 keep one publish small.
- The create path is untouched, so tasks that are not published pay
  nothing.
- A subscription is a new replicated record and needs the cluster version
  gate of ADR 0024.
- Anyone who relies on queue-ready callbacks moves to long-poll or a
  stream. Delivery by push to an HTTP target is a candidate for after 1.0.

## Alternatives considered

- **One stored message and a cursor per subscription, as a log has**: the
  payload is stored once, but attempts, leases, dead-lettering, progress
  and results exist per task today and would need a second implementation
  over cursors.
- **Fan out on `POST /tasks` when the topic has subscriptions**: the same
  request would mean "one task" or "N tasks" depending on catalog state,
  and adding the first subscription would silently redirect a queue.
- **Fan out in the client**: not atomic, and the producer must know every
  consumer.
- **Keep queue-ready callbacks and fix them**: they would need retries and
  a path off the create call, to deliver a hint that a waiting claim no
  longer needs.

## Open questions, settled

Settled on 2026-12-25, when the roadmap was started. They hold unless a later
ADR changes them.

1. Explicit publish (proposed), or fan out on create?

   *Answer*: Explicit publish. `POST /tasks` keeps meaning one task.

2. Should a schedule be able to publish to a topic, not only enqueue a
   command?

   *Answer*: Not in 1.0. A schedule enqueues a command.

3. Do filters belong in 1.0, or can they follow?

   *Answer*: In 1.0, as exact matches on metadata.

4. Is 16 the right default bound?

   *Answer*: Yes, 16, configurable.

5. Does any deployment depend on queue-ready callbacks today? If so, the
   removal needs a replacement first.

   *Answer*: None is known. Sous, the main consumer, does not use them. They
   are deprecated in v0.8.0 and removed in v0.9.0, which leaves one release
   to object.

Settled on 2026-12-25, when the topics with subscriptions were built (#791):

6. Whose policy says what a message may ask for, that of the topic or that of
   the subscription?

   *Answer*: The policy of the topic is the contract with the publisher: its
   `priorityTiers` are checked before the first write, also when nobody gets
   the message. What happens to a copy is in the policy of its subscription:
   attempts, retry, retention, dead letters, `maxConsumers` and the throttle.
   The tiers of a subscription never refuse a copy, or one consumer could
   refuse a message for all. `maxAttempts` comes from the message, and
   otherwise from the subscription, whose policy always has one. That of the
   topic is for the tasks of its own queue.

7. What does a repeat do when the subscriptions or their filters have changed,
   or when a copy was finished and removed in between?

   *Answer*: The first publish decides who gets a message. Every copy records
   the names of all recipients, so any copy that is left tells a repeat what
   the first publish did. The repeat gives the same answer. A subscription that
   is new or has another filter gets nothing, and a copy that is gone is not
   written again. When no copy is left the ID is free, as that of a task is
   (ADR 0008). Without the record the answer would depend on the subscriptions
   of the moment and on the retention of each of them.

   A message that took several batches has one gap. The copies record the
   batches in their order, and every batch before one that has left a copy
   counts as written. A batch after it is written again, also when its copies
   have been finished and removed. A publisher that repeats at once does not
   get there.

8. And when the repeat has another payload?

   *Answer*: `409 task_id_conflict`, and nothing is written. Payload and
   metadata are compared with a copy that is there, because they say what the
   message is and who gets it. The other fields are not compared, as in a
   create.

9. How does a publish meet the quotas and the rate limit (#779)?

   *Answer*: Room for all the copies is taken before the first write. One full
   queue refuses the message for every subscription with `429 queue_full`. The
   publisher can send a refused message again, while nobody would notice one
   that is missing in one queue. A repeat needs room for the missing copies
   only. The rate limit counts one request.

10. What does the publisher see when only some of the copies are written?

    *Answer*: `503 publish_incomplete`, with the reason in the message, and the
    same from a repeat that cannot complete the message yet. Every error after
    which a copy may be stored has the `messageId`, also when the server chose
    it, or the publisher could not repeat the message under it. An error
    without one has stored nothing.

11. Who writes the copies while the shards have different leaders?

    *Answer*: Nobody. The leader of the first shard has the subscriptions, and
    it has to lead every shard that gets a copy. Otherwise the answer is
    `503 leader_unavailable`, and nothing is written. The nodes bring the leads
    together again by themselves (#882, ADR 0023). To hand copies to other nodes
    would be a second way to create a task, for a state that is meant to be
    short. With `raft.keepLeadersTogether: false` it is not short: such a
    cluster refuses most messages, and the documentation of the setting says so.

12. Can a subscription have `absoluteExpiry`, or a topic with subscriptions?

    *Answer*: No, neither. A topic with absolute expiry promises that a payload
    does not outlive its deadline, and a copy in another queue would. A task
    with a deadline also leaves nothing behind when it ends, while the copies
    are how a repeat finds out that the message was published.

13. What happens to the subscriptions of a topic that is deleted?

    *Answer*: The topic is not deleted: `409 topic_in_use` until they are gone.
    Deleting them with it would drop the tasks of consumers that nobody asked.

14. How much goes into one batch?

    *Answer*: Up to 16 MiB of payload, as much as one request to a node of a
    Raft cluster may bring. With the default limits, 1 MiB for a message and 16
    subscriptions, one batch is always enough. The copies of a larger message
    are written like those of several shards.

15. Who names a message on the producer stream?

    *Answer*: The producer, before it sends the message. A stream can end before
    the ack comes, and then a producer that does not know the ID could not
    repeat the message. So a client library chooses an ID when its caller gave
    none. The server names a message that comes without one all the same, and
    the ack has the ID.

16. What does a concurrency key (ADR 0021) on a message mean?

    *Answer*: Every copy has it, with its limit. A key belongs to one queue, so
    the copies of a subscription share it among themselves, under the policy of
    that subscription. With `ordered` they are delivered in the order in which
    their publishes were answered. All of them get the single priority of that
    queue then, because a message with a higher one would pass the earlier ones
    of its key.

    A store with several shards refuses a message with a key, as it refuses a
    named create with one. All tasks of a key have to be on one shard, but the
    ID of a copy says which shard it is on. The server cannot look for a message
    ID that suits both: with 2, 4 or 8 shards the place of one copy decides the
    places of all others. Copies with another form of ID could be put where
    their key is, but a repeat would then find them only with the same key.

Settled on 2026-12-28, before the release:

17. What is the ID of a message called in a request?

    *Answer*: `messageId`, as in the answer and in the tasks, and `message_id`
    on the producer stream. This ADR first took over `taskId` from a create. But
    no task ever has that ID, and with two names for it an error answer had to
    explain that its `messageId` is the `taskId` of the repeat. A publish with a
    `taskId` is refused and not ignored: its publisher would believe that it can
    be repeated, and every repeat would be another message.

18. Who may delete a subscription together with its tasks?

    *Answer*: Whoever may delete the subscription and may purge its queue:
    `purge=true` needs `codeq:queues:manage` too. The deletion purges the queue,
    and who may do that must not depend on the route. The topic controller of the
    platform can have no scope next to `codeq:topics:manage`, so it deletes a
    subscription only when nothing waits in its queue. An administrator holds both
    scopes.

19. What does the audit trail have of a subscription?

    *Answer*: `subscription.upsert` and `subscription.delete`, with the command
    of the queue as the target. The pauses and the purges of the queue have the
    same target, so one query shows all of it. A deletion that purges takes
    several commits, and its record is written after them, as that of a purge is.
    In the batch of the last one it could be lost with that batch, and nobody
    would know who deleted the tasks.

20. What does a publish confirm before it writes, and before it answers (#884)?

    *Answer*: Its answer is held like that of any write (ADR 0028). It stands
    without a confirmation when it names only tasks that this request has
    written. A repeat also names tasks that it has read, and a message for nobody
    has written nothing, so a majority has to bear those answers out. A repeat that
    has just completed its message can be refused then, and its answer has the
    `messageId`, as every error does after which a task can be stored (answer 10).

    With several shards that is not enough, because each of them has a leader of
    its own. A node that stood still can have lost the first shard and lead the
    one that gets the copies. The commit there succeeds, with an old list, and a
    subscription that was acknowledged before the publish gets nothing. So the
    store confirms that it leads the first shard after it has read the list and
    before it writes the first copy. When the publisher has named the message, it
    does the same for the shards where it has looked for earlier copies: one that
    it does not see there says who gets the message. The shard that is written
    first needs no question, because the commit there fails when the lead is
    lost. So a server with one shard asks nobody.

    A commit also fails when this node has lost the lead of the shard since the
    publish began and has won it back. Another node can have stored the same
    message there in between, or deleted a subscription, and the publish has not
    read that.

    The deletion of a subscription reads its queue on every shard and writes to
    the first one, so it confirms the others in the same way.

    A publish that goes on to the leader keeps the ID that the message has here,
    also when this node chose it. Otherwise a message of which some copies are
    stored would become a second one.

Settled on 2026-12-29, before the release:

21. How are the subscriptions of a topic listed, and who may see them?

    *Answer*: In pages, like the topics (#887): `limit` and `cursor`, and any other
    parameter is refused. A topic has 100 subscriptions at most, so one page has all
    of them unless the request wants less. A later release may allow more, and
    clients that were written without pages would miss the rest then.
    `codeq:queues:read` is enough, as it is for the topics: a subscription is a
    queue, and who may see its tasks may see its policy and its filter.

22. What does the `webhook` of a message hear?

    *Answer*: An event for each of its tasks, when that task ends (ADR 0026). There
    is none for the message as a whole. Its tasks end apart from each other, on
    different shards, and none of them knows that it is the last one.

Settled on 2026-12-29, after v0.9.0:

23. Where does a repeat look for the copies of its message (#1005)?

    *Answer*: Under their IDs, on every shard. v0.9.0 looked under the
    subscriptions that the topic had when the repeat came. The copy of a
    subscription that was deleted since was not found, so answer 7 held only while
    the subscriptions of the first publish were there: the answer to a repeat
    lacked that copy, and when all of them were gone the repeat was a new message,
    for whoever was subscribed by then.

    A message is known by its copies and by nothing else, and nothing new is
    stored for this: a record of the message, or of the subscriptions that were
    deleted, would need a cluster version, and would be missing for every message
    that is there already. The ID of a copy is `<messageId>:<subscription>`, and
    the tasks are stored by their IDs, so the copies of a message are next to each
    other. A publish reads the IDs that begin with `<messageId>:` and takes the
    tasks that say that they are copies of this message, by `messageId`,
    `subscription`, tenant and queue, as before. A task of somebody else with such
    an ID is none, and keeps a copy from being stored only where it has the ID
    that this copy needs.

    Other IDs can begin in the same way: `order-1:eu:billing` is a copy of the
    message `order-1:eu`. A subscription has no colon in its name, so all IDs that
    go on with the same part and a colon are stepped over at once. That leaves the
    names: a publish looks at up to 1,024 of them on a shard and is refused with
    `409 task_id_conflict` beyond that, because whoever names tasks decides how
    many there are, and a publish of one tenant would read what another one has
    stored. A message that was never published costs each shard one seek:
    `BenchmarkPublishLooksForItsCopies` measures about 2 µs on a store with a
    million tasks and with ten thousand, on a laptop, where a read of one ID that
    is not there takes about 1 µs.

    This changes answers 11 and 20 for a message that the publisher named. The
    hash of the ID decides where a copy is, and the name of a subscription that is
    gone is not known, so a copy can be on any shard, and only the node that leads
    a shard knows what is there. Such a message needs one node that leads every
    shard, where it needed the first shard and those of the subscriptions of now.
    The node confirms each of them before its first write, as answer 20 says of
    the shards it has looked in, and a repeat that writes nothing is held until a
    majority has confirmed them all. While it cannot, the answer is
    `503 leader_unavailable` and nothing is stored: a repeat never answers with
    the copies of a part of the shards. A message that the server names was never
    published, and needs what it needed before.

    A repeat that completes a message goes by the copies as before (answer 7).
    Each records the recipients of the first publish, so one copy is enough, also
    the copy of a subscription that is gone. The repeat stores what is missing for
    the recipients that still exist. One that was deleted before it got its copy
    gets none: it has no queue with a policy any more, and nobody reads it.

    A leader of v0.9.0 goes on as it did until it is replaced, and what it has
    left behind is read as it is: where a repeat was taken for a new message, the
    copies of both are there, and the answer names them all.

## References

- ADR 0008 (client-chosen task IDs and their replay rule).
- ADR 0017 (command rule, metadata, removed surface).
- ADR 0020 (queue policy), ADR 0021 (caps and throttles), ADR 0024
  (cluster version).
