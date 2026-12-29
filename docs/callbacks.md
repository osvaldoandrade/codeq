# Result callbacks

The producer of a task can name a `webhook`: a URL to which codeQ posts an event
when the task has ended. The commit that ends the task also stores the callback, so
a restart, a crash or a change of the leader does not lose it.
[ADR 0026](adr/0026-durable-callbacks-and-events.md) explains the design.

```bash
curl -X POST http://localhost:8080/v1/codeq/tasks \
  -H 'Authorization: Bearer <producer-token>' \
  -H 'Content-Type: application/json' \
  -d '{"command":"GENERATE_MASTER","payload":{"jobId":"j-123"},"webhook":"https://app.example.com/codeq"}'
```

A [schedule](schedules.md) can name the `webhook` of its tasks too, and so can a
message that is [published to a topic](subscriptions.md#publishing). The operator
decides which destinations are allowed
([outbound policy](../deploy/config/README.md#outbound-policy-for-callbacks)), and
a create with any other URL answers `400 invalid_request`.

A task without a `webhook` sends nothing. Its producer can wait for the result
with `GET /v1/codeq/tasks/{id}/result?waitSeconds=30`.

## The event

```json
{
  "id": "evt-9f2c51d07a3be846-4f0c…",
  "type": "task.completed",
  "occurredAt": "2026-12-25T10:00:21.4Z",
  "tenantId": "acme",
  "task": {
    "id": "4f0c…", "command": "GENERATE_MASTER", "status": "COMPLETED",
    "attempts": 1, "deferrals": 0, "metadata": {"customer": "42"}
  },
  "result": {"ok": true},
  "error": "",
  "artifacts": []
}
```

| `type` | How the task ended | `task.status` |
|---|---|---|
| `task.completed` | Its worker submitted a result with `COMPLETED` | `COMPLETED` |
| `task.failed` | Its worker said that no other run can help: a result with `FAILED`, or a nack with `"retryable": false` | `FAILED` |
| `task.dead_lettered` | Its last delivery was nacked, or the lease of it ran out, or the task came back unused more than `maxDeferrals` times | `FAILED` |
| `task.cancelled` | Somebody [cancelled](../README.md#cancel-a-task) it | `CANCELLED` |
| `task.expired` | Its [absolute deadline](absolute-expiry.md) passed first | `EXPIRED` |

- `task` is the task as it was when it ended. `GET /v1/codeq/tasks/{id}` has its
  other fields, such as `priority` and `concurrencyKey`, for as long as the server
  keeps the task.
- `result`, `error` and `artifacts` are what it ended with. `result` is `null`
  when the worker sent none. `artifacts` is always a list, which can be empty.
- `occurredAt` is when the task ended. For `task.expired` that is the deadline.
  The event follows when the server removes the task, usually within half a minute.
- `contentExpired` is `true` in an event that is sent after the
  [absolute deadline](absolute-expiry.md) of its task, and is left out otherwise.
  Nothing that was in a task is kept past its deadline, so `result` is `null` then,
  `error` is empty, and there are no `artifacts` and no `metadata`. That is so for
  every `task.expired`, and for another event when no attempt before the deadline
  has succeeded.

A task that is deleted or purged has not ended, and sends nothing.

A message that is published to a topic becomes a task for each
[subscription](subscriptions.md), and every one of them sends an event of its own.
`task.id` is `<messageId>:<subscription>` there, and `task.command` is
`<topic>:<subscription>`. None of them is `task.expired`, because a message has no
deadline.

Later releases can add fields, and types of events
([compatibility](compatibility.md#callbacks)). Ignore the ones you do not know.

The [OpenAPI document](api.md) describes the event as the webhook `taskEnded`, with
its headers and the schema `TaskEvent`. Tools that know OpenAPI 3.1 make the types of
a receiver from it.

### Receivers of the older body

Before v0.9.0 the body was not an event. It had `taskId`, `eventType`, `status`,
`result`, `error`, `artifacts`, which could be `null`, and `completedAt`. v0.9.0 sent
all of them, next to the fields of the event, and v1.0.0 has dropped four:

| Gone since v1.0.0 | Read instead |
|---|---|
| `taskId` | `task.id` |
| `eventType` | `task.command` |
| `status` | `task.status` |
| `completedAt` | `occurredAt` |

A `status` of `FAILED` can be a `task.failed` or a `task.dead_lettered`, and
`EXPIRED` is new. Before v0.9.0 a task that expired sent nothing.

The event is made when the task ends, and every attempt sends it as it was made. So
one that v0.9.0 has stored still has the four fields, also when a later release sends
it or an administrator has it sent again. During the upgrade to v1.0.0 a receiver gets
events with them and without them, depending on which node led the shard of the task
when it ended.

A cluster below [version 4](#in-a-cluster) sends no events. Its callbacks have the
older body in every release.

## Headers

| Header | Value |
|---|---|
| `X-CodeQ-Event-Id` | The `id` of the event. It is the same on every attempt to deliver it |
| `X-CodeQ-Delivery-Attempt` | `1` on the first attempt, `2` on the second and so on |
| `X-CodeQ-Timestamp` | When this attempt was sent, in Unix seconds |
| `X-CodeQ-Signature` | The HMAC-SHA256 of `<timestamp>.<body>`, in hexadecimal digits |
| `Authorization` | `Basic` with the user name and the password in the URL of the `webhook`, when it has them |
| `traceparent`, `tracestate` | The [trace](../README.md#follow-a-trace-through-the-queue) of the task |

The timestamp and the signature are there when the server has a
`webhookHmacSecret`, which `env: prod` requires. There is one secret for the whole
installation.

## What a receiver does

1. **Check the signature** over the body as it arrived, before parsing it, and
   refuse a timestamp that is some minutes old:

   ```python
   expected = hmac.new(secret, timestamp + b"." + body, hashlib.sha256).hexdigest()
   if not hmac.compare_digest(expected, signature):
       return 401
   ```

2. **Answer with a `2xx` within 15 seconds.** Only the status counts. Work that
   takes longer comes after the answer. Answer with a `2xx` to an event that you do
   not want, too: with any other answer it comes back about 70 times in a day.
3. **Expect an event more than once.** When the answer is lost, or the leader
   changes at that moment, the event is sent again. Remember the `id` of the events
   that were handled, for as long as attempts can go on, which is a day by default,
   and answer a repeat with a `2xx`.
4. **Do not rely on the order.** The events of different tasks overtake each
   other. A dead letter that is requeued ends again and has another event, with
   another `id`. Its `occurredAt` tells which one is later.

## Attempts

**codeQ sends a callback until the receiver answers `2xx`, for 24 hours at most.**

An attempt has failed when there is another answer, or none within 15 seconds. The
next one follows after a pause that doubles each time, from 2 seconds to half an
hour. Half of the pause is random, so that the callbacks a receiver has missed do not
all come back at once.

| Setting | Environment | Default | Meaning |
|---|---|---|---|
| `resultWebhookWindowSeconds` | `RESULT_WEBHOOK_WINDOW_SECONDS` | `86400` | How long after the end of the task an attempt may start |
| `resultWebhookMaxAttempts` | `RESULT_WEBHOOK_MAX_ATTEMPTS` | `0` | Attempts before the callback is given up. `0` leaves that to the window |
| `resultWebhookBaseBackoffSeconds` | `RESULT_WEBHOOK_BASE_BACKOFF_SECONDS` | `2` | The first pause |
| `resultWebhookMaxBackoffSeconds` | `RESULT_WEBHOOK_MAX_BACKOFF_SECONDS` | `1800` | The longest pause |

With the defaults a receiver that is down all day gets each callback about 70 times.
Once it is back, it hears of the tasks that end from then on at once, and of the ones
before within half an hour. A shorter longest pause brings those sooner and costs
attempts: with 60 seconds there are about 1,900 in a day.

Before v0.9.0 the defaults were five attempts and a longest pause of 60 seconds, so a
receiver that was down for more than half a minute missed its callbacks. A value that
you have set still counts. `resultWebhookMaxAttempts: 5` came with the example
configuration of v0.8 and earlier: delete it to have the day.

The window also runs while a callback cannot go out: when no node leads, or when
there are more callbacks than the receiver takes. A callback whose turn comes after
its window gets one attempt all the same, unless its receiver is known to be silent.

A destination that the [outbound policy](../deploy/config/README.md#outbound-policy-for-callbacks)
does not allow is given up at once. The policy is applied on every attempt, also to
a callback that was stored before the policy changed.

A redirect is followed with `307` and `308` only, and each step has to pass the
outbound policy. After any other redirect the request would be a `GET` without the
event, so it counts as a failed attempt.

### Many receivers and slow ones

A receiver that is down does not hold back the callbacks to others. A node has at
most 256 deliveries in progress, and at most 64 to one host and port. A receiver
starts with 8, gets twice as many with every answer and half as many after an
attempt without one. All the receivers that do not answer share half of the 256.
Tenants take turns, and so do the receivers of a tenant.

To bound the callbacks to one URL further, set
[`rateLimit.webhook`](limits.md#rate-limits). They wait then, and none is lost
before its window ends.

## Callbacks that did not arrive

A callback that was given up is kept with its task. A token with the scope
`codeq:dlq:manage`, or an administrator, can list these callbacks and have one sent
again, for the tenant of the token:

```bash
curl 'http://localhost:8080/v1/codeq/admin/callbacks?state=failed&limit=100' \
  -H 'Authorization: Bearer <admin-token>'
```

```json
{
  "callbacks": [
    {
      "id": "evt-9f2c51d07a3be846-4f0c…", "type": "task.completed", "state": "failed",
      "taskId": "4f0c…", "command": "GENERATE_MASTER", "webhook": "https://app.example.com/codeq",
      "occurredAt": "2026-12-25T10:00:21.4Z", "attempts": 74,
      "lastAttemptAt": "2026-12-26T09:48:03.2Z", "lastError": "answered 503"
    }
  ],
  "nextCursor": "…"
}
```

`state` is required: `failed`, or `pending` for the callbacks that are still being
delivered, which also have a `nextAttemptAt`. `limit` is 100 by default and 500 at
most. While there is a `nextCursor`, pass it as `cursor` to get the next page.
`webhook` is the URL as the task has it, so whoever may list callbacks sees what is
in it.

```bash
curl -X POST http://localhost:8080/v1/codeq/admin/callbacks/evt-9f2c51d07a3be846-4f0c…/redeliver \
  -H 'Authorization: Bearer <admin-token>'
```

The answer is `202` before the attempt is made. The callback gets a whole window
again, and all its attempts if they have a limit, with the same `id` and the same
event. One that is `pending` stays as it is. The answer for a callback that has
arrived, or whose task is gone, is `404 not_found`.
[`codeq callback list`](cli.md#codeq-callback-list) and
[`codeq callback redeliver`](cli.md#codeq-callback-redeliver) send these two requests.

`lastError` says in words what became of the last attempt. It is for people, and
the words may change in any release:

| `lastError` | What happened |
|---|---|
| `answered 503` | The receiver answered with another status than `2xx`. A redirect that was not followed is named as one |
| `no answer in time` | No answer came within 15 seconds |
| `the receiver did not answer in time` | The window ended while the receiver was silent, so there was no other attempt |
| `connection refused`, `the host name does not resolve`, `the certificate was not accepted: …`, `the connection was closed without an answer`, `the request failed` | There was no connection, or it broke |
| `destination not allowed: …` | The outbound policy refused the destination |

## When something happens to the task meanwhile

| | A callback that is pending | A callback that was given up |
|---|---|---|
| The task is deleted or purged, or its retention ends | is delivered all the same | goes with the task |
| The task is requeued from the dead letters | is delivered; the next end of the task has an event of its own | stays with the task |
| The task has an [absolute deadline](absolute-expiry.md) and is completed or cancelled, so that nothing else is left of it | is delivered; given up, it is gone | |
| The absolute deadline of the task passes | is delivered with `contentExpired`, and without what was in the task | goes with the task |

A pending callback holds the whole event. The result can therefore stay in the
store for as long as the window lasts, even if its task is gone. Only an absolute
deadline ends that sooner.

The copy of a dead letter in a
[dead-letter topic](../README.md#dead-letter-topics) has no `webhook`. The end of the
original is what the producer hears of.

## In a cluster

The node that leads the shard of a task delivers its callbacks. After a change of
leader the calls come from another address: let a receiver behind a firewall accept
all nodes. Set the `resultWebhook*` and `webhooks` settings alike on every node.

The new leader sends again what the old one was sending at that moment, with the same
`id`, because the old one can no longer store that it has arrived. The nodes also move
the leadership of a shard [on purpose](cluster-operations.md#one-leader-for-every-shard).

A server that [stops](cluster-operations.md#stop-a-node) starts no more deliveries and
gives the ones in progress three seconds. An answer that comes in that time counts.
What is left waits in the store for the next leader, or for the next start.

All of this is the feature `callback-outbox`, which waits for
[cluster version](upgrading.md#the-cluster-version) 4. A cluster reaches it by
itself once every node runs v0.9.0. Until then callbacks work as in v0.8:

- they are kept in memory, and a node that restarts loses the ones it has not
  delivered, also when it restarts for the upgrade;
- they get five attempts, or as many as you have set. From the seventh one on the
  pauses are longer than in v0.8, unless you have set the longest pause;
- the body is the older one;
- the two routes above answer `503 feature_unavailable`.

A node can go back to v0.8 until the cluster version is 4, because nothing is
stored before that. v0.8 refuses a configuration file with
`resultWebhookWindowSeconds`: set it once every node runs v0.9.0, and delete it
before a node goes back.

A [backup](recovery.md) has the callbacks that were pending. A cluster that is restored
from it delivers them, also the ones that have arrived since, with the same `id`. A task
that had finished after the backup runs again, and its new end has an event of its own.

## Metrics and log

The [metrics](observability.md#callbacks) say how many callbacks are pending or were
given up, how old the oldest pending one is, and what became of the attempts. A callback
is given up a day after the end of its task by default, and counts as a failure only
then. The age of the oldest one says much sooner that a receiver is down, and the alert
[`CodeqCallbacksLate`](observability.md#codeqcallbackslate) watches it.

The server logs a warning with the event `codeq_callback_given_up` for each
callback that it gives up, with the `id`, the task, the command, the tenant, the
host and port of the receiver and the reason. `kept` is `false` when the task is
gone, and the callback with it. Who had one sent again is in the
[audit trail](audit.md), as `callback.redeliver`. The URL of a webhook can hold
credentials, so no metric, log line, trace or audit record has it.
