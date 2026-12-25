# Limits

A server refuses a request that is over one of these limits. It never cuts the
request down to the limit. The answer names the limit and, except for the size
of a body, the setting that holds it.

| Setting | Environment | Default | What it bounds | Answer |
|---|---|---|---|---|
| `limits.maxBodyBytes` | `LIMITS_MAX_BODY_BYTES` | `1048576` (1 MiB) | The body of a create, a batch create, a result and a batch of results | `413 payload_too_large` |
| `limits.maxDelaySeconds` | `LIMITS_MAX_DELAY_SECONDS` | `2592000` (30 days) | How far ahead `delaySeconds` and `runAt` may put a task | `400 invalid_request` |
| `limits.maxLeaseSeconds` | `LIMITS_MAX_LEASE_SECONDS` | `43200` (12 hours) | `leaseSeconds` of a claim and `extendSeconds` of a heartbeat, so the end of a lease is never further ahead | `400 invalid_request` |
| `limits.maxCreateBatch` | `LIMITS_MAX_CREATE_BATCH` | `100` | Tasks in one batch create | `400 invalid_request` |
| `limits.maxResultBatch` | `LIMITS_MAX_RESULT_BATCH` | `100` | Results in one batch of results | `400 invalid_request` |
| `limits.maxClaimBatch` | `LIMITS_MAX_CLAIM_BATCH` | `10` | Tasks one batch claim, or one `Ready` of a worker stream, may ask for | `400 invalid_request` |
| `limits.minScheduleIntervalSeconds` | `LIMITS_MIN_SCHEDULE_INTERVAL_SECONDS` | `1` | How often a schedule may fire: the least number of seconds between any two of its slots, checked when it is stored | `400 invalid_request` |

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

A value of zero, or a missing key, means the default. A value out of range
stops the server at startup with the name of the setting:

- `maxBodyBytes` is from 1 KiB to 256 MiB, and at most 16 MiB in Raft mode,
  because a follower forwards no larger request to the leader.
- `maxDelaySeconds` and `maxLeaseSeconds` are at least 1.
  `defaultLeaseSeconds` may not be larger than `maxLeaseSeconds`.
- The batch limits are from 1 to 10000.
- `minScheduleIntervalSeconds` is at least 1. The default allows every schedule,
  since no rule fires more often than once a second.
- `tenantMaxInFlight` is from 0 to 2147483647.

A follower applies `maxBodyBytes` before it forwards a request, and the leader
applies all of them. Give all nodes of a cluster the same limits.

## On the streams

The same limits hold on the producer and the worker stream, and the refusal
arrives as the `code` of the ack ([errors](errors.md#streams)):

- `maxBodyBytes` bounds the payload of one message: `payload` of a create,
  `result_json` and `error` of a result. The payloads of a batch count
  together, as in the body of an HTTP batch.
- A batch over a limit is refused as a whole, with the code on every ack.
- A `Ready` over a limit is answered with a `ServerError`.
  `workerclient.Client.Run` then returns the error. A worker whose `BatchSize`
  is larger than `maxClaimBatch` needs a higher limit or a smaller batch.
- Both listeners receive messages of up to four times `maxBodyBytes`, and at
  least 1 MiB, so that a message somewhat over the limit is still answered. A
  larger one ends the stream with `RESOURCE_EXHAUSTED`.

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
| `reason` of a cancel | 1024 bytes | `400 invalid_request` |
| A page of a task listing | 500 tasks | `400 invalid_request` |
| What a listing with a `metadata` filter reads | The page ends after 5,000 tasks, however few of them match, and has a `nextCursor` | none |
| What a listing of `completed`, `failed` or `cancelled` tasks looks at | The page ends after 10,000 finished tasks of a shard, however few of them have that status, and has a `nextCursor` | none |
| A requeue of a dead-letter queue | 1000 tasks per call | `400 invalid_request` |
| `waitSeconds` of a claim and of a result | Longer waits end after 30 and 60 seconds | none |
| `delaySeconds` of a nack or a defer | A longer delay is `backoffMaxSeconds`; the answer says which delay was applied | none |
