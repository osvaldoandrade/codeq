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

## Shards and nodes

The node that leads a shard dispatches its tasks and counts them. While one node
leads every shard, which is the normal state, the limits are exact. When several
nodes lead, each applies the limits to the shards it leads, so a queue can reach
its limit, and its rate, once per leading node.

The limits apply from [cluster version](upgrading.md#the-cluster-version) 2 on. A
Raft cluster reaches it once every node runs v0.7.0 or later. Until then tasks
are dispatched without limits, whichever node leads, and a policy with
`maxDispatchPerSecond` is refused with `503` `feature_unavailable`.

## What the statistics say

`GET /v1/codeq/admin/queues/{command}` shows the limits of a queue and how much
of them is used:

```json
{"command":"render","ready":112,"delayed":0,"inProgress":20,"dlq":0,"inFlight":20,"maxInFlight":20}
```

| Field | Meaning |
|---|---|
| `inFlight` | Tasks that count toward `maxConsumers`, over the shards this node leads |
| `maxInFlight` | `maxConsumers` of the topic; missing without a limit |
| `tenantInFlight`, `tenantMaxInFlight` | The same for all queues of the tenant; missing without `limits.tenantMaxInFlight` |
| `maxDispatchPerSecond` | The rate from the policy of the topic; missing without one |
| `throttled` | `true` when tasks are ready and the next one waits for the rate; missing otherwise |

A node that leads no shard answers without these fields, because it does not
dispatch.

| Metric | Meaning |
|---|---|
| `codeq_queue_inflight{command}` | Tasks in progress, on the node that leads them. The sum over the nodes is the number in the cluster |
| `codeq_dispatch_throttled_total{command}` | Claim attempts that the rate turned away, or left with fewer tasks than they asked for. A claim that waits counts each time it looks |
