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
wait, unless `purge=true`. The routes need `codeq:topics:manage`.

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
  metadata and schedule. Each task records `messageId` and `subscription`.
- The task of a subscription has the ID `<messageId>:<name>`. The message
  ID is the `taskId` the publisher chose, or one the server generates.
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
replicated batch. With several shards the copies hash to different shards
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

## References

- ADR 0008 (client-chosen task IDs and their replay rule).
- ADR 0017 (command rule, metadata, removed surface).
- ADR 0020 (queue policy), ADR 0021 (caps and throttles), ADR 0024
  (cluster version).
