# Subscriptions of a topic

A task goes to one worker. A topic with subscriptions gives several consumers a
copy each: billing, search and audit all get every order, and none of them waits
for another. Each subscription is a queue of its own, so its copies are claimed,
retried, dead-lettered and finished apart from those of the others.
[ADR 0025](adr/0025-fan-out-topics.md) explains the design, and
[examples/fanout](../examples/fanout/main.go) is a small program in Go that does all of it.

All of this needs [cluster version](upgrading.md#the-cluster-version) 4, which a
cluster reaches by itself when every node runs v0.9.0. Until then these requests answer
`503 feature_unavailable`.

The [worker subscriptions](worker-subscriptions.md) of releases before v0.9.0 were
something else: a URL that the server called when a queue had a task. v0.9.0 has
removed them.

## Managing subscriptions

To change a subscription takes the scope `codeq:topics:manage`, and to read one
`codeq:queues:read` is enough ([scopes](security/scopes.md)). An administrator has
both. The tenant comes from the token.

| Route | Effect |
|---|---|
| `PUT /v1/codeq/admin/topics/{topic}/subscriptions/{name}` | Create (`201`), replace or confirm (`200`) a subscription |
| `GET /v1/codeq/admin/topics/{topic}/subscriptions/{name}` | One subscription |
| `GET /v1/codeq/admin/topics/{topic}/subscriptions` | The subscriptions of the topic, in the order of their names |
| `DELETE /v1/codeq/admin/topics/{topic}/subscriptions/{name}?deletionPolicy=Delete` | Delete; also `204` when there is none |

The topic has to exist. The name of a subscription follows the rule of a topic
name: up to 63 lowercase letters, digits and dashes, with a letter or a digit at
both ends.

`codeq topic subscription` has [a command](cli.md#codeq-topic-subscription-apply) for each
of the routes, and `codeq apply` takes [a file](cli.md#topics-and-schedules-in-a-file) with
topics and their subscriptions.

```bash
curl -X PUT http://localhost:8080/v1/codeq/admin/topics/orders/subscriptions/billing \
  -H 'Authorization: Bearer <admin-token>' \
  -H 'Content-Type: application/json' \
  -d '{"priorityTiers": [0, 3, 5], "maxAttempts": 5, "deadLetterTopicRef": "orders-dlq", "filter": {"metadata": {"region": "eu"}}}'
```

```json
{
  "tenantId": "acme", "topicName": "orders", "name": "billing", "command": "orders:billing",
  "policy": {"priorityTiers": [0, 3, 5], "maxAttempts": 5, "deadLetterTopicRef": "orders-dlq"},
  "filter": {"metadata": {"region": "eu"}},
  "version": 1, "createdAt": "2026-12-25T12:00:00Z", "updatedAt": "2026-12-25T12:00:00Z"
}
```

The body is the policy of the subscription's queue, with the fields and the rules
of the policy of a topic. `absoluteExpiry` is the exception: neither a subscription
nor a topic with subscriptions can have it, and a request for it is refused. A
`PUT` that changes nothing leaves `version` as it is.

`filter` is optional. With one, the subscription gets only the messages whose
metadata contains all of its pairs, each with exactly this value.

A topic has at most `limits.maxSubscriptionsPerTopic` subscriptions, 16 unless an
operator changes it ([limits](limits.md)). One more answers `429 quota_exceeded`.

The list is `{"subscriptions":[…],"nextCursor":"…"}`. It comes in pages, which work as
those of the [topics](../README.md#list-the-topics) do: pass `cursor=<nextCursor>` to
get the next one until `nextCursor` is absent. `limit` defaults to 100 (max 500).

## Publishing

`POST /v1/codeq/topics/{topic}/publish` gives a message to the subscriptions of a
topic. Each of them gets a task of its own.

```bash
curl -X POST http://localhost:8080/v1/codeq/topics/orders/publish \
  -H 'Authorization: Bearer <producer-token>' \
  -H 'Content-Type: application/json' \
  -d '{"messageId": "order-4711", "payload": {"total": 12}, "metadata": {"region": "eu"}}'
```

```json
{
  "messageId": "order-4711",
  "tasks": [
    {"subscription": "audit", "id": "order-4711:audit"},
    {"subscription": "billing", "id": "order-4711:billing"}
  ]
}
```

`202` means that every one of these tasks is stored. A message goes to the
subscriptions that exist when it is published. When there are none, or no filter
accepts the message, `tasks` is empty and nothing is kept of it.
[`codeq topic publish`](cli.md#codeq-topic-publish) does the same from a terminal or a
script.

The body has the fields of a create, with `messageId` for `taskId` and without
`command`:

| Field | Meaning |
|---|---|
| `payload` | Required. Every task gets it. |
| `messageId` | The ID of the message. It follows the rules of a [task ID](../README.md#name-the-task-yourself) and has at most 136 characters. Without one the server chooses it. |
| `metadata` | What the filters look at. Every task gets it. |
| `priority` | One of the `priorityTiers` of the topic. |
| `maxAttempts` | Attempts of every task. Without it the policy of each subscription decides. |
| `webhook`, `maxDeferrals`, `delaySeconds`, `runAt`, `traceParent`, `traceState` | As in a create, for every task. |
| `concurrencyKey`, `concurrencyLimit` | As in a create, for every task: see [Messages that share a key](#messages-that-share-a-key). |

`taskId`, `idempotencyKey`, `deduplicationKey` and `expiresAt` are refused with
`400 invalid_request`: `messageId` is what makes a publish safe to repeat, and a
message has no deadline.

A publish takes the token of a producer ([scopes](security/scopes.md)), counts once
for the [rate limit](limits.md#rate-limits) of the tenant, and is one request of at
most `limits.maxBodyBytes`.

`POST /v1/codeq/tasks` is not a publish. With the name of a topic as its command it
creates one task in the queue of that name, whether the topic has subscriptions or
not. A [schedule](schedules.md) creates its tasks in the same way, so it cannot
publish.

### On the producer stream

The [producer stream](streams.md) takes a `Publish` with the same fields. Its
`PublishAck` has the ID of the message and the number of its tasks, or a refusal with
the code that the HTTP API has for the same failure. HTTP and the stream know the same
messages: what was published on one can be repeated on the other.

Always give a message an ID of your own here. A stream can end before the ack has
come, and a message that the server named cannot be repeated then. The
[Go client](../README.md#publish-messages) chooses one when its caller has not, over HTTP
too, and repeats a message until all of its tasks are stored.

### The tasks of a message

What a publisher may ask for is in the policy of the topic: its `priorityTiers`.
Everything that happens to a task afterwards is in the policy of its subscription:
attempts, retry, retention, dead letters, `maxConsumers` and the throttle. The
`priorityTiers` of a subscription never refuse a message.

A task of a message has two more fields, `messageId` and `subscription`. A worker
gets them with the task, over HTTP and on the worker stream. Reading the task also
shows `recipients`, the subscriptions that the message was for.

Each of the tasks sends an [event](callbacks.md) to the `webhook` of the message when
it ends. The ID and the command of the task in it say which subscription it was for.

When one of them is dead-lettered, its payload goes to the
[dead-letter topic](../README.md#dead-letter-topics) that the policy of the
subscription names, as a task in the queue of that topic. It is not published to
the subscriptions of that topic.

### Messages that share a key

A `concurrencyKey` says what a message has in common with others: a customer or an
account, for example. All tasks of the message have it. The tasks of one subscription
with the same key [share a limit](dispatch-limits.md#tasks-that-share-a-key): the
`concurrencyLimit` of the message, or else the `maxInFlightPerKey` in the policy of
the subscription, or else 1. The tasks of another subscription do not count, so a
consumer that is behind with one customer holds up no other consumer.

With `"ordered": true` in the policy of a subscription, its workers get the messages of
a key [one at a time and in their order](dispatch-limits.md#tasks-in-order). The order is
that of the publishes you waited for: two that are on their way at the same time have
none, and one that failed takes its place when a repeat of it succeeds. The queue of such
a subscription has a single priority, and every message has that one there, whatever
`priority` it was published with.

A server with more than one [shard](../README.md#sharding) refuses a message with a key
with `400 invalid_request`. It keeps all tasks of a key on one shard, and the ID of a
task, here `<messageId>:<subscription>`, says which shard has it.

### Repeating a publish

Name your messages. A publish with an ID that was published before gets the first
answer again, and no task is created twice, also when some of them have been
finished and removed since. So repeat a publish with the same `messageId` until you
get an answer to it.

- The first publish decides who gets the message. A subscription that was created
  later, or that has another filter now, gets nothing from a repeat.
- The server knows a message by its tasks, whatever has become of the subscriptions.
  The answer to a repeat has the task of a subscription that was deleted since, as long
  as that task is there. While one task of the message is left, no subscription that
  came later gets it, also when every subscription of the first publish is deleted.
- The ID with another payload or other metadata answers `409 task_id_conflict`, and
  nothing is stored. The other fields of a repeat are not compared.
- Use an ID for one message only, in all topics of the tenant. The IDs of the
  tasks, `<messageId>:<subscription>`, are among those of all other tasks: when
  another task has one of them, the answer is `409 task_id_conflict` as well.
- An ID is free again when all tasks of the message are gone: some time after they
  were finished ([retention](../README.md#queue-topic-administration)), or when their
  subscriptions were [deleted](#deleting) with `purge=true` while they waited. A message
  that reached nobody leaves nothing, so its ID is free at once.
- The server finds the tasks of a message by their IDs, which begin with
  `<messageId>:`. The IDs of other tasks and of other messages may begin in the same
  way: `order-1:eu` is a message of its own, and its tasks are none of `order-1`. A
  publish looks at up to 1,024 such IDs on a shard. When there are more, it answers
  `409 task_id_conflict`. So do not make the ID of one message, with a colon behind it,
  the beginning of the IDs of thousands of others.
- On a server with [several shards](#several-shards) a repeat can store a task again
  that is gone already. So do not wait with it until the first tasks are.

### When a publish fails

An error answer to a publish has the field `messageId`, with the ID that the server
chose when the request had none. Send the message again with it, as
[Errors](errors.md#which-requests-to-send-again) says. An error answer without
`messageId` has stored nothing.

A message is stored for all of its subscriptions or for none, except when the
answer is [`503 publish_incomplete`](#several-shards). The
[quota](limits.md#quotas) `limits.maxQueuedPerQueue` works like that too: when the
queue of one subscription is full, the publish is refused with `429 queue_full` for
all of them, and the message says which queue it is. A subscription whose workers
are gone fills up and then stops the topic, so watch its counters, and delete the
subscription or purge its queue when nobody needs it any more. A repeat needs room
only for the tasks that are missing.

Two metrics count the messages: `codeq_topic_published_total`, and
`codeq_topic_fanout_tasks_total` for the tasks that they became. Both have the label
`topic`. A repeat that stores nothing is not counted.

### Several shards

A server with one shard, the default, writes the tasks of a message together. One
with more shards (`numShards`) writes those of one shard after those of another.
When such a write fails, some subscriptions have the message and others may be
without it. The answer is `503 publish_incomplete` then. Publish the message again,
with the `messageId` of the answer, until you get `202`: every repeat stores only
what is missing. The same can happen on one shard to a message whose tasks have more
than 16 MiB of payload together.

- What can refuse a message is asked of all shards before the first write. A repeat
  that cannot complete the message yet, because a queue is full for example, gets
  `publish_incomplete` again, and the message says why.
- The subscriptions that the first publish found are the ones that get the message
  from a repeat. Every task of the message records them, so a repeat knows them from
  any task that is left, also when the subscription of that task is gone. It stores
  the message for those of them that lack it and are still there. One that was deleted
  in the meantime gets nothing, and neither does one that came later. When no task is
  left, the ID is [free](#repeating-a-publish), and a repeat is a new message.
- In Raft mode a message with a `messageId` of yours needs one node that leads every
  shard. A task of an earlier publish of it can be on any of them, and only the node
  that leads a shard knows what is there. A message that the server names was never
  published before: it needs the first shard, which has the subscriptions, and every
  shard that gets a task of it. The nodes
  [see to that](cluster-operations.md#one-leader-for-every-shard) within about 8 seconds
  after a failure. Until then the answer is `503 leader_unavailable`, and nothing is
  stored: a repeat never answers `202` with a part of the tasks because it could not
  look at a shard.
  With `raft.keepLeadersTogether: false` the leaders stay apart, and most messages are
  refused: do not turn it off when you publish to topics.
- A task that was finished, and removed by the retention of its subscription, looks
  like one that was never stored. A repeat stores it again, unless a task that was
  stored later is still there. The retention is 24 hours unless the policy says
  something else.

## The queue of a subscription

Its command is `<topic>:<name>`, here `orders:billing`. Workers claim it like any
other command, with a grant that names it or with `*`. Everything that works on a
queue works on this one under its command: the
[counters](dispatch-limits.md#what-the-statistics-say), the listings, pause, resume,
purge and the requeue of its dead letters.

## Deleting

A subscription whose queue has tasks that wait, ready, delayed or dead-lettered,
is not deleted: the answer is `409 subscription_in_use`. With `purge=true` the
server deletes these tasks first. That takes the scope `codeq:queues:manage` too, as
the [purge](../README.md#pause-resume-and-purge-a-queue) of the queue does, which an
administrator has.

- A purge takes a few seconds at most. When more tasks wait than it deletes in that
  time, the answer is `409 subscription_in_use` again, and the message says to
  repeat the request. The subscription stays until nothing waits.
- Tasks that a worker holds stay, with or without `purge`. The worker can finish
  them. One that fails goes back to its queue, where the defaults of the server
  apply to it. Look at the counters of the queue afterwards when that matters.
- On a server with several shards [one node](cluster-operations.md#one-leader-for-every-shard)
  has to lead all of them. While the lead is split the answer is
  `503 leader_unavailable`.

A topic with subscriptions is not deleted either. That answers `409 topic_in_use`
until its subscriptions are gone.
