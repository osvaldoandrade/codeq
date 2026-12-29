# Storage and memory safety

Each CodeQ node keeps its queue in an embedded Pebble store on a local volume.
A full volume is the one failure Pebble cannot recover from by itself: it can
no longer write its WAL, MANIFEST or compaction output, the process exits and
the next start cannot open the store. Fixed Pebble buffers (256 MiB cache plus
64 MiB memtables per shard) also exceeded small container limits. These
safeguards add no infrastructure and do not change the on-disk format.

## Data-volume admission (`storage_capacity`)

The guard samples the filesystem holding the data path (`statfs`, space
available to the non-root process) every `checkIntervalSeconds`. At or above
`admissionMaxUsedFraction` used, **new** task creation is refused:

- `POST /v1/codeq/tasks` answers `429` with the code `storage_capacity` and
  `Retry-After: 30`; batch items and the acks of the producer stream have the
  same code ([errors](errors.md)); a recurring schedule fire is refused and
  retried on the next runner tick. Once the slot counts as missed, the
  [catch-up policy](schedules.md#missed-slots) of the schedule decides whether it
  still fires; by default it does.
- Idempotent and deduplicated replays of existing tasks are still answered.
- Claims, lease renewals, progress, results, nacks, deferrals, abandons,
  deletions, cleanup, compaction and Raft replication are never refused, so the
  queue drains and space can be reclaimed.
- A [backup](recovery.md) is refused as well, and one that is running ends. As
  long as it runs, the store keeps what was deleted since it began.

A failed sample leaves admission open (counted in `codeq_storage_stat_errors_total`).
On Raft, the leader decides with its own volume; followers still run the
reserve below. The guard is per node.

### Raft snapshot headroom

hashicorp/raft writes a new FSM snapshot completely before it reaps older
ones, so the snapshot footprint peaks at `retain + 1` full copies of the
queue state. On a 1 GiB volume a snapshot started just below 80% could still
hit `ENOSPC`. On Raft voters admission therefore uses an effective threshold:

```
effective = min(admissionMaxUsedFraction,
                1 - (max(E * (R + 1) - D, E) + reserve) / volume)
```

- `E` (snapshot estimate): per shard, the larger of the newest complete
  snapshot on disk and the live replicated state (Pebble's estimate of the
  `codeq/` range, a lower bound because sstables are compressed), summed over
  shards. The monitor refreshes it every `checkIntervalSeconds`; requests only
  read the cached value. A failed measurement keeps the last estimate.
- `R`: the snapshot retention in effect (below).
- `D`: bytes snapshots occupy now (retained plus in-progress). They are
  already counted as used, so they are credited; without the credit the
  retained copies would be counted twice and a drained queue could keep
  admission closed until the next snapshot. The credit never reduces the
  headroom below one full new copy `E`. With no snapshot on disk yet `D = 0`
  and the formula is exactly `1 - (E * (R + 1) + reserve) / volume`.
- `reserve`: the emergency reserve size (below), kept free at the peak.

The result is clamped to `[0, admissionMaxUsedFraction]`. Without Raft or with
an empty state it equals the configured threshold. A value of 0 means the
volume cannot hold the snapshot footprint: every new task is refused, the
closing log line says `reason=snapshot_headroom`, and the operator should
enlarge the volume or let the queue drain. Example, 1 GiB volume, retain 1,
no reserve: a 300 MiB snapshot lowers the threshold to 70.7%.

## Emergency reserve

While the volume is comfortably below the threshold the node writes
`codeq-reserve.ballast` (real zero blocks) into the data directory root. Its
size is `reserveBytes`, capped to 5% of the volume and rounded down to whole
MiB (51 MiB on a 1 GiB volume). When free space falls below the reserve size,
at runtime or at startup before Pebble opens, the reserve is deleted so Pebble
can replay its WAL, flush and compact without a manual purge. It is recreated
once usage plus the reserve stays below the effective admission threshold. Pebble and
older CodeQ releases ignore this file. After a rollback to a release without
this guard the file stays; deleting it is safe and frees its space.

## Memory sizing

The server reads the container memory limit (cgroup v2 `memory.max`, then v1
`memory.limit_in_bytes`, or `limitBytes`). It takes 15% of the limit for the
block cache (8–256 MiB) and 1/32 for a memtable (4–64 MiB), and divides both by
the number of Pebble shards; a shard never gets less than 8 MiB and 4 MiB.
Without a limit every shard gets 256 MiB and 64 MiB. It then sets the Go soft
memory limit to `goMemoryLimitFraction` of the container limit unless
`GOMEMLIMIT` is set explicitly. CodeQ builds with `CGO_ENABLED=0`, so Pebble's
buffers live on the Go heap and are covered by that limit. One shard at a
512 MiB limit: 76 MiB cache, 16 MiB memtables, ~358 MiB Go soft limit.

GKE Autopilot sets limit = request, so a small request becomes a small limit.
When the limit is too small for the shard count (below 128 MiB × shards
for derived sizes: 1/32 of the limit must give each shard a 4 MiB memtable,
and 15% must give it an 8 MiB cache), the per-shard floors
apply and Pebble takes more than the intended share of the limit. The server
still starts, logs a `WARN` naming `minSafeLimitBytes`, and sets
`codeq_memory_pebble_sizing_floored` to 1 and
`codeq_memory_pebble_min_safe_limit_bytes` to that minimum (0 when explicit
overrides cover both sizes, or when more than 16 shards cannot be split above
the floors at any limit). Raise the memory request. A lower `numShards` helps too,
but only with a new data directory: a server refuses to start on one that was
created with another number ([the data directory](upgrading.md#the-data-directory)).

## Raft retention

Each voter keeps `snapshotRetain` FSM snapshots (was 3) and `trailingLogs`
applied entries after a snapshot (was hashicorp's 10240). A follower that lags
further installs a snapshot.

`snapshotRetain` defaults to `0` = auto: **1** on data volumes of at most
1 GiB and **2** on larger volumes or when the size cannot be read. Each
retained snapshot is a full copy of the queue state; on a 1 GiB voter the
second copy is what pushes the snapshot cycle over the volume. Retain 1 never
deletes the only complete snapshot (the new one is published before the old
one is reaped), so the cost is losing the older fallback snapshot if the
newest is corrupted on disk. Snapshots are CRC-checked when they are read. A
voter that resumes from its store (below) does not read them; one that has to
restore its only snapshot and cannot fails to start. It then has to
[start with an empty data directory](#a-node-that-starts-with-an-empty-data-directory)
and gets the state from the leader, while the other voters keep their own
copies. Set an explicit value to override. The on-disk format is unchanged, so a
rollback simply resumes the older release's retention (3) and accumulates
snapshots again; nothing needs migrating.

The retention is also applied once at startup, **before Pebble opens**, on
every shard of a Raft node: complete snapshots beyond the retention are reaped
with hashicorp's own ordering (the newest always stays) and in-progress
`<term>-<index>-<msec>.tmp` directories left by a process that died while
writing a snapshot are deleted (hashicorp/raft never reaps those). A voter
filled under the older retention of 3, or by an abandoned snapshot, otherwise
cannot replay its WAL, so Raft would never run to reap them. The step holds the
Pebble directory lock (a store open in another process is left untouched),
logs `raft snapshot space reclaimed before open` with the freed bytes, and is
never fatal. It frees only snapshot copies; if the volume is still full the
store fails to open as before and needs more space.

## A node that starts with an empty data directory

A node of a cluster whose disk was replaced, or whose data directory you have
emptied, has forgotten which writes it had confirmed and whom it had voted for. A
write is acknowledged when two nodes of three have it. When these two are the leader
and the node that is empty now, and the leader fails before the node has the write
again, the third node can win the election with the vote of the empty one. The write
is then gone, although the client has its answer, and the old leader drops it too
when it comes back.

**So such a node is a new one, also under its old ID, and it finds that out by
itself.** A node with an empty data directory asks the others, at their addresses in
`raft.peerHTTPAddrs`, whether their cluster was there before. If one of them says so,
the node takes no part: it gives no vote, confirms no write and answers `503`, like a
node that is down. Its log has the command that adds it. [Replace a
node](cluster-operations.md#replace-a-node) has the steps: remove the old member and
add the node. It needs no restart for that and no other setting, and it votes again
when it has the state of every shard.

As long as nobody has said so and some of the others have not answered, the node waits
too, asks again every second, and names them in its log. So nothing is lost when all
nodes start at the same time after a power failure and one of them is empty.

What the node cannot find out:

- **Where the others are, when `raft.peerHTTPAddrs` does not say it.** The node then
  takes its old place and votes at once, with a warning in its log. Set the addresses
  on every node.
- **That a cluster at [version](upgrading.md#the-cluster-version) 0 was there before.**
  A cluster stays there while a node runs a release before v0.7.0, or has
  `raft.maxClusterVersion: 0`.
- **That only a part of its data is gone.** Always empty the whole data directory, and
  never that of a single shard.
- **That there was a cluster, when all nodes are empty**, after a wrong path on each of
  them, for example. The one with `raft.bootstrap` then forms a new cluster: all nodes
  are ready, and no task is there. [Without that setting](cluster-operations.md#start-a-new-cluster)
  they wait. Either way, stop all nodes, put the right directories back and start them,
  and the old cluster goes on.

In the first two cases start the empty node [with
`raft.join`](cluster-operations.md#add-a-node). It then waits to be added without
asking whether it has to.

The two commands need cluster version 3. When a node loses its data while you upgrade
from v0.7, [the upgrade guide](upgrading.md#a-node-that-loses-its-data-during-the-upgrade)
says how to go on.

## When an acknowledged write is on the disk

`fsyncOnCommit` in `persistenceConfig` decides whether a write waits for the
disk before it is acknowledged. Unset, it follows the mode:

- with Raft (`raft.enabled: true`) it is `true`;
- without Raft, with any number of shards, it is `false`.

Before v0.8.0 it was `false` with Raft too. `codeq-server --validate` prints the
value a configuration leads to. What a crash can take:

| What happens | Without Raft, by default | With Raft, by default | With Raft and `fsyncOnCommit: false` |
| --- | --- | --- | --- |
| The node is stopped (`SIGTERM`), also with a second signal or when its grace period is over | Nothing, unless the disk fails or is far behind | Nothing | Nothing |
| A node is killed (`kill -9`, a third signal while it stops, the OOM killer) or loses its power | The writes since the last sync | Nothing | Nothing. The leader sends the node what it lost |
| The same happens to a majority of a cluster at about the same time | | Nothing | The writes since the last sync |

The writes since the last sync are those of the last `syncIntervalMs`, or of ten
times what a sync takes on your disk if that is longer.

A node that is told to stop syncs all its stores before it closes the first one. Closing
them can take longer than the node has, and this way nothing is lost when it is killed
meanwhile. A disk that is far behind holds up the sync as well. The node waits for it
until two seconds after its grace period. If that is not enough, it ends with an error
that says [that the last writes can be lost](cluster-operations.md#stop-a-node).

### With `fsyncOnCommit: true`

Every write is on the disk before it is acknowledged, and waits for that. A crash
loses nothing that was acknowledged. There are no syncs in the background, so
`codeq_storage_sync_total` and `codeq_storage_sync_duration_seconds` stay empty.

In a cluster this covers all that Raft stores on a node: its log, its term, its
vote and the state. A write waits for three syncs, one after the other: of the
log on the leader, of the log on the followers that complete the majority, and of
the state on the leader. Writes that arrive while others wait go together, up to
128 per shard. So the disks decide how long a write takes, and a busy cluster pays
much less for each write than a quiet one
([figures](performance.md#a-cluster-with-and-without-the-syncs)).

- Every node needs it. A single one with `fsyncOnCommit: false` is enough for the
  cluster to lose acknowledged writes when a majority of its nodes crashes at
  once.
- Elections wait for the disk too, because a node stores its vote before it gives
  it. Keep `raft.heartbeatMS` and `raft.electionMS` (1000 each, unless you set
  them) far above the time a sync takes. With 50 a busy disk can be too slow to
  elect a leader.
- A node can fall behind when its disk syncs more slowly than the others commit,
  for example next to nodes that do not sync. It takes in at most 64 entries of the
  Raft log with each sync, and an entry holds the writes that went together. When
  the cluster then needs this node for a majority, writes wait until it has caught
  up. A node that was away catches up at the same pace.
- The syncs of a node with as many shards as processors, or more, can occupy all the
  threads that run its code. The server gives itself more threads then. In a container
  with a CPU limit it does not, and its log names a value to try
  ([several shards](performance.md#several-shards)).

### With `fsyncOnCommit: false`

A write is acknowledged first and a sync of the write-ahead log follows in the
background. The first write on a quiet server starts one at once. While writes go
on, a sync starts `syncIntervalMs` (default 100) after the one before it did, or
ten times as long after it as that one took, if that is longer. There is none
while there is nothing to sync, and no write waits for one.

The factor of ten leaves a slow disk its time: Pebble's flushes and compactions
have to be synced as well, and when they fall behind Pebble holds back every
write. The longer gap between two syncs counts in full when the power fails. When
only the process is killed, less is lost as a rule: on a busy server the log also
reaches the operating system without a sync, 32 KiB at a time, and stays there when
the process dies. Do not rely on that. When the disk or the processor cannot keep
up, the log waits in the memory of the process, and a kill can take megabytes of
it.

With several shards the syncs of all start together, and the slowest one decides
when the next ones do.

A cluster has a second risk in this mode, so with Raft the server logs a warning
when it starts (`event=codeq_raft_unsynced`). A node that is killed just after it
voted, and is back before that election is over, may vote a second time. Two
leaders of one term could then overwrite each other's writes. The background sync
covers the vote too, which makes this unlikely and does not rule it out.

`syncIntervalMs: 0` turns the background sync off. An acknowledged write then
stays in the memory of the process until about 32 KiB of later writes push it
out, or more when the disk or the processor cannot keep up. However long that
takes, a killed process takes the write along. This is what releases before v0.7.0
do. The server logs a warning at its start (`event=codeq_storage_unsynced`). A node
that is told to stop syncs its stores in this mode too.

`syncIntervalMs` is new in v0.7.0, and v0.6.x does not start with a configuration
that has it. Set it once every node runs v0.7.0, and remove it before you go back
to v0.6.x.

`codeq_storage_sync_duration_seconds` shows how long the disk takes for a sync in
the background. Above a tenth of `syncIntervalMs`, which is 10 ms with the
default, the disk decides how much a crash can take. A single slow sync counts
too: after one of 2 s the next starts 20 s after it did, and a power failure until
then takes what was written meanwhile. An alert on the slowest syncs shows this.

### When a sync fails

The server stops, in either mode. The write-ahead log does not recover from a
failed sync, and the server would go on to acknowledge writes that it has already
lost.

- A sync in the background: the server logs an error
  (`event=codeq_storage_sync_failed`, with the shard), counts it in
  `codeq_storage_sync_total{outcome="error"}` and exits with status 1. The process
  may be gone before its metrics are read again, so watch for the log line and for
  restarts.
- The sync of a write that waits for it: Pebble writes `fatal commit error` to the
  standard error and ends the process with status 1.
- The last sync of a node that is told to stop: it closes its stores, writes
  `the last writes can be lost` to the standard error and ends with status 1
  ([Stop a node](cluster-operations.md#stop-a-node)).

## Restart of a Raft voter

A voter resumes from what its Pebble store holds. With every write it applies,
the store records which log entry the write came from. After a restart the
voter skips the entries up to that one and does not restore its snapshot, so:

- reads on the node go on from the state the store held when the node stopped;
- a node that is elected right after its restart serves writes as soon as it
  has applied what was written while it was down.

With `fsyncOnCommit: false`, a voter that was killed or lost its power lacks the
writes [since its last sync](#when-an-acknowledged-write-is-on-the-disk). Its
store then holds everything before them, and the leader sends them again.

When the voter cannot rely on the record it applies its log again from the
newest snapshot, as releases before v0.6.0 did on every start. Its store goes
through older states then. So the node answers reads with `503`
`leader_unavailable` until it has everything again that its log held at the
start, and `GET /readyz` says `applying its log again`. If the node is elected,
writes wait for the same moment. This happens:

- on the first start after an upgrade from a release before v0.6.0;
- when another release, or this one without Raft, has opened the store since.
  Going back to an older release and coming forward again is safe for this
  reason;
- when the process was killed at its last start, in the moment in which it
  opened the store;
- when a snapshot from the leader had arrived and was not applied yet;
- when the log does not hold the recorded entry.

A voter that is stopped on the way goes on from there at its next start, and
answers no reads until it has come to the same entry. A voter needs a leader to
apply its log, so without one it answers none either.

The server log says what a start did: `raft voter resumed from its store`
(`event=codeq_raft_resumed`, with `appliedIndex`) or `raft voter applies its
log again from the newest snapshot` (`event=codeq_raft_replay`, with the
`reason`). The end of the second is `raft voter has applied its log again and
answers reads` (`event=codeq_raft_replayed`).

The record is local to the node. It is in no log entry and in no snapshot, so
nodes of different releases work together during a rolling upgrade.

With `fsyncOnCommit: false`, a crash of a majority of the nodes at once can take
writes the cluster had committed. A node that still has them and comes back
after the others have gone on follows the cluster: it logs `raft: the store
holds log entries up to N that the cluster has lost` and builds its state again
from its snapshot and the cluster's log. By default a cluster keeps every
acknowledged write through such a crash.

## Configuration

| YAML key | Env | Default |
| --- | --- | --- |
| `storage.admissionMaxUsedFraction` | `STORAGE_ADMISSION_MAX_USED_FRACTION` | `0.80` (in (0, 1]) |
| `storage.reserveBytes` | `STORAGE_RESERVE_BYTES` | `67108864`; `0` disables and removes the reserve |
| `storage.checkIntervalSeconds` | `STORAGE_CHECK_INTERVAL_SECONDS` | `5` |
| `memory.limitBytes` | `MEMORY_LIMIT_BYTES` | `0` = detect from cgroup |
| `memory.goMemoryLimitFraction` | `GO_MEMORY_LIMIT_FRACTION` | `0.70`; `GOMEMLIMIT` wins |
| `memory.pebbleCacheBytes` | `PEBBLE_CACHE_BYTES` | `0` = derived, per shard |
| `memory.pebbleMemTableBytes` | `PEBBLE_MEMTABLE_BYTES` | `0` = derived, per shard |
| `memory.pebbleL0StopWritesThreshold` | `PEBBLE_L0_STOP_WRITES_THRESHOLD` | `64` (unchanged) |
| `persistenceConfig.fsyncOnCommit` | in `PERSISTENCE_CONFIG` | `true` with `raft.enabled`, else `false` |
| `persistenceConfig.syncIntervalMs` | in `PERSISTENCE_CONFIG` | `100`; `0` turns the background sync off |
| `raft.snapshotRetain` | `RAFT_SNAPSHOT_RETAIN` | `0` = auto (1 on ≤ 1 GiB volumes, else 2) |
| `raft.trailingLogs` | `RAFT_TRAILING_LOGS` | `2048` |

Defaults are applied by the configuration loader. Malformed or out-of-range
values fail startup validation. A `Config` built in code without the loader
keeps the guard disabled.

## Metrics

`codeq_storage_data_dir_{total,free}_bytes`, `codeq_storage_data_dir_used_ratio`,
`codeq_storage_admission_threshold_ratio` (configured),
`codeq_storage_admission_effective_threshold_ratio` (applied, after snapshot headroom),
`codeq_storage_snapshot_estimate_bytes`, `codeq_storage_snapshot_disk_bytes`,
`codeq_raft_snapshot_retain`, `codeq_storage_admission_blocked`,
`codeq_storage_admission_refused_total`, `codeq_storage_stat_errors_total`,
`codeq_storage_reserve_bytes`, `codeq_storage_reserve_released_total`,
`codeq_storage_sync_total{outcome}`, `codeq_storage_sync_duration_seconds`,
`codeq_pebble_l0_files{shard}`, `codeq_pebble_l0_sublevels{shard}`,
`codeq_pebble_compaction_debt_bytes{shard}`, `codeq_pebble_disk_usage_bytes{shard}`,
`codeq_pebble_cache_capacity_bytes{shard}`, `codeq_pebble_memtable_bytes{shard}`,
`codeq_memory_container_limit_bytes`, `codeq_memory_go_limit_bytes`,
`codeq_memory_pebble_sizing_floored`, `codeq_memory_pebble_min_safe_limit_bytes`.
