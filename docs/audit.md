# Audit trail

codeQ records what administrators do: who changed a topic or its subscriptions, who
changed or ran a schedule, who paused or purged a queue, who requeued, cancelled or
deleted tasks, who had a callback sent again, who added or removed a node of the
cluster, when, and what came of it. The records are replicated like the tasks, so they
survive a restart and a change of leader.

## Reading it

`GET /v1/codeq/admin/audit` lists the records of the tenant of the token, the
newest first. It is open to an administrator and to a token with
`codeq:queues:read` ([scopes](security/scopes.md)).

```bash
curl 'http://localhost:8080/v1/codeq/admin/audit?action=topic.upsert&since=2026-08-01T00:00:00Z' \
  -H 'Authorization: Bearer <admin-token>'
```

```json
{
  "records": [
    {
      "id": "0b9a5f0e-6f0d-4c39-9d0e-0f6d1c1f7a55",
      "at": "2026-08-14T09:12:45.120394Z",
      "tenantId": "acme",
      "actor": "jane@acme.example",
      "action": "topic.upsert",
      "target": "billing",
      "requestId": "4a7c2f51-7a53-4c84-a1f5-6d0d8f1f9b3e",
      "outcome": "succeeded",
      "versionBefore": 3,
      "versionAfter": 4
    }
  ],
  "nextCursor": "GKTx…"
}
```

| Parameter | What it selects |
|---|---|
| `since`, `until` | Records from `since` on and before `until`, in RFC 3339. Write a `+` as `%2B` |
| `action` | One of the [actions](#actions) |
| `actor` | One actor, written exactly as in its records |
| `target` | One target. Upper and lower case are the same |
| `limit` | The size of the page: 100 unless you say otherwise, 500 at most |
| `cursor` | The page after the one that had this `nextCursor` |
| `allTenants=true` | The records of every tenant. Needs `codeq:operator` |

A parameter that is not in this table is refused with `400 invalid_request`, so a
misspelled filter does not answer with everybody's records.

Only a page without a `nextCursor` is the last one. No index knows the action, the
actor or the target, so a request with one of these filters reads at most 5,000
records: its page can be short, or empty, and still have a `nextCursor`.
[`codeq audit list`](cli.md#codeq-audit-list) has a flag for each of these parameters,
and goes through the pages by itself.

A node answers with the records it has. A follower can be a moment behind the
leader, as in every other read.

## The fields of a record

| Field | Meaning |
|---|---|
| `id` | The ID of the record |
| `at` | When the action was done or refused, by the clock of the leader |
| `tenantId`, `actor` | The tenant of the token and its subject, the claim `sub` |
| `action`, `target` | What was done, and to what |
| `requestId` | The `X-Request-Id` of the request. The log lines of the request have it too. Empty for a message on a gRPC stream |
| `outcome` | `succeeded`, `refused`, `partial` or `unknown`, [see below](#what-leaves-a-record) |
| `code` | The [error code](errors.md) that the client got. A success has none |
| `versionBefore`, `versionAfter` | The versions of a topic, a subscription or a schedule. One that did not exist before, or is gone after, has none |
| `detail` | A few facts that belong to the action |

A record never holds a payload, a result, a token, a webhook or the message of a
refusal. A text that comes from a client is cut when it is long: `actor` and
`target` after 256 characters, and a text in `detail` after 500. One that was cut
ends in `…`.

The `reason` of a pause, a resume or a cancel is in the record as the client
wrote it. Everybody who may read the trail reads it, so do not put a secret
there.

## Actions

| Action | Request | `target` | `detail` |
|---|---|---|---|
| `topic.upsert` | `PUT /v1/codeq/admin/topics/{topicName}` | The topic | |
| `topic.delete` | `DELETE /v1/codeq/admin/topics/{topicName}` | The topic | |
| `subscription.upsert` | `PUT /v1/codeq/admin/topics/{topicName}/subscriptions/{name}` | The command of its queue, `<topic>:<name>` | |
| `subscription.delete` | `DELETE /v1/codeq/admin/topics/{topicName}/subscriptions/{name}` | The command of its queue, `<topic>:<name>` | `purged`, the number of tasks that were deleted with it: 0 without `purge=true` |
| `schedule.upsert` | `PUT /v1/codeq/admin/schedules/{name}` | The schedule | `command`, and `paused` as it is after the action |
| `schedule.delete` | `DELETE /v1/codeq/admin/schedules/{name}` | The schedule | |
| `schedule.run` | `POST /v1/codeq/admin/schedules/{name}/run` | The schedule | `command`, and `taskId`, the task that the run created |
| `queue.pause` | `POST /v1/codeq/admin/queues/{command}/pause` | The command | The `reason`, when the client gave one |
| `queue.resume` | `POST /v1/codeq/admin/queues/{command}/resume` | The command | The `reason`, when the client gave one |
| `queue.purge` | `POST /v1/codeq/admin/queues/{command}/purge` | The command | The `state`, `purged`, the number of tasks, and whether there are any `remaining` |
| `task.requeue` | `POST /v1/codeq/admin/tasks/{id}/requeue` | The task | `command` |
| `task.delete` | `DELETE /v1/codeq/admin/tasks/{id}` | The task | `command`, and the `status` that the task had |
| `task.cancel` | `POST /v1/codeq/tasks/{id}/cancel`, or a `CancelTask` on a producer stream | The task | `command`, the `status` that the task had, and the `reason`, when the client gave one |
| `task.cleanup` | `POST /v1/codeq/admin/tasks/cleanup` | Empty: it is for the whole tenant | `before`, the cutoff, and `deleted`, the number of tasks |
| `dlq.requeue` | `POST /v1/codeq/admin/queues/{command}/dlq/requeue` | The command | `requeued`, the number of tasks, and whether there are any `remaining` |
| `callback.redeliver` | `POST /v1/codeq/admin/callbacks/{id}/redeliver` | The ID of the event | `taskId`, the task that the callback tells of |
| `cluster.member_add` | `POST /v1/codeq/admin/cluster/members` | The node | Its `raftAddr`, and `groups`, the number of shard groups in which the request changed something |
| `cluster.member_remove` | `DELETE /v1/codeq/admin/cluster/members/{id}` | The node | `force`, `groups` as above, and `planned` when the node that was asked goes on without the member [at its next start](cluster-operations.md#when-the-quorum-is-lost-for-good) |
| `cluster.transfer` | `POST /v1/codeq/admin/cluster/transfer` | The node that leads now | `groups` as above |
| `cluster.backup` | `POST /v1/codeq/admin/cluster/backup` | Empty: it is for every tenant | `bytes` and `shards`, how much of the [backup](recovery.md) was sent |

Producers cancel their own tasks in the same two ways, and that leaves no record.
Only a cancel by an administrator, or by a token with `codeq:tasks:cancel`, is an
action here. A `status` of `IN_PROGRESS` means that a worker had the task: it was
told, and [decides how the task ends](../README.md#cancel-a-task).

The four actions on the [cluster](cluster-operations.md) are about no tenant, and a
[backup](recovery.md) holds the data of every tenant. Their records are in the trail
of the tenant whose token asked for them. `allTenants=true` finds them in any case.

Later releases add actions. A name keeps its spelling and its meaning.

## What leaves a record

| Outcome | When |
|---|---|
| `succeeded` | The action changed something |
| `refused` | A rule of codeQ refused the action, for example because a worker holds the task. `code` says which one |
| `partial` | A purge, a cleanup, a requeue of a dead-letter queue, the deletion of a subscription with its tasks or a change of the cluster works in steps, and one of them failed. `detail` counts what the steps before it did. A request that goes on from there has a record of its own. Or a backup ended before all of it was sent, and `detail` says how much was |
| `unknown` | The client got `outcome_unknown`. `detail` counts what is known to be done. Or a backup is being sent, or its node was lost before the end |

These leave none:

- An action that changed nothing: a `PUT` of what is there already, a `DELETE`
  of a topic, a subscription or a schedule that does not exist, a pause of a queue
  that is paused already, a second cancel of a task, a redelivery of a callback that
  the server is still sending, a bulk action that found no task. A controller that
  repeats its writes does not fill the trail.
- A request that never reached the action, because its token was not valid or
  lacked the scope, codeQ could not accept it as it was (`invalid_request`), or
  no leader could take it.
- What codeQ does by itself, such as firing a schedule at its time, and what
  producers and workers do.

An action that a follower sends to the leader has one record, with the caller
and the request ID that the follower saw.

## How far you can rely on it

A change of a topic, a subscription, a schedule or a single task, a pause, a resume
and the redelivery of a callback are one replicated write together with their record:
either both are there or neither is.
If a client got `outcome_unknown` for such a request, the trail tells whether it
took effect.

The record of a bulk action, of a deletion that purged tasks, of a run of a schedule,
of a change of the cluster and of a refusal is written right after the action, before
the request ends. If that write fails, the action stays as it is and the client is not
told. The server then logs the whole record as an error and counts it in
`codeq_audit_write_failures_total`. The alert
[`CodeqAuditRecordLost`](observability.md#codeqauditrecordlost) watches that counter.

That is always so for `planned`: the cluster has lost its quorum then, and nobody can
write to it. Such a record is only in the log of the node that you asked.

Nobody can take back a backup that has left the cluster, so its record comes
first: it is written before the first byte is sent, and nothing is sent when that
fails. At its end the same record gets the outcome. `at` is when the backup began,
and a backup does not hold the record of itself.

Every record is also one line in the log of the node that ran the action, at the
level `info` and with `"event":"codeq_audit"`.

## How long a record is kept

| Setting | Environment | Default |
|---|---|---|
| `audit.retentionSeconds` | `AUDIT_RETENTION_SECONDS` | `7776000`, 90 days |

A record that is older is removed. A node looks for such records every 30 seconds
and removes them in small steps, so one can stay a little longer. The leader of a
shard goes by its own setting: set the same value on every node, and set it in the
file only once all of them run v0.8.0 or later, because an older release refuses a
file with a key it does not know.

No setting keeps the records for good. If you have to, collect the log lines with
`"event":"codeq_audit"`, which have every field of a record, or read the listing
regularly with `since`.

## Upgrading

A cluster writes records from
[cluster version](upgrading.md#the-cluster-version) 3 on, when no node runs a
release before v0.8.0 any more. Until then administrative actions work as they
did, they are in the log only, and the listing is empty.
