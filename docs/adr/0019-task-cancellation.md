# ADR 0019: Task cancellation

- **Status**: Accepted
- **Date**: 2026-12-25
- **Deciders**: @osvaldoandrade (maintainer)
- **Tracks**: [roadmap to 1.0](../roadmap-1.0.md) item Q3

Code references are to `main` at `095589c`.

## Context

A producer cannot stop a task it no longer wants. A user aborts an export,
a newer deploy supersedes a build, a schedule was misconfigured: the tasks
run anyway.

The only removal is the admin `DELETE /v1/codeq/admin/tasks/{id}` (ADR
0009). It needs an administrator, it answers `409 task_in_progress` while a
worker holds the task, and it erases the task: a later read answers `404`,
no callback is sent, and nothing records that the task was withdrawn.

A task has four statuses, `PENDING`, `IN_PROGRESS`, `COMPLETED` and
`FAILED` (`pkg/domain/task.go:25-30`). A status is part of every client's
contract, so adding one after 1.0 would be an incompatible change.

## Decision

**A fifth status, `CANCELLED`, is terminal.**

**`POST /v1/codeq/tasks/{id}/cancel`** takes `{"reason": "..."}` and
answers `200` with the task. It is allowed to a producer whose command
grant covers the task's command (the grant that would let it create the
task), to a token with `codeq:tasks:cancel`, and to an administrator of
the tenant. A binding-scoped token cancels only tasks of its own topic. A
task of another tenant answers `404`.

**A waiting task is cancelled at once.** For a task that is ready or
delayed, one replicated batch removes its queue entry, releases its
deduplication key as a delete does, and rewrites the body with `status:
CANCELLED` and the reason in `error`. A result record with status
`CANCELLED` is stored, so `GET /tasks/{id}/result` and its long-poll
answer, and the result callback is sent. The task then follows the
retention of any finished task.

**A task in progress is cancelled cooperatively.** The task stays
`IN_PROGRESS` and leased, and gains `cancelRequestedAt` and the reason. The
worker learns of it three ways:

- the response to a heartbeat or a progress report carries
  `"cancelRequested": true`;
- on the worker stream the server pushes a `TaskCancel` event, and
  `HeartbeatAck` carries the same flag;
- the Go worker client cancels the context of the handler.

How the task then ends:

| The worker does | Final status |
|---|---|
| Submits a result with status `CANCELLED` (newly accepted) | `CANCELLED` |
| Submits `COMPLETED` or `FAILED` | As submitted: the result is what happened |
| Nacks, defers or abandons | `CANCELLED`; nothing is requeued |
| Lets the lease expire | `CANCELLED`; nothing is requeued |

**Repeating and conflicting calls.** Cancelling a task that is already
`CANCELLED`, or already has a cancel request, answers `200` with the task.
Cancelling a `COMPLETED` or `FAILED` task answers `409
task_already_finished`; a dead-lettered task is removed with `DELETE`.

**Related operations.** A cancelled task is not requeued by the
dead-letter routes. Creating a client-chosen ID (ADR 0008) that names a
cancelled task returns that task, as for any other status. Cancelling many
waiting tasks at once is the purge of ADR 0020.

Wire changes: the status value; `cancelRequestedAt` on `Task`;
`cancelRequested` on the heartbeat and progress responses; `TaskCancel`
and the flag on `HeartbeatAck` in the worker stream; `CANCELLED` accepted
by result submission; the event `task.cancelled` (ADR 0026).

## Consequences

- Every reader learns one more status: the SDKs, the CLI, the console and
  callback receivers. That is why it lands before the freeze.
- A worker that ignores the request simply finishes. Cancellation of
  running work is best effort by design; the lease bounds how long an
  unresponsive worker can keep a cancelled task alive.
- The record of a cancelled task survives, with who asked and why, until
  retention removes it.
- The worker scope `codeq:result` now also lets a worker end a task as
  `CANCELLED`, but only after a cancel request.
- `DELETE` keeps its meaning: remove the record.

## Alternatives considered

- **Revoke the lease at once**: the state is simpler, but the worker keeps
  running without knowing, and the result it submits is refused and lost.
- **Reuse `FAILED` with the error `CANCELLED`**: it would count as a
  failure in metrics and enter the dead-letter queue (ADR 0016).
- **Extend `DELETE` to tasks in progress**: the producer could not tell a
  cancelled task from one that never existed, and the worker would learn of
  it only when its result is refused.
- **A tombstone outside the task**: ADR 0009 rejected a soft delete because
  every reader would learn a new status. Here the new status is the
  purpose: producers need to see that the task was cancelled.

## Open questions, settled

Settled on 2026-12-25, when the roadmap was started. They hold unless a later
ADR changes them.

1. Should every producer token of the tenant be able to cancel, or only
   one whose grant covers the command?

   *Answer*: Only a producer whose grant covers the command, besides
   `codeq:tasks:cancel` and an administrator of the tenant. Whoever may
   create the task may cancel it.

2. On a topic with absolute expiry, does a cancel retire the row as an
   acknowledgement does (ADR 0012), or keep it until its deadline?

   *Answer*: It retires the row as an acknowledgement does (ADR 0012). The
   task will not run, so nothing is gained by keeping it until its deadline.

3. Should a cancel request shorten the lease, so that an unresponsive
   worker is given up on sooner?

   *Answer*: No. The lease keeps its length, so a worker that is finishing
   is not cut short.

## References

- ADR 0008 (client-chosen task IDs).
- ADR 0009 (admin delete).
- ADR 0012 (acknowledged absolute tasks).
- ADR 0016 (deliveries, defer and failures).
- ADR 0026 (lifecycle events).
