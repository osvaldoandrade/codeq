# Recurring schedules

A schedule is a cron rule, a timezone and the template of a task. codeQ creates
exactly one task for each slot of the rule that fires, also when a node restarts
or the leader of a Raft cluster changes.
[ADR 0006](adr/0006-recurring-schedules.md) explains how.

The server remembers for 48 hours that a slot has had its task, and longer while the
schedule still waits for that slot. After that the slot is over, and no task is
created for it any more. So the clocks of the nodes have to agree within 48 hours: a
schedule that is stored or resumed on a node whose clock is further behind goes on
from there and repeats slots.

The routes need the scope `codeq:schedules:manage`, which an administrator has
too ([scopes](security/scopes.md)). The tenant comes from the token.

| Route | Effect |
|---|---|
| `PUT /v1/codeq/admin/schedules/{name}` | Create (`201`), replace or confirm (`200`) a schedule |
| `GET /v1/codeq/admin/schedules/{name}` | One schedule, with its history |
| `GET /v1/codeq/admin/schedules` | Every schedule of the tenant, or [a page of them](#list-the-schedules) |
| `POST /v1/codeq/admin/schedules/{name}/run` | Create one task now (`202` with the task) |
| `DELETE /v1/codeq/admin/schedules/{name}` | Delete; also `204` when there is none |

A name has 1 to 200 lowercase letters, digits and dashes, and starts and ends
with a letter or a digit.

`codeq schedule` has [a command](cli.md#codeq-schedule-apply) for each of the routes, and
`codeq apply` takes [a file](cli.md#topics-and-schedules-in-a-file) with many schedules.

## Fields

```json
{
  "cron": "0 * * * 1-5",
  "timezone": "America/Sao_Paulo",
  "command": "SYNC",
  "payload": {"full": true},
  "jitterSeconds": 60,
  "catchUp": {"policy": "all", "max": 24},
  "overlap": "skip"
}
```

| Field | Default | Meaning |
|---|---|---|
| `cron` | required | Five fields (minute, hour, day of month, month, day of week) or a descriptor such as `@hourly` or `@every 30s`. Sunday is `0` or `7`, also in lists and ranges: `0,7`, `5-7`. |
| `timezone` | UTC | An IANA name. The rule follows its daylight saving time. |
| `command` | required | The command of the tasks, a [name](limits.md#command-names) like that of any task |
| `payload` | `null` | The payload of the tasks, any JSON value |
| `priority`, `maxAttempts`, `webhook` | as for a task | Set on every task |
| `paused` | `false` | Keeps the schedule without firing. It resumes with the next slot and never catches up the time it was paused. |
| `jitterSeconds` | `0` | [Delays each task](#jitter) by a random time, up to 3600 |
| `catchUp` | `{"policy": "one"}` | [What happens to missed slots](#missed-slots) |
| `overlap` | `allow` | [Whether a slot fires](#overlap) while the task before it is unfinished |

The answer has the schedule as it is stored, with `nextRunAt`, `lastRunAt` (the
last slot that fired), `lastTaskId` (its task) and `recentRuns`. A `PUT` that
changes neither `cron`, `timezone` nor `paused` keeps `nextRunAt`. A paused
schedule has none.

The [topic](../README.md#queue-topic-administration) of the command can say which
priorities its tasks may have, and a `PUT` with another `priority` answers `422`.
A schedule that is stored already goes on with its own when the topic changes. A
topic with [`absoluteExpiry`](absolute-expiry.md) wants an `expiresAt` in each of
its tasks. A schedule has none for them, so a `PUT` for such a topic answers `422`
too. A `PUT` that changes nothing except `paused` to `true` always works: a stored
schedule can be paused whatever its topic, the [limits](limits.md) or the outbound
policy say by now, and is checked when you resume it.

The tasks of a schedule have no
[`concurrencyKey`](dispatch-limits.md#tasks-that-share-a-key). To run them one at a
time, set [`overlap`](#overlap) to `skip`, or `maxConsumers` of the topic to 1.

## Missed slots

A slot fires in time when the leader gets to it within a minute and before the
next slot comes. That covers a change of leader and a quick restart. Otherwise
the slot is missed: nobody led, or no task could be created, for example because
the [data volume was full](storage-safety.md).

`catchUp.policy` says what happens to missed slots once a leader gets to them:

| Policy | Missed slots |
|---|---|
| `one` | The first one fires. The rest are given up, and the schedule goes on with the first slot after now. |
| `none` | None fires. |
| `all` | Every one fires, the oldest first, up to `max` (default 10, at most 100). The later ones are given up. |

A schedule fires every ten minutes, and nobody leads from 09:55 to 10:35. The
slots of 10:00, 10:10, 10:20 and 10:30 are missed. At 10:35 `one` creates a task
for 10:00, `none` creates nothing and `all` creates four tasks. All of them go on
with 10:40.

A slot whose queue is full ([quotas](limits.md#quotas)) is missed too, whatever
the policy. It creates no task, also not when the queue has room again, and the
server logs a warning with the event `codeq_schedule_slot_missed`.

A slot whose task the server refuses is given up in the same way. This happens to
a stored schedule when the topic of its command gets `absoluteExpiry`. The
[history](#history) has the slot as `refused` with the reason, and the server logs
a warning with the event `codeq_schedule_slot_refused`. The next slots are refused
too, until the topic or the schedule changes.

`max` holds for the whole outage, even when the leader changes again while the
schedule catches up. `catchUpRuns` shows how many missed slots it has gone
through by then.

The slots of `@every` count from the slot before. `all` keeps that rhythm; `one`
starts a new one from the moment the schedule goes on.

## Overlap

With `"overlap": "skip"` a slot does not fire while the task of the slot that
fired last (`lastTaskId`) waits or runs. The slot is recorded as skipped, not
fired later, and the next one is asked again. A task counts as finished once it
is `COMPLETED`, `FAILED` or `CANCELLED`, or no longer stored. One that waits for
its delay, or for another attempt, is not finished.

Together with `catchUp` `all` this usually fires the first missed slot only: the
others find its task waiting. Skipped slots count towards `max`.

## Jitter

With `jitterSeconds` each task becomes claimable after a random number of seconds
from 0 to that value, counted from the moment its slot fires. Until then it is
`delayed` like any task with a delay. The slots do not move, and
`limits.maxDelaySeconds` does not apply. Use it to keep many schedules of the same
slot from running in the same second.

## Run now

```bash
curl -X POST http://localhost:8080/v1/codeq/admin/schedules/nightly-sync/run \
  -H 'Authorization: Bearer <admin-token>'
```

This creates one task from the template at once and answers `202` with it.
`nextRunAt`, `lastRunAt` and `lastTaskId` stay as they are. A run takes no
jitter, waits for no other task, is not seen by `overlap`, and works while the
schedule is paused. It creates a task under the command of the schedule, so a
command that begins with `cf-` needs a token that names it. A full queue refuses
it like any other create, with `429 queue_full`, and it counts for the
[rate limit](limits.md#rate-limits) of the creates.

Every call creates a task. When an answer leaves open whether the call took
effect ([errors](errors.md#which-requests-to-send-again)), look for the task
before you repeat it: in `recentRuns`, and after `outcome_unknown` among the tasks
of the command too, because the history only has runs whose task is known to
exist.

## List the schedules

`GET /v1/codeq/admin/schedules` answers every schedule of the tenant in the order of
their names, without the histories: `{"schedules":[…]}`.

With `limit` or `cursor` it answers one page, `{"schedules":[…],"nextCursor":"…"}`:

```bash
curl 'http://localhost:8080/v1/codeq/admin/schedules?limit=50' \
  -H 'Authorization: Bearer <admin-token>'
```

Pass `cursor=<nextCursor>` to get the next page until `nextCursor` is absent. A page
has at most `limit` schedules: 1 to 500, and 100 when a request has only a `cursor`.
A schedule that is there all the time is on exactly one page, also when others are
created and deleted meanwhile. What the listing of a follower can miss is the same
as for the [topics](../README.md#list-the-topics).

## History

`recentRuns` has the last ten entries, the latest first. It is absent until there
is one.

```json
"recentRuns": [
  {"firedAt": "2026-12-25T10:12:40.5Z", "taskId": "…", "outcome": "manual"},
  {"slot": "2026-12-25T10:00:00Z", "outcome": "skipped_overlap"},
  {"slot": "2026-12-25T09:00:00Z", "firedAt": "2026-12-25T09:00:00.4Z", "taskId": "…", "outcome": "fired"}
]
```

| `outcome` | Meaning |
|---|---|
| `fired` | The slot created `taskId` at `firedAt` |
| `skipped_overlap` | The task before it was not finished |
| `missed` | Nobody fired the slot in time, and `catchUp` gave it up. Or its queue was full: `error` says so. |
| `refused` | The server refused the task of the slot. `error` says why. |
| `manual` | Somebody ran the schedule. There is no `slot`. |

After a long outage the entries are the last ten slots before it ended, so the
task `one` created for the first missed slot may only be in `lastTaskId`.

## How often a schedule may fire

An operator can bound it with `limits.minScheduleIntervalSeconds`
([limits](limits.md)). A `PUT` of a rule with two slots closer together than that
answers `400 invalid_request`. The default of 1 bounds nothing, since no rule
fires more often than once a second. Schedules stored before the limit keep
firing.

The answer depends on the rule alone, not on the time of the request: the server
compares a hundred slots of the rule, counted from a fixed time and in UTC. A
limit of 300 refuses `0,1 9 * * *`, whose two slots of a day are a minute apart.
The hour that a change to summer time skips does not count. A rule with many slots
a day, whose closest two come after the first hundred, can pass.

## While a cluster is upgraded

A node of v0.6 does not know `jitterSeconds`, `catchUp`, `overlap`, the history or
the run route. It would drop the fields when it writes a schedule as the leader,
and it neither fires a rule with the day 7 nor serves a name of more than 63
characters. All of this is therefore the feature `schedules-v2`, which waits for
[cluster version](upgrading.md#the-cluster-version) 2.

Below that version a `PUT` that uses one of these, and a run, answer
`503 feature_unavailable`, and no history is kept. The version rises by itself
once every node runs v0.7.0 or later, unless `raft.maxClusterVersion` holds it
back. A node of v0.6 answers as it always did: `400` to a field it does not know,
also when a newer node sends it the `PUT` because it leads, and `404` to a run that
a client sends to it. Schedules that use none of this work all along.

A node of v0.7.0 knows neither the outcome `refused` nor `error`. Until the cluster
version is 3, which needs v0.8.0 on every node, a refused slot is in the history as
`missed`, and no entry has an `error`. This is the feature `schedule-reasons`. The
log and the metric say `refused` before that.

A node of a release before v0.9.0 has no pages. It ignores `limit` and `cursor` and
answers every schedule, without a `nextCursor`. A client that goes on until there is
no `nextCursor` still gets them all, but some of them twice when one node answers
with a page and an older one with the whole list.

## Metrics

- `codeq_schedule_fires_total{outcome}` counts slots as `enqueued` (fired),
  `failed` (retried a second later), `superseded` (the schedule changed while it
  fired), `skipped_overlap`, `missed` (for an outage at most ten for each
  schedule) and `refused`, and runs as `manual`.
- `codeq_schedule_fire_delay_seconds` is how long after its slot a task was
  created. It includes the slots that were caught up, and not the jitter.
