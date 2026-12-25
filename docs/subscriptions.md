# Subscriptions of a topic

A task goes to one worker. A topic with subscriptions gives several consumers a
copy each: billing, search and audit all get every order, and none of them waits
for another. Each subscription is a queue of its own, so its copies are claimed,
retried, dead-lettered and finished apart from those of the others.
[ADR 0025](adr/0025-fan-out-topics.md) explains the design.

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
- On a store with several shards one node has to lead all of them. While the lead
  is split the answer is `503 leader_unavailable`.

A topic with subscriptions is not deleted either. That answers `409 topic_in_use`
until its subscriptions are gone.
