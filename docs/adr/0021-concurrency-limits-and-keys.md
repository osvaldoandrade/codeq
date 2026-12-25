# ADR 0021: Concurrency limits, concurrency and ordering keys, throttling and quotas

- **Status**: Accepted
- **Date**: 2026-12-25
- **Deciders**: @osvaldoandrade (maintainer)
- **Tracks**: [roadmap to 1.0](../roadmap-1.0.md) items Q4–Q7

Code references are to `main` at `095589c`.

## Context

Nothing bounds how much of a queue runs at once: every worker that asks
gets a task. A consumer that must respect a limit (a tenant's share of a
cluster, the maximum concurrency of one function) claims a task, finds no
room and gives it back. ADR 0016 makes that return free of attempts, but
each blocked delivery still costs a claim, a write and a round trip, and
the limit is only as good as each consumer's own bookkeeping.

There is no ordering beyond first in, first out within one priority on one
shard, and a retry goes to the tail.

The rate limits that exist protect the API, not the queue: token buckets
keyed by the bearer token (`internal/server/middleware/rate_limit.go:43`),
held in the memory of one node, on HTTP create and claim only. The streams
are not limited. Nothing bounds how many tasks a tenant may leave waiting;
the only backstop is the disk guard, which is global.

The leader already knows what a limit needs. The lease table holds one
entry per task in progress with its command and tenant
(`internal/storage/adapter/pebble/lease_table.go:15-20`), every operation
that ends a lease removes the entry, and the table is rebuilt from storage
when leadership changes (`lease_table.go:143-184`). Claims are fed by
per-queue hint queues in memory (`task_repository.go:113-170`).

## Decision

**In-flight caps.** A queue policy sets the most tasks in progress at once
(`maxConsumers`, ADR 0020). A server setting, `limits.tenantMaxInFlight`,
does the same for all queues of a tenant together. The leader keeps
counters per (tenant, command) and per tenant next to the lease table. A
claim that would pass a cap treats the queue as empty and keeps waiting;
the end of a lease wakes it. The counters follow the lease table, so a cap
survives restarts and leader changes without new stored state.

**Concurrency key.** A task may carry `concurrencyKey` (up to 128
characters) and `concurrencyLimit` (up to 10,000). At most
`concurrencyLimit` tasks with the same (tenant, command, key) are in
progress at once. Without a limit on the task, the queue policy's
`maxInFlightPerKey` applies, and without that the limit is 1. The limit of
the task is stored with it, and the policy counts as it is when a claim
looks. A task is measured by its own limit, but none passes an earlier one
of its key and priority.

When a claim reaches a task with a key, it moves the hint to the line of
that key, which is sorted by sequence. A line whose first task has no room
is skipped. When a lease of the key ends, the line gets its turn back, that
of the highest priority first, and a waiting claim is woken. A full key
therefore never blocks tasks of other keys, and nobody polls. The lines are
leader-local state, rebuilt lazily like the hint queues, and they count
toward the hint memory bound of ADR 0015: the lines of a priority share
half of it, and what a line has no memory for it reads from the store when
its turn comes. The index entry of a waiting task names its key and its
limit, so that a rebuild does not read the tasks.

**Ordering key.** A queue policy with `ordered: true` delivers the tasks
of one concurrency key one at a time, in the order they were enqueued. A
task that is retried (nack, defer, expired lease) keeps its sequence. It is
therefore the first of its key again, and later tasks of the key wait until
it completes or is dead-lettered. A delayed retry holds its key for the
delay. An ordered queue has a single priority, because a task with a higher
one would pass the tasks before it.

**Shards.** A key is counted by the leader of one shard, so every task of a
key must live on the same shard. Tasks are routed by a hash of the task ID
(`sharded_task_repository.go:64-68`), and lookups by ID depend on that. A
keyed task therefore gets a server-chosen ID whose hash lands on the shard
of its key, and a keyed create with a client-chosen ID (ADR 0008) is
refused when the store has more than one shard. An idempotency key or a
deduplication key (ADR 0004) counts within the concurrency key of its
create, because the shard that decides the create has to find it. Queue and
tenant caps are exact while one node leads every shard, which is the normal
state; with leadership split across nodes each node enforces the cap over
the shards it leads. The limit and the order of a key are exact in both
cases.

**Dispatch throttle.** A queue policy sets `maxDispatchPerSecond`, with a
burst. The leader holds a token bucket per queue, checked at claim after
the caps; a throttled queue looks empty and the claim waits for the next
token. The bucket is memory only: a new leader starts with a full burst.

**Quotas.** Each is a server setting and answers `429` with its own code:

| Quota | Code |
|---|---|
| `limits.maxQueuedPerQueue`: tasks waiting (ready and delayed) per tenant and command | `queue_full` |
| `limits.maxSchedulesPerTenant`, `limits.maxTopicsPerTenant`, `limits.maxSubscriptionsPerTopic` | `quota_exceeded` |

**API rate limits are per tenant and cover the streams.** The buckets are
keyed by tenant, not by token, and apply to creates on the producer stream
and to `Ready` on the worker stream as they do on HTTP. They stay local to
a node; because writes go through the leader, the leader's bucket is the
one that counts.

**Visibility.** `GET /admin/queues/{command}` adds the tasks in progress,
the caps, whether the throttle holds tasks back, how many tasks wait for
their key (`parked`) and how many delayed ones hold it (`held`). New metrics:
`codeq_queue_inflight`, `codeq_dispatch_parked`,
`codeq_dispatch_throttled_total` and `codeq_quota_refused_total`.

Wire changes: `concurrencyKey` and `concurrencyLimit` on create and on
`Task` in both transports; `maxInFlightPerKey`, `ordered` and
`maxDispatchPerSecond` in the queue policy.

## Consequences

- A consumer states its limit once and stops claiming work it cannot run.
  Sous can express a function's maximum concurrency as a key and limit.
- The claim path gains a counter check, and a map lookup for a task with a
  key. The full cycle without keys may lose at most 3 % by it, which
  `TestProfile_FullCycle` in `internal/bench` measures next to `main`.
  `TestProfile_FullCycleKeyed` is the same cycle with keys.
- Ordering costs availability: one stuck task holds its key. That is the
  contract of an ordered queue, and it is opt-in per queue.
- A keyed task cannot use a client-chosen ID on a sharded store.
- `maxConsumers` gets a meaning (open question 4 of ADR 0020).
- Caps and keys are exact across a leader change: a new leader reads the
  leases from the store before it hands out a task. A throttle is not, because
  a new leader starts with a full burst.

## Alternatives considered

- **Leave limits to consumers, with `defer`**: works, and stays available.
  Every blocked delivery still costs a claim and a write, and two consumers
  of one queue must agree on their bookkeeping.
- **Store the counters**: one more write on every claim and settle, for a
  number the lease table already gives.
- **Partitions with one consumer each, as a log has**: a second delivery
  model next to the queue, for a guarantee a key provides.
- **A fixed limit per key in the policy only**: Sous needs a different
  limit per function inside one queue.
- **Route keyed tasks by key and keep an ID index**: an extra lookup on
  every by-ID route for all tasks, to serve the keyed ones.

## Open questions, settled

Settled on 2026-12-25, when the roadmap was started. They hold unless a later
ADR changes them.

1. Should the limit travel on the task (`concurrencyLimit`), or only in
   the queue policy?

   *Answer*: It travels on the task, and the queue policy's
   `maxInFlightPerKey` is the default for a task that has none.

2. With a key and no limit anywhere, is 1 the right default?

   *Answer*: Yes. A key with no limit anywhere runs one task at a time.

3. On an ordered queue, should a delayed retry hold its key (proposed), or
   let the next task of the key run?

   *Answer*: It holds its key. Letting the next task pass would break the
   order that the queue was configured for.

4. Is refusing client-chosen IDs for keyed tasks on a sharded store
   acceptable?

   *Answer*: Yes. A keyed create with a client-chosen ID is refused on a
   store with more than one shard; it works on a single shard.

5. Per-tenant caps live in server configuration here. Do they need an
   operator route so they can change without a restart?

   *Answer*: Server configuration is enough for 1.0. An operator route can
   be added later.

6. A create can have a concurrency key next to an idempotency key or a
   deduplication key. With more than one shard, which shard decides it?

   *Answer*: The one of the concurrency key, where the task has to live. The
   other key counts within it, and with one shard too, so that the number of
   shards never changes what a create answers. A retry repeats the whole
   request and finds its task. Refusing the combination would leave a keyed
   create without a safe retry.

## References

- ADR 0008 (client-chosen task IDs).
- ADR 0015 (hint memory proportional to queued hints).
- ADR 0016 (`defer`), ADR 0020 (queue policy).
