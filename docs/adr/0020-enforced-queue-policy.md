# ADR 0020: Queue policy is enforced: retry, retention, dead-letter routing, pause and purge

- **Status**: Accepted; the names of topics amended by [0031](0031-a-topic-for-any-queue.md)
- **Date**: 2026-12-25
- **Deciders**: @osvaldoandrade (maintainer)
- **Tracks**: [roadmap to 1.0](../roadmap-1.0.md) items Q1, Q2 and Q9; issue #744

Code references are to `main` at `095589c`.

## Context

`PUT /v1/codeq/admin/topics/{topicName}` stores a policy with seven fields
(`internal/core/queuetopic/topic.go:30-38`). Two of them, `absoluteExpiry`
and `visibilityFloor`, change what happens to tasks, and `retentionSeconds`
does so only on a topic with absolute expiry
(`internal/storage/adapter/pebble/absolute_expiry.go:187`, `:235`). The
other four are validated, versioned, replicated and never read again:

| Field | Read on the task path |
|---|---|
| `maxAttempts` | No. A task without its own value gets the server default |
| `deadLetterTopicRef` | No |
| `priorityTiers` | No. It also accepts 10, while tasks clamp to 0–9 |
| `maxConsumers` | No |

An operator who sets `maxAttempts: 10` on a topic gets 5.

Retention is one constant for every queue, `taskRetention = 24h`
(`task_repository.go:182`), and it is counted from the wrong moment. The
sweep deletes the body and the result of a finished task as soon as any of
its time-index entries falls due (`task_introspection.go:219-231`), and
the first entry is written when the task is created. A task that waits
23 hours and then completes loses its result an hour later. The sweep also
leaves the dead-letter entry of a reaped task behind, so the dead-letter
count keeps including it (#744).

An operator in an incident has no control over a queue: it cannot be
paused, and a backlog of bad tasks cannot be dropped. Finished tasks
cannot be listed; the listing covers `ready`, `delayed`, `inProgress` and
`dlq` (`list_tasks.go:27-50`).

A topic already names a queue: its policy applies to the command of the
same name in the same tenant, and the storage layer already resolves it on
the task path for absolute expiry (`DB.topicPolicy`,
`absolute_expiry.go:144-161`).

## Decision

**A topic is the policy of the queue with its name.** A queue without a
topic keeps the server defaults. The policy is resolved through the
existing reader (`SetTopicPolicyReader`, `absolute_expiry.go:41`), behind an
in-memory cache that a catalog write invalidates, so the claim path pays a
map lookup.

**Every stored field is enforced, or refused at `PUT`.**

| Field | Rule |
|---|---|
| `maxAttempts` | Default for a task created without its own value |
| `retry` (new) | `{policy, baseSeconds, maxSeconds}`: the backoff of this queue, used by lease expiry and by a `nack` that asks for server backoff (ADR 0016) |
| `retentionSeconds` | On every topic: how long a finished task and its result are kept, counted from the moment it finished. Default 24 hours |
| `dlqRetentionSeconds` (new) | The same for dead-lettered tasks. Default 14 days |
| `deadLetterTopicRef` | Optional. When a task is dead-lettered and the referenced topic exists, a new task is enqueued on its queue with the same payload, metadata and trace context and a `deadLetter` block naming the source queue, the task ID, the attempts and the error. The original stays dead-lettered in its own queue, where it can be requeued or deleted |
| `priorityTiers` | The priorities a task of this queue may use, within 0–9. A create with another priority answers `400`. `PUT` refuses 10, and a stored 10 is read as 9 |
| `maxConsumers` | The most tasks of the queue in progress at once (ADR 0021) |

**A `deadLetterTopicRef` takes effect while the referenced topic exists** in
the catalog of the tenant. When it does not, the task is dead-lettered in its
own queue only, and a counter and the log say so. The field used to be
required and ignored, so every topic has one, and many name a queue that
nobody consumes: copies would fill it for good. `PUT` accepts a reference to
a topic that does not exist, because a controller creates topics in any
order, and refuses one that leads back to its own topic by way of the topics
that exist. Whichever topic would close a circle is refused. A copy also
records the queues its payload has been in and is never copied to one of them
again, so a circle that an older release stored does no harm.

**A queue can be paused, resumed and purged.** The routes need
`codeq:queues:manage` (ADR 0018) and are forwarded to the leader.

- `POST /v1/codeq/admin/queues/{command}/pause` and `/resume`. While a
  queue is paused no task of it is claimed: a claim treats it as empty and
  a waiting stream keeps waiting. Creates, schedules and the promotion of
  delayed tasks go on. Tasks in progress keep their leases and can be
  settled. The state is a replicated record per tenant and command, kept
  with the topic catalog but independent of a topic, so a queue without a
  policy can be paused. `GET /admin/queues/{command}` reports `paused`,
  since when and by whom.
- `POST /v1/codeq/admin/queues/{command}/purge?state=ready|delayed|dlq&limit=N`
  answers `{"purged": n, "remaining": true|false}`, the loop contract of
  the bulk dead-letter requeue (ADR 0009). It removes bodies, results and
  queue entries in chunks and releases deduplication keys, reusing the
  delete path
  (`internal/storage/adapter/pebble/dlq_operations.go:385-478`). A task in
  progress is never purged.

**Finished tasks are indexed.** A task that becomes `COMPLETED`, `FAILED`
or `CANCELLED` gets an entry
`q/<command>/<tenant>/done/<finished-at>/<id>` in the batch that finishes
it.

- `GET /v1/codeq/admin/queues/{command}/tasks` accepts `state=completed`,
  `failed` and `cancelled`, newest first, through the existing paging
  (ADR 0005).
- Retention walks this index per queue and removes what is older than the
  queue's retention, together with the body, the result and, for a
  dead-lettered task, its dead-letter entry, so the dead-letter count stays
  true (#744). The time index keeps serving absolute expiry and the
  leftovers of waiting tasks.

**A task keeps its last attempts.** The body carries `attemptLog`, the last
ten attempts, each with the worker, when it was claimed, when it ended,
how (`completed`, `failed`, `nack`, `deferred`, `abandoned`,
`lease_expired`, `cancelled`) and the error. It is written by the commit
that ends each attempt, which already rewrites the body.

## Consequences

- The API stops accepting values it ignores.
- **Existing topics change behavior at the upgrade**, because values that
  were ignored start to apply. The release before logs, at startup, each
  topic whose `maxAttempts`, `priorityTiers` or `maxConsumers` will change
  what its tasks do, and the change is announced (ADR 0017).
- Results live as long as the policy says after the task finished, not as
  long as the task happened to wait.
- The claim path reads the policy cache; the benchmark gate of ADR 0021
  covers it.
- New replicated records (queue state) and a new index need the cluster
  version gate of ADR 0024.
- Each finished task costs one more key until retention removes it.

## Alternatives considered

- **Remove the unenforced fields from the API**: smaller, but a platform
  contract already sends them, and retry, retention and dead-letter
  routing per queue are what an operator expects to configure.
- **Per-queue settings in the server configuration file**: not scoped to a
  tenant, and a change needs a restart of every node.
- **A separate `queue` resource next to `topic`**: two catalog objects for
  one name.
- **Move a dead-lettered task into the referenced queue instead of copying
  it**: the source queue would lose the record, and requeueing it to where
  it came from would need its origin stored on the task.
- **Pause by refusing creates**: producers would have to buffer; a pause
  is meant to stop consumption while work accumulates.

## Open questions, settled

Settled on 2026-12-25, when the roadmap was started. They hold unless a later
ADR changes them.

1. Is the topic's `maxAttempts` only a default, or also a ceiling on the
   value a task may ask for?

   *Answer*: Only a default. A task's own value wins.

2. `deadLetterTopicRef`: copy and keep the original (proposed), or move
   the task?

   *Answer*: Copy, and keep the original dead-lettered in its own queue,
   where it can be requeued.

3. A create with a priority outside `priorityTiers`: refuse (proposed), or
   clamp to the nearest lower tier?

   *Answer*: Refuse with `400`. Clamping would hide a producer's mistake.

4. `maxConsumers` counts tasks in progress here. The platform contract may
   mean distinct workers, which codeQ does not track. Which is intended?

   *Answer*: Tasks in progress at once. codeQ does not track distinct
   workers, and the number of tasks running is what protects the system
   behind the queue.

5. Is 14 days the right default for dead-lettered tasks?

   *Answer*: Yes, 14 days: long enough for someone to come back from a
   holiday to it.

6. Must the topic that a `deadLetterTopicRef` names exist? This ADR first
   said that `PUT` refuses the reference otherwise.

   *Answer*: No. It would break controllers that create topics in any order,
   and existing topics had to name something. The reference takes effect while
   the topic exists.

## References

- ADR 0005 (listing the tasks of a queue state).
- ADR 0009 (dead-letter requeue, delete and the loop contract).
- ADR 0010 (absolute expiry and its use of `retentionSeconds`).
- ADR 0016, ADR 0018, ADR 0021, ADR 0024.
- Issue #744.
