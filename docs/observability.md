# Observability

Every node serves its metrics at `GET /metrics` on the HTTP port, in the text
format of Prometheus and without a token.

[`deploy/observability`](../deploy/observability) has two files for them:

- [`alerting-rules.yml`](../deploy/observability/alerting-rules.yml), the alerts for
  Prometheus. [What to alert on](#what-to-alert-on) explains each of them. Give every
  cluster a scrape job of its own, with `codeq` in its name. The `serviceMonitor` of the
  [Helm chart](../helm/codeq/README.md#metrics-and-network-policy) does so, unless
  `nameOverride` or `fullnameOverride` takes the word out of its names.
- [`dashboard.json`](../deploy/observability/dashboard.json), a dashboard for Grafana
  10.3 or later. Import it and pick the data source and the job.

The [local development stack](../deploy/docker-compose/local-dev/README.md) starts
Prometheus and Grafana with both.

A metric keeps its name and its labels in later releases. The two files can change with
each release, so take them over together with the server
([compatibility](compatibility.md#metrics)).

## Several nodes

Scrape every node of a cluster and not the load balancer in front of it: each node
knows only what happens on it. A counter goes up on the node that did the work,
which is the leader for nearly everything that is done with tasks. So add up the
nodes, and never look at the one that leads now:

```
sum by (command) (rate(codeq_task_created_total[5m]))
```

The counters start at 0 when a node starts. `rate` and `increase` take care of that.

`codeq_build_info{version,commit,go_version}` is always 1, and its labels say which build a
node runs. So this tells how far an upgrade has come:

```
count by (version) (codeq_build_info)
```

## Queues

| Metric | What it tells |
|---|---|
| `codeq_queue_tasks{command,state}` | How many tasks a queue has, by their state: `ready`, `delayed`, `in_progress`, or `dlq` for the dead letters |
| `codeq_queue_oldest_ready_age_seconds{command}` | How long the task that waits longest has been ready, 0 when none is |
| `codeq_queue_paused{command}` | 1 while the queue is paused. There is no such series for any other queue |

They say what `GET /v1/codeq/admin/queues/{command}` says, for all tenants together.
A node looks at its queues every 15 seconds and not at every scrape.

Only the node that leads a shard reports its tasks, and it stops as soon as it loses
the lead. So the sum over the nodes is the number in the cluster, and the highest age
is the age in the cluster:

```
sum by (command, state) (codeq_queue_tasks)
max by (command) (codeq_queue_oldest_ready_age_seconds)
```

- The age says more than the number. A thousand ready tasks are fine when the workers
  get through them within a second. A single one that is an hour old is not.
- The age begins when a worker could have the task, as the
  [wait](#how-long-tasks-wait-and-run) does. A delayed task whose time has come counts,
  although its state is `delayed` until a worker asks for it. For a task that comes
  back from a worker the age begins again.
- A paused queue has the age 0, because its tasks do not wait for a worker.

## How many tasks come and go

| Metric | What it counts |
|---|---|
| `codeq_task_created_total{command}` | The tasks that were created |
| `codeq_task_claimed_total{command}` | The deliveries to a worker. A task that is delivered three times counts three times |
| `codeq_task_completed_total{command,status,reason}` | The tasks that ended, by the status they have now: `COMPLETED`, `FAILED` or `CANCELLED`. The `reason` says [why one failed](#codeqhighfailurerate) |
| `codeq_task_cancelled_total{command,phase}` | The [cancelled](../README.md#cancel-a-task) ones among them, by where the cancel found the task: `waiting`, or `in_progress` at a worker |
| `codeq_lease_expired_total{command}` | The deliveries whose worker did not answer before the lease ran out. The task goes back to its queue or becomes a dead letter |
| `codeq_task_deferred_total{command}` | The deliveries that were [given back unused](../README.md#deliveries-and-giving-a-task-back), by the worker or because the task did not reach it. They do not count as an attempt |
| `codeq_dead_letter_routes_total{command,outcome}` | The dead letters of a queue that has a [dead-letter topic](../README.md#dead-letter-topics): `copied` to its queue, or not, because of `no_topic`, `circle` or `absolute_expiry` |
| `codeq_claim_attempts_total{outcome}` | How often a claim looked for a task: `claimed` when it got one or more, `empty` when there was none for it, `error` when the look failed |

While more tasks are created than end, the queue grows. Many looks that find nothing are
no fault: a claim that waits looks again when a task may be ready for it, and every five
seconds. They show that workers are idle.

## How long tasks wait and run

| Metric | What it tells |
|---|---|
| `codeq_task_wait_seconds{command}` | How long a task was ready before a worker claimed it |
| `codeq_task_run_seconds{command}` | The time from the claim to the result or the nack of the worker |
| `codeq_task_processing_latency_seconds{command,status}` | The time from the create to the end of the task, with every delay and every attempt |

The first two describe deliveries: a task that is delivered three times counts
three times. All three are histograms. This is the time within which 95% of the
tasks of each command were claimed:

```
histogram_quantile(0.95, sum by (command, le) (rate(codeq_task_wait_seconds_bucket[5m])))
```

- The wait begins when a worker could have the task: when it is created, when it
  comes back from a worker or from the dead-letter queue, or when its delay is
  over. A pause and a [dispatch limit](dispatch-limits.md) make it longer.
- When the wait grows, the workers do not keep up. Compare it with the run: either
  each task takes longer than before, or there are more of them.
- A delivery without an answer is not in the run, because nobody knows when the
  worker gave up. `codeq_lease_expired_total` counts those. A task that a worker
  deferred or abandoned is not in it either: it did not run.

## Dispatch limits

[Limits](dispatch-limits.md) can keep a task waiting that is ready while workers are free:

| Metric | What it tells |
|---|---|
| `codeq_queue_inflight{command}` | How many tasks workers hold at this moment, on the node that leads them. The caps bound this number |
| `codeq_dispatch_throttled_total{command}` | How often the rate of a queue turned a claim away, or left it with fewer tasks than it asked for. A claim that waits counts each time it looks |
| `codeq_dispatch_parked{command}` | How many ready tasks wait for another task with the same [concurrency key](dispatch-limits.md#tasks-that-share-a-key) |

When most ready tasks are parked, more workers do not help.
[What the statistics say](dispatch-limits.md#what-the-statistics-say) tells how to find
the key they wait for.

## Published messages

| Metric | What it tells |
|---|---|
| `codeq_topic_published_total{topic}` | How many messages were [published](subscriptions.md#publishing) to a topic |
| `codeq_topic_fanout_tasks_total{topic}` | How many tasks they became, one for each subscription that got the message |

- When the first grows and the second does not, no subscription gets the messages.
  The topic has none, or their filters leave all of the messages out.
- A repeat of a message counts only when it stores something.
- Everything else about the tasks is under the command of the queue they are in,
  `<topic>:<name>`. So `codeq_queue_oldest_ready_age_seconds` says which subscription is
  behind.

## Callbacks

A [callback](callbacks.md) tells the producer of a task how it has ended.

| Metric | What it tells |
|---|---|
| `codeq_callbacks{shard,state}` | How many callbacks are `pending`, which are still being sent, and `failed`, which were given up |
| `codeq_callback_oldest_pending_age_seconds{shard}` | How long ago the task ended whose callback has waited longest, 0 when none is pending |
| `codeq_callback_attempts_total{outcome}` | The attempts: `delivered`, `rejected` when the receiver answered with another status than `2xx`, `unanswered` when there was no answer, and `refused` when the outbound policy does not allow the destination |
| `codeq_webhook_deliveries_total{kind="task_result",command,outcome}` | The callbacks that ended: `success` when they have arrived, `failure` when they were given up |

Only the node that leads a shard reports the first two. It counts the callbacks every
15 seconds.

- An attempt that fails is repeated, for a day by default, so it says little on its
  own. When a receiver is down, the age grows, and the callbacks to others go out as
  before.
- A `failure` comes at the end of that day. `failed` is the number of callbacks that
  somebody can [have sent again](callbacks.md#callbacks-that-did-not-arrive).
- Below [cluster version](upgrading.md#the-cluster-version) 4 the callbacks are kept in
  memory, and only the last of these metrics has them.

## Recurring schedules

| Metric | What it tells |
|---|---|
| `codeq_schedule_fires_total{outcome}` | What became of the slots of the [schedules](schedules.md): `enqueued` when there is a task for it, or [why there is none](schedules.md#metrics). `manual` counts the runs that somebody [asked for](schedules.md#run-now) |
| `codeq_schedule_fire_delay_seconds` | How long after its slot a task was created. A histogram |

## What the server refuses

The client gets a [code](errors.md#codes) with each of these refusals:

| Metric | What was refused |
|---|---|
| `codeq_quota_refused_total{quota}` | What is over a [quota](limits.md#quotas). The label is the name of its setting, `maxQueuedPerQueue` for example |
| `codeq_rate_limit_hits_total{scope,operation}` | The requests over a [rate limit](limits.md#rate-limits). A `Ready` on a worker stream counts too, although it only has to wait |
| `codeq_storage_admission_refused_total` | New tasks while the [data volume](#disk) is over its threshold |
| `codeq_absolute_identity_refused_total{shard}` | New tasks with a deadline while a shard has [as many as it can](#tasks-with-a-deadline) |
| `codeq_idempotency_conflict_total{route,kind}` | Creates with the [idempotency key](../README.md#repeat-a-create-safely) of a task that the caller may not see, because it is in another tenant or topic. The `kind` is `binding` for a [binding-scoped token](security/scopes.md#binding-scoped-tokens) and `token` for any other |
| `codeq_binding_scope_denied_total{reason,route}` | Requests for something that a binding-scoped token does not allow |

## What the server removes by itself

`codeq_reaper_ticks_total{sweep,outcome}` counts the runs of the loops that clean up
behind the tasks. Only the node that leads a shard cleans it up.

| `sweep` | What it removes |
|---|---|
| `lease` | Leases that have run out. Their tasks go back to the queue or to the dead letters |
| `ttl` | Tasks that are past their [deadline](absolute-expiry.md), with what their [callbacks](callbacks.md) say about them, and those that a release before v0.7.0 has finished |
| `retention` | Finished tasks with their results and the callbacks that were given up, once their [retention](../README.md#queue-topic-administration) is over |
| `idempotency` | The [idempotency keys](../README.md#repeat-a-create-safely) of tasks that are gone |
| `audit` | Records of the [audit trail](audit.md) that are old enough |

The `outcome` is `progress` when a run removed something and `idle` when there was
nothing to remove. `stalled` means that there was something and none of it could be
removed, `error` that the run failed, and `deferred` that a new leader was not ready
for it. When one of these three goes on, the log says why.

The keys go slowly, so that creates and claims do not notice it. Every ten minutes the
leader of a shard begins to go through all its keys, and it looks at 1,000 of them a
second at most: a million take 17 minutes or more. When creates add more than 500 keys
a second it looks at two for each new one, so that they do not pile up.

Finished tasks go in steps, for as long as there are any whose retention is over. After
each step the shard rests twice as long as the step took, so creates and claims have the
disk to themselves for two thirds of the time. It does not rest while it removes fewer than
two tasks for each one that finishes.

What a shard can remove has a limit, because it reads every finished task once more. That
is quick when a neighbour on the disk was read just before. The IDs that the server and the
Go clients give begin with the time, so tasks that were created together are neighbours, and
most of them finish together too. With random IDs, which a client may choose, every task is
a read of its own. Tasks a second, on a disk that takes 110 µs for a read, while 5,000 a
second were created and finished:

| IDs | Tasks that finish together were created | Removed with the rests | Without |
| --- | --- | --- | --- |
| Begin with the time | within 5 seconds | 8,500 | over 10,000 |
| Begin with the time | within a minute | 6,400 | 9,600 |
| Random | | 2,000 | 5,500 |

The more the disk takes for a read, the fewer it is: 4,000 with random IDs and without a
rest when it takes 145 µs. A shard that finishes more than it can remove for hours keeps
finished tasks longer than their retention, and it grows.
[CodeqRetentionBehind](#codeqretentionbehind) says what helps.

`codeq_retention_behind_seconds{shard}` tells whether a shard keeps up. It says for how
long the oldest finished task should have been gone. Up to a minute is normal, because
the shard looks for them twice a minute. It is 0 when there is no such task, and on a
node that does not lead the shard. When more tasks finish than the shard can remove, the
gauge grows until CodeqRetentionBehind fires.

## Tasks with a deadline

A shard has room for a limited number of tasks with a [deadline](absolute-expiry.md). One
that has expired takes its room for 48 hours more, because the shard remembers its ID.

| Metric | What it tells |
|---|---|
| `codeq_absolute_identity_usage{shard}` | How many a shard has or remembers. Only the node that leads the shard keeps this up to date |
| `codeq_absolute_identity_capacity{shard}` | How many there can be: `absoluteExpiryMaxIdentitiesPerShard` |
| `codeq_absolute_expired_purged_total` | The tasks that were removed because their deadline had passed |
| `codeq_absolute_completed_purged_total` | The tasks that were removed because they were completed or cancelled |

## Raft

A node with Raft has these for each shard. They are read at the moment of the
scrape.

| Metric | What it tells |
|---|---|
| `codeq_raft_is_leader{shard}` | 1 on the node that leads the shard, 0 on the others |
| `codeq_raft_term{shard}` | A number that every election raises, and every handover. It is above 67 million in a cluster that has [gone on without lost nodes](cluster-operations.md#when-the-quorum-is-lost-for-good), and that is no problem |
| `codeq_raft_last_contact_seconds{shard}` | How long ago the node heard from the leader, 0 on the leader |
| `codeq_raft_commit_index{shard}` | The newest entry of the log that is on more than half of the voters. A follower knows it from the leader, also when it does not have the entry itself |
| `codeq_raft_applied_index{shard}` | The newest entry that is in the store of the node. The difference between the two is what the node lacks |
| `codeq_raft_last_snapshot_age_seconds{shard}` | The age of the newest snapshot on the node, if there is one. In a shard with few writes it grows old, and that is no problem |
| `codeq_raft_peers{shard}` | How many nodes vote in the shard |

`codeq_raft_applied_index` is 0 while a snapshot from the leader replaces the store. It
goes back to the newest snapshot of the node, or to 0, when the node has to
[apply its log again](storage-safety.md#restart-of-a-raft-voter) after a start.

A cluster that was [restored from a backup](recovery.md) does not count from 1. Its log
and its terms begin with the time of the restore in microseconds, which is about 1.8
quadrillion. So a node seems to lack as many entries there while it loads a snapshot.

A leader answers a write that changed nothing, a create that joined a waiting
task for example, only once a majority has confirmed that it still leads
([ADR 0028](adr/0028-one-change-of-a-task-at-a-time.md#answers-without-a-commit)).
A write that was stored at the same time confirms it too, so the node asks only
when there is none:

| Metric | What it tells |
|---|---|
| `codeq_leadership_rounds_total{result}` | How often the node asked a majority whether it still leads. `confirmed`: it does. `refused`: another node leads, or no majority answered in time, and the answers that waited went to the leader or were `503 leader_unavailable` |
| `codeq_leadership_waits_total` | How many answers waited for such a round. Answers that wait at the same time share one |

Refused rounds are expected around an election. Many of them on a node that goes
on leading say that it reaches its followers too slowly.

The leader of a shard can hand it over to another node. That is quicker than an
election: the shard takes no writes for some milliseconds. The node that led it until
then counts it and writes it to its log, with the `reason`: `leaders_apart` when
[one node is to lead every shard](cluster-operations.md#one-leader-for-every-shard).

| Metric | What it tells |
|---|---|
| `codeq_raft_handovers_total{shard,reason,outcome}` | The shards that this node was to hand over, by the reason. The outcome is `moved`; `failed`, if the shard took no writes for a moment and the other node does not lead it; or `waits`, if the other node could not take it now and nothing was tried |

| `event` in the log | What has happened |
|---|---|
| `codeq_shard_handed_over` | The node `to` leads the shard now |
| `codeq_shard_handover_failed` | The shard has not arrived there. `err` says why |
| `codeq_shard_handover_waits` | The shard stays for now, because the node `to` cannot take it. `err` says why. Until that changes, only the metric counts on |

A node that [stops](cluster-operations.md#stop-a-node) hands over all its shards, with
the `reason` `shutdown`. Its log has a line with the `event` `codeq_drain` for every step
of the stop. Look there rather than at the metric, which can end with the node before
Prometheus has read it.

A node that does not lead passes on to the leader what only the leader can do:

| Metric | What it tells |
|---|---|
| `codeq_leader_forward_total{route,result}` | The requests that were to be passed on. `ok`: the client got the answer of the leader, and it was no `503`. Any other `result` says what went wrong, and the log has a line about it with the `event` `codeq_leader_forward` |

While a shard has no leader, some requests fail: the client gets `503 leader_unavailable`
and can [send them again](errors.md#which-requests-to-send-again). After a `timeout` and
after `interrupted` nobody knows whether the leader did what was asked.

## Disk

A node looks at the volume with its data directory every five seconds
(`storage.checkIntervalSeconds`). When the volume fills up, the node
[refuses new tasks](storage-safety.md#data-volume-admission-storage_capacity). Everything
that makes room goes on.

| Metric | What it tells |
|---|---|
| `codeq_storage_data_dir_total_bytes` | The size of the volume |
| `codeq_storage_data_dir_free_bytes` | How much of it the server can still use |
| `codeq_storage_data_dir_used_ratio` | The part that is in use, from 0 to 1 |
| `codeq_storage_admission_threshold_ratio` | The part in use at which new tasks are refused, as it is configured |
| `codeq_storage_admission_effective_threshold_ratio` | The same as it applies now. It is lower when the next Raft snapshot [needs the room](storage-safety.md#raft-snapshot-headroom) |
| `codeq_storage_admission_blocked` | 1 while the node refuses new tasks, 0 otherwise |
| `codeq_storage_stat_errors_total` | How often the node could not see how full the volume is, or how large its snapshots are. As long as it cannot see the volume, it does not refuse tasks because of it |

This is what takes the room. A store grows with the tasks that wait and with the finished
ones, which stay until their [retention](#what-the-server-removes-by-itself) is over.

| Metric | What it tells |
|---|---|
| `codeq_pebble_disk_usage_bytes{shard}` | The size of the store of a shard, with its log |
| `codeq_storage_snapshot_disk_bytes` | The size of the Raft snapshots of all shards, with one that is being written |
| `codeq_storage_snapshot_estimate_bytes` | How much the next snapshot of every shard will take, together |
| `codeq_raft_snapshot_retain` | How many snapshots of a shard the node [keeps](storage-safety.md#raft-retention) |
| `codeq_storage_reserve_bytes` | The size of the [reserve](storage-safety.md#emergency-reserve), a file that the node deletes when the volume is nearly full |
| `codeq_storage_reserve_released_total` | How often the node deleted the reserve for that reason |

And these tell whether the disk is fast enough:

| Metric | What it tells |
|---|---|
| `codeq_storage_sync_duration_seconds` | How long the disk took for each sync in the background. A histogram. It is empty with [`fsyncOnCommit: true`](storage-safety.md#with-fsynconcommit-true), because every write waits for the disk itself |
| `codeq_storage_sync_total{outcome}` | These syncs, `ok` or `error`. The server stops [after an error](storage-safety.md#when-a-sync-fails) |
| `codeq_pebble_l0_files{shard}` | How many files the store has written and not merged with the older ones yet |
| `codeq_pebble_l0_sublevels{shard}` | In how many of these files, one after the other, a read may have to look. At `memory.pebbleL0StopWritesThreshold`, 64 by default, writes wait until there are fewer |
| `codeq_pebble_compaction_debt_bytes{shard}` | About how much the store has to write until all of its files are merged |

The last three rise and fall while the server works. When they only rise, the disk does not
keep up with the writes.

## Memory

[Memory sizing](storage-safety.md#memory-sizing) explains how the server divides what it has.

| Metric | What it tells |
|---|---|
| `codeq_memory_container_limit_bytes` | The limit of the container. 0 when there is none, or the server cannot see it |
| `codeq_memory_go_limit_bytes` | The limit that the server tries to keep to, 70% of the other one by default. 0 when there is none |
| `codeq_memory_go_live_heap_bytes` | How much is really in use, as the last garbage collection found it |
| `codeq_memory_gc_cpu_fraction` | The part of the processors that the garbage collection takes, from 0 to 1 |
| `codeq_memory_pressure_warnings_total` | The warnings in the log that more than 90% of the limit is in use, or that the garbage collection takes a quarter of the processors or more. There is one in five minutes at most |
| `codeq_pebble_cache_capacity_bytes{shard}` | How much of what it has read from the disk a shard can keep |
| `codeq_pebble_memtable_bytes{shard}` | How much a shard collects before it writes a file of its store |
| `codeq_memory_pebble_sizing_floored` | 1 when the limit of the container is too small for the number of shards, 0 otherwise |
| `codeq_memory_pebble_min_safe_limit_bytes` | The smallest limit that is enough for them |

The node that leads a shard also has in memory which of its tasks are ready and which are
with a worker:

| Metric | What it tells |
|---|---|
| `codeq_dispatch_hints{shard}` | How many ready tasks it knows. It keeps their IDs and not what is in them |
| `codeq_dispatch_hint_queues{shard}` | How many lists they are in. There is one for each command, tenant and priority with ready tasks |
| `codeq_dispatch_overflowed_queues{shard}` | How many of the lists are full. One holds 100,000 tasks, and the node reads the others from the disk when their turn comes |
| `codeq_dispatch_inflight{shard}` | How many tasks the claims are taking out of the lists at this moment |
| `codeq_lease_entries{shard}` | How many tasks are with a worker |

What another node says here is left over from before, until it leads the shard again.

## Certificates

A server with [TLS](security/transport.md) has these:

| Metric | What it tells |
|---|---|
| `codeq_tls_certificate_expiry_timestamp_seconds{setting}` | When a certificate expires, as a Unix time. The label is the setting that names its file |
| `codeq_tls_reloads_total{setting,outcome}` | How often the node found a [changed file](security/transport.md#new-certificates-without-a-restart). `ok`: it uses the new certificate. `failed`: it cannot, and goes on with the old one. This goes up until the file is repaired |
| `codeq_raft_connections_total{direction,outcome}` | The connections between the nodes, `accepted` and `dialed`: with `tls`, in `plaintext`, or `failed`. They count while `tls.raft.mode` is `permissive` or `strict` |

## Keys of the token issuer

The provider `jwks` fetches the public keys of the token issuer. It keeps them, and asks for
them again when a token comes in and they are five minutes old.

| Metric | What it tells |
|---|---|
| `codeq_jwks_refresh_total{outcome}` | How often it asked: `success`, or what went wrong, `fetch_timeout` or `http_status` for example |
| `codeq_jwks_refresh_skipped_total{trigger}` | How often it did not ask, because it had done so less than 30 seconds before. `unknown_kid`: a token named a key that is not among them. `refresh_ahead`: they were only getting old |
| `codeq_jwks_key_set_decisions_total{state}` | How often it looked for the key of a token, by the state of its keys |
| `codeq_jwks_key_set_age_seconds` | How old the keys were that a token was checked with. A histogram |

- `fresh`: the keys are less than five minutes old.
- `stale`: they are older. Some of these are normal, because new keys are fetched in the
  background. When the issuer does not answer, the server goes on with the old ones until
  they are 15 minutes old.
- `unavailable`: the issuer does not answer, and the server has no keys, only older ones, or
  not the one of the token. The client gets `503 auth_unavailable`, and with the next two as
  well.
- `kid_not_yet_known`: the token is newer than the keys, and its own is not among them.
- `canceled`: the client left before the keys were there.

## What to alert on

Every alert in `alerting-rules.yml` links to its section here. The thresholds are a
start. Change them where your tasks need others: five minutes are long for a mail
with a password, and nothing for a nightly report.

### CodeqTargetDown

Prometheus gets no metrics from a node. A cluster goes on while more than half of
its nodes are up, a single server does not. Look at the process and at the last
lines of its log. A server that cannot write to its disk
[stops by itself](storage-safety.md#when-an-acknowledged-write-is-on-the-disk).

### CodeqMemoryPressure

The heap of a node stays close to its limit, or the garbage collection takes much of
the processor. A container is killed soon after. Give it
[more memory](storage-safety.md#memory-sizing). The line `codeq_memory_pressure` in
the log of the node says what is in memory. On the node that leads, most of it belongs
to tasks that are ready or in progress. [Memory](#memory) has the metrics.

### CodeqCertificateExpiring

A certificate that a node uses expires within seven days. After that clients refuse
the server, and the nodes of a cluster refuse each other. The label `setting` names
the file. Put a new certificate there, and the node
[takes it without a restart](security/transport.md#when-a-certificate-has-expired).
Lower the threshold when your certificates are valid for less than two weeks.

### CodeqAuditRecordLost

The [audit trail](audit.md#how-far-you-can-rely-on-it) lacks the record of a bulk
action, of a run of a schedule, of a change of the cluster or of a refusal, because the
store did not take it. `codeq_audit_write_failures_total` counts them, and the log of the
node has the whole record in a line with the level `ERROR`. Look at why the store refuses
writes. When you have told a node to go on without lost nodes, it is because the cluster has
no quorum, and you need not do anything.

### CodeqShardWithoutLeader

No node leads a shard, so nobody can create, claim or finish its tasks: these
requests answer `503`. More than half of the voters have to be up and reach each
other. Find out which are down or cut off. `GET /v1/codeq/raft/status` tells how a
node sees its shards. If only Prometheus cannot reach the leader, `CodeqTargetDown`
fires too and the shard is fine. When so many nodes are lost for good that less than a
majority is left, the others can [go on without
them](cluster-operations.md#when-the-quorum-is-lost-for-good).

### CodeqLeadershipUnstable

The leader of a shard changed more than three times within half an hour. Each election
holds up the queues of the shard for some seconds. A rolling upgrade of three nodes
changes the leader three times at most, and without an election: a node that leads
[hands its shards over](cluster-operations.md#stop-a-node) before it ends. In a cluster
with several shards a failure can count twice: an election and, some seconds later, the
handover to
[the node that leads them all](cluster-operations.md#one-leader-for-every-shard).
`codeq_raft_handovers_total` has the handovers. Otherwise the leader is too slow to
answer in time, because of a slow disk or a busy processor, or the network between the
nodes loses packets.

### CodeqMemberCutOff

The shard has a leader, and a node has not heard from it for 30 seconds. The other
nodes go on without it, with one copy less. Look at the network between that node
and the leader, on the port of Raft. A node that waits to be added to the cluster, or
that was removed and still runs, looks the same. Its log
[says which](cluster-operations.md#a-node-that-is-not-ready).

### CodeqMemberBehind

The store of a node lacks what the shard has written in the last two minutes or
more, for ten minutes. When the leader fails, such a node cannot take over soon. It
was away for long and still catches up, or it is slower than the leader: compare the
disks and the processors. After a start `GET /readyz` answers `503`
[until the node has caught up](cluster-operations.md#a-node-that-is-not-ready). A
node that falls behind later stays ready, because it still answers reads, and only
this alert tells you.

### CodeqVolumeFull

The data volume of a node is over its threshold. The node refuses every create with
`storage_capacity`. Claims and results go on, so workers make room. Enlarge the
volume, or [delete tasks](../README.md#pause-resume-and-purge-a-queue) that nobody
needs. [Data-volume admission](storage-safety.md#data-volume-admission-storage_capacity)
explains the threshold, and [Disk](#disk) has the metrics that say how much room
there is and what takes it.

### CodeqVolumeFilling

The data volume is less than ten points away from the threshold of
[`CodeqVolumeFull`](#codeqvolumefull). There still is time to do the same.

### CodeqDiskSlow

One in a hundred syncs of the write-ahead log takes more than 0.1 seconds. The next
sync waits ten times as long as the last one took, so a crash of the machine can take
[the writes of a second](storage-safety.md#when-an-acknowledged-write-is-on-the-disk)
or more. A slow disk also makes a leader lose its lead. Network volumes with a limit
on operations are a common reason.

### CodeqRetentionBehind

For an hour, a shard has had finished tasks that should have been gone more than an
hour before. See whether `codeq_retention_behind_seconds` falls. After a shorter
retention, or when the cluster was down for long, there is much to remove and the shard
only needs time. When it rises, more tasks finish than
[the shard can remove](#what-the-server-removes-by-itself), and the volume fills up.

- When your producers choose random IDs, leave the ID to the server or let it begin with the
  time, as a UUID of version 7 does. That helps with the tasks that are created from then on.
- A faster disk helps. More shards help too, but their number is
  [chosen before the first start](upgrading.md#the-data-directory).
- A shorter retention does not help as long as the tasks come from the disk, because as many
  of them have to go in a second as before. When it is so short that they are still in
  memory, a shard removes about 26,000 a second.

When `codeq_reaper_ticks_total{sweep="retention",outcome="error"}` goes up, the shard
cannot remove some of them, and the log says why.

### CodeqTasksWaitLong

A task of a command has been ready for more than five minutes and no worker has taken
it. Compare with [how long the tasks run](#how-long-tasks-wait-and-run). When that
has not changed, there are too few workers, or a
[dispatch limit](dispatch-limits.md#what-the-statistics-say) holds the tasks back:
`codeq_dispatch_throttled_total` tells about the rate, and `codeq_dispatch_parked`
about tasks that wait for their key. If only tasks with a low priority wait, the
workers are busy with the others.

### CodeqNoTasksClaimed

Tasks of a command are ready, no worker holds one, and none was claimed for ten
minutes. Check that workers for this command run and that their token has its name,
its tenant and the scope to claim. In an
[ordered queue](dispatch-limits.md#tasks-in-order) a task that waits for its next
attempt can hold back all others with its key.

### CodeqDeadLetters

A command has dead letters. `GET /v1/codeq/admin/queues/{command}/tasks?state=dlq`
[lists them](../README.md#list-the-tasks-of-a-queue-state) with their errors. Repair
the cause, then [put them back](../README.md#dead-letter-administration) or delete
them. The server deletes them by itself when their retention is over, after 14 days
unless the topic says otherwise. Raise the threshold for a command that always has
some.

### CodeqQueuePaused

A queue has been [paused](../README.md#pause-resume-and-purge-a-queue) for a day, and
its tasks pile up. `GET /v1/codeq/admin/queues/{command}` says who paused it and why.
Resume it, or silence the alert when the pause is meant to last.

### CodeqHighFailureRate

More than a tenth of the tasks of a command that end are dead letters. The label
`reason` of `codeq_task_completed_total` says why: `FAILED_RESULT` and
`NOT_RETRYABLE` when a worker said so, `MAX_ATTEMPTS`, `LEASE_EXPIRED` and
`MAX_DEFERRALS` when the attempts or the deferrals were used up. Repair the cause,
then [put the tasks back](../README.md#dead-letter-administration).

### CodeqLeaseExpirySpiking

The lease of more than one in twenty claimed tasks of a command runs out. Its worker
crashed, lost its connection or needs more time than the lease gives. The task is
delivered again, so its work may be done twice. When `codeq_task_run_seconds` comes
close to the lease, let the workers send heartbeats or ask for a longer lease.

### CodeqRateLimitSustained

Clients are over a [rate limit](limits.md#rate-limits) for ten minutes. The label
`scope` says which one. Raise it, or slow the client down.

### CodeqQuotaReached

Creates are refused because a [quota](limits.md#quotas) is used up. The label `quota`
is its setting. When it is the quota of a queue, the workers do not keep up or the
queue is paused.

### CodeqWebhookFailureRate

More than a fifth of the callbacks that tell producers of a command about finished
tasks fail. The receiver is down, too slow, or refuses them.

A `task_result` counts when the server gives it up, up to a day after the first
attempt. The log then has a line with the event `codeq_callback_given_up`, and you can
[have the callback sent again](callbacks.md#callbacks-that-did-not-arrive).

### CodeqCallbacksLate

The producer of a task still does not know how it has ended, more than 15 minutes later.
The receiver of its callback is down, or refuses it, or more callbacks come than it takes.
Nothing is lost yet: the server goes on [for a day](callbacks.md#attempts) by default.
`GET /v1/codeq/admin/callbacks?state=pending` lists the callbacks of a tenant that wait,
with the reason of the last attempt. A receiver that is back has all of them within half
an hour.

If the receivers belong to others, one that is gone for good keeps this alert on. Raise
the threshold then.

### CodeqSchedulesMissed

A slot of a recurring schedule passed without a task. The label `outcome` says how:

- `missed`: nobody led the shard at that time, or the queue was full.
  [Missed slots](schedules.md#missed-slots) explains the choices.
- `refused`: the server does not take the task, for example because the topic of its
  command got `absoluteExpiry`. The next slots are refused too, until the topic or the
  schedule changes.

The [history](schedules.md#history) of the schedule has the slot. For a full queue and
for a refused task it also has the reason, and the log names the schedule in a line with
the event `codeq_schedule_slot_missed` or `codeq_schedule_slot_refused`.

### CodeqTooManyCommands

More commands than `metrics.maxSeries` were seen, more topics, or more queues of tenants
when they have series of their own, and the rest counts together. The label `label` says
which. See the next section.

## Series per command

The metrics about tasks have the label `command`. Clients make up commands, each of
them takes about 90 series, most of them buckets of histograms, and a series stays
in the memory of the server and of Prometheus. So the number of commands is bounded.
The first `metrics.maxSeries` commands that a server meets have series of their own,
and all others count together under the command `_other`, which no task can have.
After a restart the places are free again.

A queue is the same whether its command is written in upper or lower case. The
metrics have it as the server saw it first.

`codeq_metrics_folded_total{label="command"}` counts how often something went to
`_other`. When it grows, look at the commands. Often they contain something that is
different for every task, such as an ID, which belongs into the payload or the
metadata of the task.

The topics of [published messages](#published-messages) are bounded in the same way:
the first `metrics.maxSeries` have series of their own, and the others count under the
topic `_other`, with `codeq_metrics_folded_total{label="topic"}`. Topics of two tenants
that have one name count together.

With `metrics.tenantLabel: true` the three metrics about [queues](#queues) also have
the label `tenant`. Everybody who can read `/metrics` then sees the IDs of the
tenants. Each command of each tenant takes five series, and `metrics.maxSeries` bounds
them in the same way: what is over it counts under the tenant `_other`, and
`codeq_metrics_folded_total{label="tenant"}` goes up. An empty queue makes room for one
with tasks.

| Setting | Environment | Default | Meaning |
|---|---|---|---|
| `metrics.maxSeries` | `METRICS_MAX_SERIES` | `2000` | How many commands have series of their own, and how many topics, from 1 to 1000000. |
| `metrics.tenantLabel` | `METRICS_TENANT_LABEL` | `false` | Whether the metrics about queues tell the tenants apart. |
| `metrics.sampleIntervalSeconds` | `METRICS_SAMPLE_INTERVAL_SECONDS` | `15` | How many seconds pass between two looks at the queues, from 1 to 3600. |

Add the key `metrics` to the configuration file once every node runs v0.8.0 or
later: v0.7.x refuses a file with a key it does not know.

## Access log

With `accessLog: true` (`ACCESS_LOG`) a node writes a line to its log for every
HTTP request, when the answer is complete. It is off by default. The lines are at
the level `INFO` and are written whatever `logLevel` is. For the key `accessLog` in
the configuration file the same holds as for `metrics`: every node has to run v0.8.0
or later.

```json
{"time":"2026-12-25T18:40:03.512Z","level":"INFO","msg":"request","event":"codeq_request","method":"POST","route":"/v1/codeq/tasks/:id/result","status":200,"durationMs":1.734,"tenantId":"acme","requestId":"4f1c2a9d5b7e4c0f8a3d6e1b2c9f7a50"}
```

| Field | Meaning |
|---|---|
| `route` | The pattern of the route, never the path itself. `unmatched` is a request for which there is no route. |
| `status` | The status of the answer, or 499 when the client left before there was one. |
| `durationMs` | How long the answer took. A claim that waits for a task takes as long as it waits. |
| `tenantId` | The tenant of the token. It is empty when the request had none that the server accepts. |
| `requestId` | The `X-Request-Id` of the request, or the one that the server gave it because it had none, or one of more than 128 bytes. The answer has it too. |

Nothing else of a request is in the line: no token, no header, no query, no task ID
and no payload. A follower that sends a request on to the leader writes a line, and
the leader writes one with the same `requestId`.

Requests for `/metrics` and the health checks are in the log like all others. The
messages on the gRPC streams of workers and producers are not.
