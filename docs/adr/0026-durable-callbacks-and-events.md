# ADR 0026: Durable callbacks and task lifecycle events

- **Status**: Accepted
- **Date**: 2026-12-25
- **Deciders**: @osvaldoandrade (maintainer)
- **Tracks**: [roadmap to 1.0](../roadmap-1.0.md) item M3
- **Amends**: ADR 0012, for a task with a `webhook`: its callback stays until it
  has arrived or is given up (question 9 at the end)

Code references are to `main` at `095589c`.

## Context

A task may name a `webhook`. When the task finishes, codeQ posts the result
to it, signed with HMAC-SHA256 over a timestamp and the body when
`webhookHmacSecret` is set, with up to 5 attempts and a backoff from 2 to
60 seconds (`pkg/config/config.go:641-648`).

The delivery exists only in memory. `Send` starts a goroutine that owns the
retries (`internal/services/result_callback_service.go:85`). A restart, a
crash or a change of leader ends every pending delivery, and nothing
remembers that it was owed. When the last attempt fails, the only trace is
a counter and one log line (`result_callback_service.go:147-148`): an
operator cannot list the callbacks that failed or send one again.

One way of failing sends nothing at all. When a claim finds a task whose
lease expired and that has no attempts left, it dead-letters the task
through the repository (`internal/storage/adapter/pebble/task_delayed.go:253`),
below the service that sends callbacks. The same task dead-lettered by the
reaper or by a nack does produce one.

The body of a callback describes a result. It has no event type, so a
receiver cannot tell a task that failed from one that was dead-lettered
after retries, and the statuses added by ADR 0019 and absolute expiry have
no representation.

A producer that cannot keep a connection open depends on this callback to
learn how its task ended. Today that guarantee is "probably".

## Decision

**A callback is stored before it is sent.** The batch that finishes a task
with a `webhook` also writes an outbox entry, keyed by when it is due,
holding the event and its attempt count. The entry is replicated like the
task.

**The leader delivers.** A dispatcher on the leader scans the entries that
are due.

- On a `2xx` answer it deletes the entry.
- On any other outcome it rewrites the entry with the next due time:
  exponential backoff with jitter, from the existing `resultWebhook*`
  settings, for up to `resultWebhookMaxAttempts` attempts within
  `resultWebhookWindowSeconds` (default 24 hours).
- After that the entry moves to a failed set, where it stays until the
  task's retention removes it.

**Failed deliveries can be seen and repeated.**
`GET /v1/codeq/admin/callbacks?state=failed` lists them, and
`POST /v1/codeq/admin/callbacks/{id}/redeliver` puts one back in the
outbox. Both need `codeq:dlq:manage` (ADR 0018).

**Delivery is at least once.** A leader that changes between a successful
post and the delete sends the event again. Every delivery carries
`X-CodeQ-Event-Id`, stable for the event, and `X-CodeQ-Delivery-Attempt`,
so a receiver can ignore a repeat.

**The body is an event.**

```json
{"id": "evt-…", "type": "task.completed", "occurredAt": "…",
 "tenantId": "…",
 "task": {"id": "…", "command": "…", "status": "COMPLETED",
          "attempts": 1, "deferrals": 0, "metadata": {}},
 "result": {}, "error": ""}
```

| Type | Sent when |
|---|---|
| `task.completed` | A result is submitted with `COMPLETED` |
| `task.failed` | A result is submitted with `FAILED`, or a nack is marked not retryable (ADR 0016) |
| `task.dead_lettered` | Attempts run out, by nack or by an expired lease |
| `task.cancelled` | The task ends `CANCELLED` (ADR 0019) |
| `task.expired` | An absolute deadline passes (ADR 0010) |

For one release the fields of today's body (`taskId`, `eventType`,
`status`, `result`, `error`, `artifacts`, `completedAt`) are also present
at the top level. The release after that sends the event only.

**One function finishes a task.** Every path that ends a task writes the
outbox entry through the same repository function, in the finishing batch:
result submission (single and batch), nack, the reaper, the repair a claim
performs, cancellation and expiry. A path cannot end a task and forget the
event, which is how the gap above arose.

**Destinations follow an outbound policy.** The server settings
`webhooks.allowedSchemes`, `webhooks.allowedHosts` and
`webhooks.denyPrivateNetworks` decide where codeQ may post. The policy is
checked when a task or schedule is created and again against the resolved
address at delivery.

**Signing is unchanged**: `X-CodeQ-Timestamp` and `X-CodeQ-Signature`,
HMAC-SHA256 over `timestamp.body`.

## Consequences

- A callback survives restarts, crashes and leader changes.
- Receivers must tolerate a repeat. The event ID makes that a lookup.
- A task with a `webhook` costs one more write when it finishes and one
  when the delivery succeeds. A task without one costs nothing.
- Operators can answer "was the producer told?" and repeat a delivery
  after fixing a receiver.
- **The body changes shape.** Receivers have one release with both forms
  to move to the event; it is announced one release ahead (ADR 0017).
- The outbox is a new replicated record and needs the cluster version
  gate of ADR 0024.
- Deliveries now come from the leader only, so the outbound address of
  callbacks follows leadership.

## Alternatives considered

- **Keep in-memory retries and lengthen them**: longer retries make the
  loss on restart larger, not smaller.
- **Deliver through an internal queue of tasks**: callbacks would compete
  with user tasks for claims and would need a worker inside the server.
  An outbox scanned by the leader is smaller.
- **Server-sent events on `GET /tasks/{id}/events` instead of callbacks**:
  useful for a producer that can hold a connection, and no help to one
  that cannot. It can follow after 1.0; the long-poll on the result
  remains.
- **Exactly-once delivery**: it needs the receiver's cooperation in any
  case. An event ID gives the receiver what it needs with at-least-once.

## Open questions, settled

Settled on 2026-12-25, when the roadmap was started. They hold unless a later
ADR changes them.

1. There is one signing secret per installation. Should a tenant be able
   to set its own?

   *Answer*: One secret per installation in 1.0.

2. Should a queue policy be able to name a callback for every task of the
   queue, so that producers need not set `webhook` on each task?

   *Answer*: Not in 1.0. The producer names the callback on the task.

3. Is 24 hours the right delivery window?

   *Answer*: Yes, 24 hours, configurable.

4. Should the compatibility fields last one release (proposed) or until
   1.0?

   *Answer*: One release.

## Settled while it was built

Settled on 2026-12-25, with the implementation (#793).

1. Does the outbox entry hold the event, or does it point at the task?

   *Answer*: It holds the event, as the bytes that every attempt sends. The
   task can be deleted, purged, requeued or cleaned up while its callback is
   pending, and one with an absolute deadline leaves nothing behind when it
   is completed (ADR 0012). With the bytes in the entry none of this loses
   the callback or changes it. Only an absolute deadline does (question 9).
   The price is one more copy of the result while the callback is owed. A
   callback that was given up belongs to its task and goes with it; when the
   task is gone by then, the log and the metrics are what is left.

2. What is the ID of an event made of?

   *Answer*: Of the ID of the task and a hash over when the task was
   created, when the delivery began that ended it, and its `attempts` and
   `deferrals`. A commit that is repeated because its outcome was unknown
   makes the same ID, so one end never looks like two events. A dead letter
   that is requeued ends in another delivery, and its next event has another
   ID.

3. Which clock says that a callback is due, and what does a leader do that
   has lost its leadership and does not know yet?

   *Answer*: The clock of the leader. A due time is absolute, so clocks that
   differ move the attempts after a change of leader and lose none. A node
   looks whether it leads before every attempt, and only the leader can
   store an outcome. So the deliveries in progress at the change are the
   ones that can be repeated, and those the old leader begins before its
   lease ends (`raft.leaderLeaseMS`, half a second by default). A node that is
   told to stop begins none, and waits for the answers while it still leads,
   for three seconds at most. So a planned stop repeats only the callbacks
   whose receivers take longer.

4. How does one receiver that is down not hold back the others?

   *Answer*: By limits on the deliveries in progress: 256 on a node, 64 to
   one host and port, and half of the 256 for all the receivers together
   that do not answer. A receiver starts with 8, gets twice as many with an
   answer and half as many without one. Entries are keyed by tenant and
   receiver before they are keyed by when they are due, so the leader finds
   the next one of any receiver without reading past those of another, and
   it reads an entry only when it can send it. A backlog of any length stays
   on the disk.

5. What happens when the receiver answers with a redirect?

   *Answer*: `307` and `308` are followed, and the outbound policy is
   applied to each step. After any other redirect the request would be a
   `GET` without the event, whose answer says nothing about it, so the
   attempt counts as failed.

6. Which fields go when the compatibility fields go?

   *Answer*: `taskId`, `eventType`, `status` and `completedAt`. `result` and
   `error` are part of the event, and so is `artifacts`: the event may be
   the only place where the artifacts of a task with an absolute deadline
   are left.

7. What happens to callbacks at an upgrade, on the way back, and after a
   restore?

   *Answer*: Below its cluster version nothing is written to the outbox, and
   the callbacks are sent from memory as before: a node that restarts for
   the upgrade loses the ones in its memory, and a node that goes back finds
   nothing it does not know. After the raise the rules of ADR 0024 hold. A
   backup has the entries that were pending, and a cluster restored from it
   sends them again, with the same IDs.

8. How many attempts does a callback get within its window?

   *Answer* (2026-12-28): As many as fit. The defaults of before, five
   attempts with a minute between two of them at most, would give a stored
   callback up after half a minute, and a receiver that is deployed anew
   takes longer than that. So `resultWebhookMaxAttempts` has no limit by
   default (`0`), and the window ends the attempts. The default of
   `resultWebhookMaxBackoffSeconds` is 1800 instead of 60, which makes about
   70 attempts of a day and not thousands. Who has set one of them keeps
   what is set. Below the cluster version a callback lives in memory, where
   a longer life only loses more of them at a restart, so those keep their
   five attempts.

9. What does a stored callback keep of a task whose absolute deadline has
   passed?

   *Answer* (2026-12-28): Nothing that was in the task. ADR 0010 has a task
   gone at its deadline, and a callback that waits for its receiver must not
   be where its result stays. The entry of such a task holds the event
   without `result`, `error`, `artifacts` and `metadata`. The whole event is
   a record of its own, keyed by the deadline, which attempts read until
   then and which the sweep of the expired tasks removes. An attempt after
   the deadline sends the other one, and `contentExpired` in it says why the
   rest is missing. Giving the callback up at the deadline would keep as
   little, but the producer would not hear how its task has ended. So what
   is left for as long as the window lasts is which task it was, how and
   when it has ended, and where to send that.

## References

- ADR 0010 (absolute expiry), ADR 0012 (acknowledged absolute tasks), ADR
  0016 (failures), ADR 0019 (cancellation).
- ADR 0018 (`codeq:dlq:manage`), ADR 0024 (cluster version).
