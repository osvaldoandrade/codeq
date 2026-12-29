# ADR 0006: Recurring schedules

- **Status**: Accepted, and in effect since v0.5.4
- **Date**: 2026-10-08
- **Deciders**: @osvaldoandrade (maintainer); proposed by @fernandomarcius
- **Tracks**: —

## Context

Producers that run periodic work today keep an external cron (a Kubernetes
CronJob, a sidecar, an in-process timer) whose only job is to call
`POST /tasks` on time. Each of them re-solves the same problems, usually
badly. With more than one replica, every replica fires. A crash between
"timer fired" and "task created" loses a run. A failover can double one.
Queues that offer repeatable jobs (BullMQ job schedulers, Sidekiq-cron,
Celery beat) keep the rule next to the queue, so exactly one task is
enqueued per slot.

codeQ already has the two pieces this needs. Writes replicate through Raft
with one leader per group. Since 950ecbe, create-with-idempotency-key is
serialized, so a repeated key returns the first task.

## Decision

A tenant-scoped catalog of recurring schedules. The leader of the first
shard fires each schedule's slots by creating tasks through the scheduler.

**API** (admin group, `RequireAdmin`; the tenant always comes from the token):

| Route | Effect |
|---|---|
| `PUT /v1/codeq/admin/schedules/{name}` | Create (`201`), replace (`200`, bumps `version`), or confirm an identical spec (`200`, no change). |
| `GET /v1/codeq/admin/schedules/{name}` | One schedule. |
| `GET /v1/codeq/admin/schedules` | Every schedule of the tenant, by name. |
| `DELETE /v1/codeq/admin/schedules/{name}` | Delete; also `204` when absent. |

The spec is
`{cron, timezone, command, payload, priority, maxAttempts, webhook, paused}`.

- `cron` is the five-field standard dialect plus descriptors (`@hourly`,
  `@every 30s`). This is the Kubernetes CronJob dialect, parsed by
  `github.com/robfig/cron/v3`.
- `timezone` is an IANA name, UTC by default. An embedded `CRON_TZ=` is
  refused so there is one place for the zone.
- A schedule exposes `nextRunAt`, `lastRunAt` and `lastTaskId`.

**Exactly one task per slot.** For each due slot the runner calls
`SchedulerService.CreateTask` with the idempotency key
`NUL "schedule" NUL <tenant>.<name> NUL <slot RFC3339>` and only then
records the slot with `Advance`, a compare-and-set on
`(version, nextRunAt)`.

- A crash, lost leadership or failed write between the two steps makes the
  slot fire again. The new attempt resolves to the task already created,
  on this node or on the next leader, because the key and the task are in
  the same replicated batch.
- The runner looks for due slots, and the create looks the key up, only
  after the leader gate (`RequireCurrentLeader`): a node that has just won
  the election first applies what the previous leader committed (#814).
- Client keys cannot contain NUL, and binding keys never start with it, so
  a slot key cannot collide with either.
- The key of a slot outlives its task. It stays for 48 hours after the slot,
  and longer while the schedule waits for the slot, because until then the
  slot can come up again: after a failed `Advance`, or under a leader whose
  clock is behind. Once the key is gone the slot is over, and a create for it
  is refused without a key too (#928).

**Where it runs.**

- The catalog lives on shard 0 (`codeq/admin/schedules/<tenant>.<name>`),
  like the topic catalog.
- The runner ticks every second on the node that leads shard 0 (every
  node when Raft is off).
- Scheduled tasks are created on shard 0 as well, through
  `ShardedTaskRepository.OnShard(0)` when there are several shards. The
  runner therefore writes only to the group it leads, whatever the
  leaders of the other shards are.

**Timing semantics.**

- A slot fires once its time has passed on the leader's clock. The
  observed lag is in `codeq_schedule_fire_delay_seconds`, normally under
  one tick.
- After downtime, the earliest missed slot fires once, and the schedule
  resumes from the first slot after now. There is no catch-up burst.
- Updating a spec keeps `nextRunAt` when the timing (cron, timezone,
  paused) is unchanged, and recomputes it from the update time otherwise.
  Resuming a paused schedule never catches up the paused period.

**Rollout and modes.**

- Raft: the routes answer `503` and the runner does not start until every
  peer runs a compatible build and `raft.scheduleCatalogProtocol=v1`
  (`RAFT_SCHEDULE_CATALOG_PROTOCOL`) is set. This is the same gate as
  `raft.topicCatalogProtocol`.
- Cluster mode (static ring without Raft) keeps one catalog per node, so
  it cannot fire exactly once: schedules answer `503` there.

**Observability.** `codeq_schedule_fires_total{outcome}` counts slots as
`enqueued`, `failed` (retried on the next tick) or `superseded` (the spec
changed while firing).

## Consequences

- Periodic producers lose their external cron, and replicas or failovers
  no longer duplicate or skip runs.
- All scheduled tasks start on shard 0. Schedules are low-volume, and
  claims already scan every shard, so this is a placement choice and not
  a throughput limit for normal use.
- The runner scans the catalog every second (`O(schedules)`). That is
  fine for thousands of schedules. A next-run index can come later
  without changing the API.
- One new dependency: `github.com/robfig/cron/v3` v3.0.1. It is MIT, has
  no transitive dependencies, and is the parser behind Kubernetes
  CronJob.
- New config: `raft.scheduleCatalogProtocol`. It is required only in Raft
  mode.

## Alternatives considered

- **Fire from every node, deduplicated by the slot key alone**: correct,
  but N nodes do the work of one and contend on the same stripe every
  second.
- **Store a next-run index and fire from the FSM**: the FSM replays opaque
  batches by design; conditional logic there would be a new replication
  protocol.
- **Write a cron parser in-tree**: more code to review for no gain over a
  stable, widely used parser; DST and descriptor handling are where
  hand-written parsers fail.
- **Catch up every missed slot**: turns an outage into a burst of
  identical work. Queues that support it (BullMQ, Celery beat) default to
  not doing it.
- **Enqueue on the shard of each task ID**: the runner would depend on
  other shards' leaders. In multi-group Raft that can stall firing while
  leadership is split.

## References

- ADR 0003 for binding tokens and the idempotency namespace.
- 950ecbe for serialized idempotent creates.
- Kubernetes CronJob schedule syntax:
  https://kubernetes.io/docs/concepts/workloads/controllers/cron-jobs/#schedule-syntax

## Since then

The code has what this record decides since v0.5.4. Later releases changed these parts,
and [Recurring schedules](../schedules.md) describes what there is now:

- **Who may call.** `RequireAdmin` gave way to the scope `codeq:schedules:manage`, which
  an administrator has too (v0.6.0, [ADR 0018](0018-tenant-isolation-and-scopes.md)).
- **More to ask for** (v0.7.0). `POST /v1/codeq/admin/schedules/{name}/run` runs a
  schedule now. A spec also has `jitterSeconds`, `catchUp` and `overlap`, and a schedule
  shows its last runs. `limits.minScheduleIntervalSeconds` and
  `limits.maxSchedulesPerTenant` bound what a tenant may have. The list comes in pages
  since v0.9.0.
- **Missed slots** (v0.7.0). One run after an outage and no burst is what the default
  `catchUp.policy` does, `one`. With `none` nothing fires, and with `all` up to
  `catchUp.max` slots do.
- **Outcomes.** The history of a schedule also has `skipped_overlap`, `missed`, `manual`
  and, since v0.8.0, `refused`. A slot that finds its queue full is `missed` and is not
  tried again.
- **The switch.** The cluster version turns schedules on since v0.7.0
  ([ADR 0024](0024-upgrade-contract.md)), and v1.0.0 does not start with
  `raft.scheduleCatalogProtocol`. A cluster below that version answers
  `503 feature_unavailable`.
- **The cluster mode** of the static ring went away with v0.6.0.
- The index of next runs has not come. The runner still reads the whole catalog, at each
  full second.
