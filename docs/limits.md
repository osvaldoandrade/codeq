# Limits

A server refuses a request that is over one of these limits. It never cuts the
request down to the limit. The answer names the limit and, except for the size
of a body, the setting that holds it.

- [Limits of a request](#limits-of-a-request): how large, how long, how many at
  once.
- [Quotas](#quotas): how much a tenant may keep on the server.
- [Rate limits](#rate-limits): how many requests a tenant may send.
- [On the streams](#on-the-streams), [command names](#command-names) and
  [limits without a setting](#limits-without-a-setting).

## Limits of a request

| Setting | Environment | Default | What it bounds | Answer |
|---|---|---|---|---|
| `limits.maxBodyBytes` | `LIMITS_MAX_BODY_BYTES` | `1048576` (1 MiB) | The body of a create, a batch create, a [publish](subscriptions.md#publishing), a result and a batch of results | `413 payload_too_large` |
| `limits.maxDelaySeconds` | `LIMITS_MAX_DELAY_SECONDS` | `2592000` (30 days) | How far ahead `delaySeconds` and `runAt` may put a task | `400 invalid_request` |
| `limits.maxLeaseSeconds` | `LIMITS_MAX_LEASE_SECONDS` | `43200` (12 hours) | `leaseSeconds` of a claim and `extendSeconds` of a heartbeat, so the end of a lease is never further ahead | `400 invalid_request` |
| `limits.maxCreateBatch` | `LIMITS_MAX_CREATE_BATCH` | `100` | Tasks in one batch create | `400 invalid_request` |
| `limits.maxResultBatch` | `LIMITS_MAX_RESULT_BATCH` | `100` | Results in one batch of results | `400 invalid_request` |
| `limits.maxClaimBatch` | `LIMITS_MAX_CLAIM_BATCH` | `10` | Tasks one batch claim, or one `Ready` of a worker stream, may ask for | `400 invalid_request` |
| `limits.minScheduleIntervalSeconds` | `LIMITS_MIN_SCHEDULE_INTERVAL_SECONDS` | `1` | How often a schedule may fire: the least number of seconds between any two of its slots, checked when it is stored | `400 invalid_request` |
| `limits.maxReadyPerStream` | `LIMITS_MAX_READY_PER_STREAM` | `1024` | `Ready` requests that one worker stream [holds open](#on-the-streams). `0` is no limit | `rate_limited` on the stream |

One setting of the group refuses nothing. A claim over it waits until the tenant
has fewer tasks in progress ([dispatch limits](dispatch-limits.md)):

| Setting | Environment | Default | What it bounds |
|---|---|---|---|
| `limits.tenantMaxInFlight` | `LIMITS_TENANT_MAX_IN_FLIGHT` | `0` (no limit) | Tasks in progress in all queues of one tenant together |

```yaml
limits:
  maxBodyBytes: 4194304
  maxClaimBatch: 32
```

A missing key means the default, and so does a value of zero, except where zero
is no limit: for `maxReadyPerStream` and for the quotas that are off by default.
A value out of range stops the server at startup with the name of the setting:

- `maxBodyBytes` is from 1 KiB to 256 MiB, and at most 16 MiB in Raft mode,
  because a follower forwards no larger request to the leader.
- `maxDelaySeconds` and `maxLeaseSeconds` are at least 1.
  `defaultLeaseSeconds` may not be larger than `maxLeaseSeconds`.
- The batch limits are from 1 to 10000.
- `minScheduleIntervalSeconds` is at least 1. The default allows every schedule,
  since no rule fires more often than once a second.
- `tenantMaxInFlight` and `maxReadyPerStream` are from 0 to 2147483647, and a
  quota is from 0 to 1000000000000.
- `maxSubscriptionsPerTopic` is from 1 to 100.

A follower applies `maxBodyBytes` before it forwards a request, and the leader
applies all of them. Give all nodes of a cluster the same limits.

## Quotas

A quota bounds what one tenant keeps on the server. Each one is off until you
set it, except the one for the subscriptions of a topic.

| Setting | Environment | Default | What it bounds | Answer |
|---|---|---|---|---|
| `limits.maxQueuedPerQueue` | `LIMITS_MAX_QUEUED_PER_QUEUE` | `0` (none) | Tasks that wait in one queue, which is one command of one tenant. Ready and delayed tasks count, tasks in progress do not | `429 queue_full` |
| `limits.maxSchedulesPerTenant` | `LIMITS_MAX_SCHEDULES_PER_TENANT` | `0` (none) | Schedules of a tenant | `429 quota_exceeded` |
| `limits.maxTopicsPerTenant` | `LIMITS_MAX_TOPICS_PER_TENANT` | `0` (none) | Topics of a tenant | `429 quota_exceeded` |
| `limits.maxSubscriptionsPerTopic` | `LIMITS_MAX_SUBSCRIPTIONS_PER_TOPIC` | `16` | [Subscriptions](subscriptions.md) of a topic. A message is stored once for each of them | `429 quota_exceeded` |

A quota refuses only what is new:

- A task that is on the server already goes back to its queue after a nack, a
  defer, an expired lease or a requeue of dead letters, however full the queue
  is. A [dead-letter topic](../README.md#dead-letter-topics) gets its copies in
  the same way. So a queue can hold more tasks than its quota.
- A create that repeats a `taskId`, an `idempotencyKey` or a
  `deduplicationKey` gets the task it names, also when the queue is full.
- In a batch create, the tasks that fit are created and each of the others has
  `queue_full` in its place.
- A [publish](subscriptions.md#when-a-publish-fails) needs room in the queue of
  every subscription that gets the message. When one of them is full, no
  subscription gets it.
- A topic, a schedule or a subscription that exists can be stored again.
- Nothing is removed when you set a quota below what is there.

A queue that is full makes room with every task that a worker claims. The
answer has `Retry-After: 5`. A [paused](../README.md#pause-resume-and-purge-a-queue)
queue gives out no task, so it fills up and stays full until it is resumed or
purged. A schedule that is due while its queue is full
[misses the slot](schedules.md#missed-slots) and goes on with the next one.

The number of waiting tasks is exact, also right after a restart or a change of
the leader. A node counts the shards it leads, and
[one node leads them all](cluster-operations.md#one-leader-for-every-shard). While
they have different leaders, for some seconds after a failure, each of these nodes
applies the quota to its own shards, and the queue can hold more.

The counter `codeq_quota_refused_total` has every refusal. Its label `quota` is
the name of the setting, `maxQueuedPerQueue` for example.

## Rate limits

A rate limit bounds how many requests a tenant sends: `burstSize` of them at
once, and `requestsPerMinute` after that. All tokens of the tenant share it, and
so do HTTP and the gRPC streams.

| Setting | Environment | Default | What it bounds |
|---|---|---|---|
| `rateLimit.producer.requestsPerMinute` | `RATE_LIMIT_PRODUCER_REQUESTS_PER_MINUTE` | `0` (none) | Creates of a tenant. A batch create over HTTP counts once, and on a producer stream every create in a batch counts. A [publish](subscriptions.md#publishing) counts once, however many subscriptions get the message. A [cancel](../README.md#cancel-a-task) and a [run of a schedule](schedules.md#run-now) count too |
| `rateLimit.producer.burstSize` | `RATE_LIMIT_PRODUCER_BURST_SIZE` | `0` (none) | How many of them may come at once |
| `rateLimit.worker.requestsPerMinute` | `RATE_LIMIT_WORKER_REQUESTS_PER_MINUTE` | `0` (none) | Claims of a tenant: a claim or a batch claim over HTTP, and a `Ready` on a worker stream. Each counts once, however many tasks it asks for |
| `rateLimit.worker.burstSize` | `RATE_LIMIT_WORKER_BURST_SIZE` | `0` (none) | How many of them may come at once |
| `rateLimit.admin.requestsPerMinute` | `RATE_LIMIT_ADMIN_REQUESTS_PER_MINUTE` | `0` (none) | Cleanups of expired tasks by a tenant |
| `rateLimit.admin.burstSize` | `RATE_LIMIT_ADMIN_BURST_SIZE` | `0` (none) | How many of them may come at once |
| `rateLimit.webhook.requestsPerMinute` | `RATE_LIMIT_WEBHOOK_REQUESTS_PER_MINUTE` | `0` (none) | Webhook deliveries to one URL, whatever the tenant |
| `rateLimit.webhook.burstSize` | `RATE_LIMIT_WEBHOOK_BURST_SIZE` | `0` (none) | How many of them may go out at once |

```yaml
rateLimit:
  worker:
    requestsPerMinute: 60000
    burstSize: 2000
```

A rate limit is off until both of its numbers are above zero. When only one of
them is, the server logs a warning with the event `codeq_rate_limit_incomplete`
as it starts, and limits nothing.

What happens over the rate depends on the request:

- A request over HTTP is refused with `429 rate_limited`, and `Retry-After` has
  the seconds to wait.
- A create or a publish on a producer stream is refused with `rate_limited` in its
  ack. The message has the seconds to wait.
- A `Ready` on a worker stream is not refused. The server holds it until the
  tenant may claim again, so the workers get their tasks more slowly.
- A webhook that says that a queue has tasks is dropped. The one that says how a
  task has [ended](callbacks.md) waits.

Nothing else is limited. A worker can always send a heartbeat, a nack or a
result for a task that it holds. Reads and the tasks that a schedule creates by
itself do not count either.

A stream worker sends one `Ready` for each task or, with a `BatchSize`, for each
batch of tasks. So `rateLimit.worker` also bounds how many tasks all the workers
of a tenant get in a minute. For the pace of one queue there is
[`maxDispatchPerSecond`](dispatch-limits.md) in the policy of its topic.

Every node counts by itself. In a cluster the leader handles all of these
requests, so its count is the one that matters. A request that a follower
forwards to it counts once. A new leader starts with the full `burstSize`.

The counter `codeq_rate_limit_hits_total` has every request over a rate, with
the labels `scope` (`producer`, `worker`, `admin` or `webhook`) and `operation`.
A `Ready` that has to wait counts once.

## On the streams

The same limits hold on the producer and the worker [stream](streams.md), and the
refusal has the same code ([errors](errors.md#streams)):

- `maxBodyBytes` bounds the payload of one message: `payload` of a create or a
  publish, `result_json` and `error` of a result. The payloads of a batch count
  together, as in the body of an HTTP batch.
- A batch over a limit is refused as a whole, with the refusal in every ack.
- A `Ready` for more tasks than `maxClaimBatch` is refused, and
  `workerclient.Client.Run` returns the error. A worker whose `BatchSize` is larger
  needs a higher limit or a smaller batch.
- A `Ready` is open until the server answers it, and a worker has one open for
  each free slot. `maxReadyPerStream` bounds the open ones, so that a faulty
  worker cannot make the server hold any number of them. The default is far above
  the slots of a usual worker. Raise it for a worker with a larger `Concurrency`:
  a `Ready` beyond the limit is refused with `rate_limited`, so the slot has to
  [ask again](errors.md#streams). `codeq_rate_limit_hits_total` counts it with the
  operation `open_ready`.
- The server works on at most 1024 messages of a stream at a time, besides the
  open `Ready` requests. So the memory that a stream takes is bounded. If you write
  a client, read the answers while you send: the server stops reading the stream
  when that many of its messages are unanswered.
- Both listeners receive messages of up to four times `maxBodyBytes`, and at
  least 1 MiB, so that a message somewhat over the limit is still answered. A
  larger one ends the stream with `RESOURCE_EXHAUSTED`. `max_message_bytes` of the
  `HelloAck` has the size.
- A connection and a stream have [limits without a setting](#limits-without-a-setting)
  as well. If you write a client, send `Hello` as soon as the stream is open. The
  gRPC library answers the pings of the server.

## Command names

A task, a schedule or a topic is created under a name of 1 to 200 characters
from `[A-Za-z0-9._:@+-]` that starts with a letter or a digit, the rule of task
IDs. Any other name is refused: `400 invalid_request` for a task and
`422 validation_failed` for the command of a schedule. The name of a topic
follows a stricter rule: a DNS label of up to 63 characters.

Only creating is held to this rule. Tasks that an older release stored under
another name can be read, claimed and completed. A schedule stored under one
keeps firing, and the server logs a warning with the event
`codeq_schedule_old_command`, at most once an hour for each schedule. To move
it, store a schedule under a new command, let the workers claim both, and
delete the old one. Storing the old one again, to pause it for example, is
refused like any other create.

## Limits without a setting

| What | Limit | Answer |
|---|---|---|
| The body of every request that carries no payload, such as a claim, a heartbeat, a topic or a schedule | 1 MiB | `413 payload_too_large` |
| A progress value | 64 KiB of compact JSON | `413 payload_too_large` |
| The `metadata` of a task | 16 entries, with keys of 64 characters and values of 256 bytes ([the rule](../README.md#put-metadata-on-a-task)) | `400 invalid_request` |
| The `concurrencyKey` of a task | 128 characters from those of a task ID ([the rules](dispatch-limits.md#tasks-that-share-a-key)) | `400 invalid_request` |
| `concurrencyLimit` of a task | 1 to 10000. As `maxInFlightPerKey` of a topic, 0 to 10000 | `400 invalid_request`, `422 validation_failed` |
| The `name` of an inline artifact (`contentBase64`) of a result | A path that stays with its result, such as `logs/out.txt`. It has up to 3072 bytes, and each part of it up to 255. `../log.txt` and an empty name are refused, and so is a name that is the directory of another inline artifact of the result, such as `logs` next to `logs/out.txt`. Two with the same name are one file, with the content of the last one. The `name` of a linked one (`url`) is free | `400 invalid_request` |
| `reason` of a cancel | 1024 bytes | `400 invalid_request` |
| How long the server remembers an `idempotencyKey` | [As long as it keeps the task](../README.md#repeat-a-create-safely). After that a create with the key makes a new task. The key itself [leaves the store later](observability.md#what-the-server-removes-by-itself), after some minutes in a small store | none |
| The header `X-Worker-Id` | 255 printable ASCII characters, with no space at either end | `400 invalid_request` |
| The header `X-Request-Id` | 128 bytes. The server gives the request another ID if it is longer | none |
| A page of a task listing | 500 tasks | `400 invalid_request` |
| A page of the list of the queues | 500 queues | `400 invalid_request` |
| A page of the [callbacks](callbacks.md#callbacks-that-did-not-arrive) | 500 callbacks | `400 invalid_request` |
| [Result callbacks](callbacks.md#many-receivers-and-slow-ones) that a node delivers at the same time | 256, and 64 to one host and port. Each holds its event in memory, which is as large as the result | none: the others wait in the store |
| What a listing with a `metadata` filter reads | The page ends after 5,000 tasks, however few of them match, and has a `nextCursor` | none |
| What a listing of `completed`, `failed` or `cancelled` tasks looks at | The page ends after 10,000 finished tasks of a shard, however few of them have that status, and has a `nextCursor` | none |
| A page of the [topics](../README.md#list-the-topics) or the [schedules](schedules.md#list-the-schedules) of a tenant | 500 topics or schedules | `400 invalid_request` |
| A page of the [audit trail](audit.md) | 500 records | `400 invalid_request` |
| What a listing of the audit trail reads with a filter for the action, the actor or the target | The page ends after 5,000 records, however few of them match, and has a `nextCursor` | none |
| A requeue of a dead-letter queue | 1000 tasks per call | `400 invalid_request` |
| `waitSeconds` of a claim and of a result | Longer waits end after 30 and 60 seconds | none |
| `delaySeconds` of a nack or a defer | A longer delay is `backoffMaxSeconds`; the answer says which delay was applied | none |
| `Hello`, the first message of a stream | Within 10 seconds | The stream ends with `DEADLINE_EXCEEDED` |
| `worker_id` of a `Hello` | 255 printable ASCII characters, with no space at either end | The stream ends with `INVALID_ARGUMENT` |
| The streams of one connection | 1000 | The client waits until one of them ends, or uses another connection |
| The handshakes of a connection to a stream listener | 10 seconds | The connection ends |
| A connection to a stream listener from which nothing comes | After 30 seconds the server sends a ping, and waits 10 seconds for the answer | The connection ends, and its streams with it |
| The pings of a client on a connection to a stream listener | One in 5 seconds, while it has a stream | The connection ends with the text `too_many_pings`, and its streams with it |
