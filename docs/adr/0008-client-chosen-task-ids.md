# ADR 0008: Client-chosen task IDs

- **Status**: Accepted, and in effect since v0.5.4
- **Date**: 2026-10-08
- **Deciders**: @osvaldoandrade (maintainer); proposed by @fernandomarcius
- **Tracks**: —

## Context

Producers often already have a stable identifier for the work they enqueue,
such as an export ID, `<workspace>.<job>` or `<run>-<attempt>`. They need to
read the task back by that identifier later (status, result, progress),
sometimes from another process that never saw the create response.

Today codeQ always generates the task ID, so these producers keep a
`their ID → codeQ ID` map next to the queue. That map can be lost, and it
drifts. Queues commonly let the client name the job instead: BullMQ
`jobId`, Cloud Tasks `name`, Sidekiq `jid`.

## Decision

A create accepts an optional `taskId` on:

- HTTP `POST /tasks`;
- each item of `POST /tasks/batch`;
- the producer stream (`CreateTask.task_id = 13`);
- `producerclient.CreateRequest.TaskID`.

When present, the task is created under that ID, so `GET /tasks/{taskId}`,
`/result`, worker routes and listings all use the client's identifier.

- **Shape.** The ID has 1–200 characters from `[A-Za-z0-9._:@+-]` and
  starts with a letter or digit (`domain.ValidTaskID`). `/` is excluded
  because storage keys end in `/<task id>`, and NUL because it separates
  binding namespaces. An invalid ID is rejected with `400`.
- **Existing ID.**
  - A create naming an existing task returns that task unchanged to a
    caller of the same tenant: a replay, `202` as for any create.
  - A caller of another tenant gets `409 {"error":"task_id_conflict"}`
    and neither the task nor its data. This follows the cross-tenant rule
    of `ErrIdempotencyConflict`.
  - Once a terminal task's body is reaped by retention, the ID can be used
    again.
- **Exclusive with `idempotencyKey` and with `deduplicationKey`** (`400`).
  A named task is already idempotent by its ID, and a deduplication key
  decides a different task. Two keys deciding one create would contradict
  each other.

Implementation:

- `TaskRepository.EnqueueNamed` holds the ID's stripe (one of those that
  950ecbe added for the idempotency keys, by the task key) from the
  existence check to the commit, so two creates of one ID never both
  write.
- On Raft the existence check comes after the leader gate
  (`RequireCurrentLeader`). A node that has just won the election first
  applies what the previous leader committed, so a create repeated across a
  failover finds the task (#814).
- Generated IDs keep the previous path: no lookup and no lock.
- Routing follows the ID:
  - intra-process shards use `shardOf(taskID)`;
  - the cluster router sends the create to `ring.Owner(taskID)` with
    `EnqueueRequest.named = 11`, so the owner, not the router, performs
    the existence check. The conflict sentinel crosses the RPC like the
    idempotency one.

## Consequences

- Producers address tasks by their own identifiers without a side map, and
  a retried create with the same ID is safe.
- An ID is unique across tenants for as long as its task is retained. A
  tenant can learn that another tenant uses an ID (a `409`), never its
  content. This is the same exposure the idempotency key already has.
- Creates that name an ID pay one Pebble read and take a stripe. Creates
  without one are unchanged.

## Alternatives considered

- **Scope IDs per tenant (store `<tenant>:<id>`)**: removes the
  cross-tenant `409`, but every read route would have to rebuild the
  scoped key, and the public ID would no longer be what the client chose.
- **Answer an existing ID with `409` even for the same tenant (Cloud Tasks
  `ALREADY_EXISTS`)**: forces clients to special-case retries of their
  own create. Replay matches the idempotency key's contract.
- **A separate lookup index from client ID to generated ID**: two keys to
  keep consistent instead of one.

## References

- ADR 0003 for binding namespaces.
- `repository.ReplayIdempotent` for the cross-tenant rule.

## Since then

The code has what this record decides since v0.5.4. Later releases changed these parts:

- **The look after the leader gate.** The server asks whether the ID exists only once it
  knows that it leads, since v0.5.16. The releases before it looked first.
- **In a topic with an absolute deadline** ([ADR 0010](0010-absolute-task-expiry.md),
  v0.5.6) a repeated create with another command or payload gets `409 task_id_conflict`,
  one for a task past its deadline `410 task_expired`, and the ID of a task that was
  retired at its deadline is refused for 48 hours.
- **How long an ID is taken.** A finished task is kept for 24 hours, and a failed one for
  14 days, unless the topic says otherwise (v0.7.0,
  [ADR 0020](0020-enforced-queue-policy.md)).
- **With a `concurrencyKey`** a server with several shards refuses a `taskId` (v0.7.0).
- **In a cluster** the answer to a repeated create waits until a majority has confirmed
  the leader (v0.8.0, [ADR 0028](0028-one-change-of-a-task-at-a-time.md)). A batch holds
  the locks of all its items until its last commit.
- **The Go client** gives a `TaskID` to every create that names no key (v0.9.0), so a
  create that it sends again makes no second task.
- **The cluster router**, with `ring.Owner` and the field `named` of its request, went
  away with v0.6.0. On the stream the field is in the package `codeq.producer.v1` since
  v0.9.0.
