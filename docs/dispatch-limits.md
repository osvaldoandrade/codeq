# Dispatch limits

Dispatch limits say how much of a queue the workers get at once, and how fast.
None of them refuses a request. A claim that would pass a limit finds the queue
empty: it waits as long as it would wait for a new task, and it gets a task as
soon as the limit allows one. Nobody has to poll or to give tasks back.

| Limit | Set in | What it bounds |
|---|---|---|
| `maxConsumers` | the policy of the topic | Tasks of the queue in progress |
| `limits.tenantMaxInFlight` | the configuration of the server | Tasks in progress in all queues of a tenant together |
| `maxDispatchPerSecond`, `dispatchBurst` | the policy of the topic | Tasks of the queue delivered per second |
| `concurrencyLimit`, or `maxInFlightPerKey` | the task, or the policy of the topic | Tasks of the queue in progress that [share a key](#tasks-that-share-a-key) |
| `ordered` | the policy of the topic | The same, one at a time and in the [order](#tasks-in-order) of their creation |

The policy of a queue is the one of the topic that has the name of its command
([README](../README.md#queue-topic-administration)). A queue without a topic, and
a limit of zero, has no limit. A
[paused](../README.md#pause-resume-and-purge-a-queue) queue delivers nothing,
whatever its limits allow, and uses up none of them.

## Tasks in progress

A task is in progress from the moment a worker claims it until its result is
stored, the worker gives it back (nack, defer or abandon), or its lease runs
out. One that is [cancelled](../README.md#cancel-a-task) meanwhile counts until
its worker lets go of it.

```bash
curl -X PUT http://localhost:8080/v1/codeq/admin/topics/render \
  -H 'Authorization: Bearer <admin-token>' \
  -H 'Content-Type: application/json' \
  -d '{"priorityTiers":[5],"maxAttempts":5,"deadLetterTopicRef":"render-dlq","maxConsumers":20}'
```

With this policy at most 20 tasks of `render` are in progress. The 21st claim
waits, and the end of any of the 20 wakes it.

- The limit counts tasks, not workers: a worker that holds five tasks counts
  as five. A batch claim gets as many tasks as the limit leaves.
- A limit that is lowered takes no task away from a worker. No task is delivered
  until fewer are in progress than the new limit allows.
- A limit that is raised applies to the next claim. A claim that waits already
  notices it when a task of the queue ends, and after five seconds at the latest.
- The count follows the leases, which a restarted server and a new leader read
  from the store. The limit holds across both.

`limits.tenantMaxInFlight` works in the same way over all queues of a tenant,
so that one tenant cannot occupy the workers of all others. It is the same number
for every tenant, and a queue has to satisfy both limits:

```yaml
limits:
  tenantMaxInFlight: 200
```

Add the key once every node runs v0.7.0 or later: v0.6.x refuses a configuration
file with a key it does not know.

## Tasks per second

`maxDispatchPerSecond` is the rate at which the tasks of a queue are delivered in
the long run, for a downstream system that takes a certain number of calls per
second. It is between 0.001 and 100000; 0.5 is one task every two seconds.
`dispatchBurst` is how many tasks may go out at once after a quiet time, up to
100000. Without it, that is what the rate allows in one second, and at least one.

```json
{"priorityTiers":[5],"maxAttempts":5,"deadLetterTopicRef":"mail-dlq","maxDispatchPerSecond":10,"dispatchBurst":20}
```

With this policy the workers get 20 tasks at once and then one every 100 ms. In
any 60 seconds they get at most 620.

- What counts is the delivery of a task. A task that comes back and is delivered
  again counts again.
- A batch claim gets as many tasks as may go out now, and does not wait for the
  rest.
- `maxDispatchPerSecond` does not bound the tasks in progress. When a task takes
  long, set `maxConsumers` too: a task then goes out once both limits allow it.
- A new policy applies to the next claim. A claim that waits already notices a
  higher rate after five seconds at the latest.
- The rate is kept in memory. A server that starts, and a node that becomes the
  leader, begins with a full burst.

## Tasks that share a key

The `concurrencyKey` of a task says what it has in common with other tasks of its
queue: a customer, an account, a function. Only so many tasks with the same key
are in progress at once. The rest of them waits, and the tasks of other keys, and
those without one, are delivered meanwhile.

```bash
curl -X POST http://localhost:8080/v1/codeq/tasks \
  -H 'Authorization: Bearer <producer-token>' \
  -H 'Content-Type: application/json' \
  -d '{"command":"sync-account","payload":{"page":1},"concurrencyKey":"account-42","concurrencyLimit":2}'
```

However many workers ask, at most two tasks of `sync-account` with the key
`account-42` are in progress. Each of them that ends, or that a worker gives back,
makes room for the next one and wakes a claim that waits.

- A key has 1 to 128 characters from `[A-Za-z0-9._:@+-]` and starts with a letter
  or a digit. It belongs to one queue: the same key in the queue of another
  command, or of another tenant, is another key.
- The limit is the `concurrencyLimit` of the task, from 1 to 10000. A task without
  one has the `maxInFlightPerKey` of its topic, and 1 if there is none.
- Tasks of a key may have different limits. Each is held to its own: it starts
  once fewer tasks of the key than that are in progress. The one that is first in
  line goes first. The ones behind it wait for it, also when their limits are
  higher.
- When tasks of a key wait with several priorities, the room goes to the highest.
- A changed `maxInFlightPerKey` or `ordered` applies to the tasks that wait, and
  takes no task away from a worker. A claim that waits already notices it when a
  task of the queue ends, and after five seconds at the latest.
- An `idempotencyKey` or a `deduplicationKey` next to a `concurrencyKey` counts
  among the tasks with that key: with another `concurrencyKey` it makes another
  task. A retry that repeats the whole request finds the task it made.
- `taskId` and `concurrencyKey` exclude each other on a server with more than one
  [shard](../README.md#sharding), because the server keeps the tasks of a key
  together by the IDs it gives them.
- The tasks of a [schedule](schedules.md) have no key, and neither has the copy
  that a [dead-letter topic](../README.md#dead-letter-topics) gets.

The two fields are also accepted for each item of `POST /tasks/batch`, on the
producer stream (`concurrency_key`, `concurrency_limit`), by the Go producer client
and by `codeq task create`. A message that is published to a topic has them
[for all of its tasks](subscriptions.md#messages-that-share-a-key). Every reader of the
task gets them back.

The limit counts leases. A worker that goes on after its lease has run out works
next to the one that got the task, or its room, after it. Send heartbeats, and stop
when one is refused.

### Tasks in order

With `"ordered": true` in the policy of the topic, the tasks of a key are delivered
one at a time and in the order of their creation, whatever limits they have:

```json
{"priorityTiers":[5],"maxAttempts":5,"deadLetterTopicRef":"account-events-dlq","ordered":true}
```

- A task that comes back (nack, defer, abandon or a lost lease) is delivered again
  before the ones behind it. While it waits for its delay, its key waits with it.
- The next task starts when the one before it has ended: as completed, as
  cancelled, or in the dead-letter queue. A task that fails each time holds its key
  until its last attempt, and `maxAttempts` and `retry` of the topic say how long
  that takes. A worker that knows that no other run can help ends the task with the
  result `FAILED`.
- A task that is requeued from the dead-letter queue goes to the end.
- A task that is created with a delay does not hold its key. The ones behind it may
  start before it is due. Once it is due, it is the next one.
- Different keys have no order among each other, and tasks without a key have
  none.
- `priorityTiers` has a single priority, and `maxInFlightPerKey` is at most one. A
  `PUT` with anything else answers `422 validation_failed`.

The order is that of the creates a producer has waited for: two creates that are on
their way at the same time have none. Wait for the answer to one before you send
the next, or send them in one batch. A batch is created in the order it is written
in, over HTTP and on the producer stream. If a create in the middle of it is
refused, for example with `queue_full`, the ones behind it are created all the same,
and the refused one goes to the end when you send it again.

## Shards and nodes

The node that leads a shard dispatches its tasks and counts them. While one node
leads every shard, which is the normal state, the limits are exact. When several
nodes lead, each applies the limits to the shards it leads, so a queue can reach
its limit, and its rate, once per leading node. After a failure that lasts until
[one node leads them all again](cluster-operations.md#one-leader-for-every-shard),
some seconds later. The limit and the order of a key are always exact, because all
tasks of a key are in one shard.

The limits apply from [cluster version](upgrading.md#the-cluster-version) 2 on. A
Raft cluster reaches it once every node runs v0.7.0 or later. Until then tasks
are dispatched without limits, whichever node leads. A policy with
`maxDispatchPerSecond`, `maxInFlightPerKey` or `ordered`, and a create with a
`concurrencyKey`, are refused with `503` `feature_unavailable`.

## What the statistics say

`GET /v1/codeq/admin/queues/{command}` shows the limits of a queue and how much
of them is used:

```json
{"command":"render","ready":112,"delayed":0,"inProgress":20,"dlq":0,"readyByPriority":[{"priority":0,"count":112}],"paused":false,"inFlight":20,"maxInFlight":20}
```

| Field | Meaning |
|---|---|
| `inFlight` | Tasks that count toward `maxConsumers`, over the shards this node leads |
| `maxInFlight` | `maxConsumers` of the topic; missing without a limit |
| `tenantInFlight`, `tenantMaxInFlight` | The same for all queues of the tenant; missing without `limits.tenantMaxInFlight` |
| `maxDispatchPerSecond` | The rate from the policy of the topic; missing without one |
| `throttled` | `true` when tasks are ready and the next one waits for the rate; missing otherwise |
| `parked` | Of the `ready` tasks, those that wait for their [key](#tasks-that-share-a-key), as far as the leader has them in memory; missing when there are none |
| `held` | Of the `delayed` tasks, those that hold their key because the queue is `ordered`; missing when there are none |

A node that leads no shard answers without these fields, because it does not
dispatch.

| Metric | Meaning |
|---|---|
| `codeq_queue_inflight{command}` | Tasks in progress, on the node that leads them. The sum over the nodes is the number in the cluster |
| `codeq_dispatch_throttled_total{command}` | Claim attempts that the rate turned away, or left with fewer tasks than they asked for. A claim that waits counts each time it looks |
| `codeq_dispatch_parked{command}` | Ready tasks that wait for their key, as `parked` shows them |

A key that is full is no fault. Tasks that stay `parked` while `inFlight` is low wait
for a few keys: look at the tasks in progress
([`state=inProgress`](../README.md#list-the-tasks-of-a-queue-state)), whose
`concurrencyKey` says which.
