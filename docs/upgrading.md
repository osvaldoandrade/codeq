# Upgrading a cluster

How to move a codeQ installation from one release to the next, what the
cluster version is, and until when you can go back. The design is
[ADR 0024](adr/0024-upgrade-contract.md). What changes in each release is in
[UPGRADING.md](../UPGRADING.md); read its sections first.

## The contract

- **Two adjacent minor releases work together in one cluster.** During a
  rolling upgrade a node of the new release runs next to nodes of the old one,
  as leader or as follower. Going from v0.7 to v0.9 means going through v0.8;
  a build that is too new for the cluster refuses to start.
- **You can go back to a release as long as the cluster version is not above
  the one that release has.** Until the version rises past it, the new release
  writes nothing into the replicated state that the old one cannot apply.
- **Once the cluster version has risen past the old release there is no way
  back** with the same data. A build that is too old for the cluster refuses to
  start instead of misreading it (from v0.7.0 on; see
  [Rolling back](#rolling-back)).

The contract holds between releases. A build of the main branch in between
carries no such promise, and neither does a release candidate of a version before
v1.0.0: start it on an empty data directory, and do not take that directory to the
release. From v1.0.0 on the contract holds for candidates as well: from the previous
minor release to a candidate, from there to the next one, and to the release.

CI holds each change to this: the job `upgrade` runs a three-node cluster
under load through an upgrade from the latest release, and through a rollback
([What is tested](#what-is-tested)).

## The cluster version

A cluster holds one replicated number, its cluster version. It says which
features every member can apply. A feature that writes records the previous
release does not know stays off until the cluster has reached the feature's
version.

Each minor release has one version, shared by all the features it introduces:
version 1 is what v0.6.x can apply (and v0.5.x), version 2 is v0.7.0, version 3
is v0.8.0, and so on. A cluster is at version 0 while one of its nodes runs a
release before v0.7.0, because that node cannot say what it supports.

| Version | Feature | What it is | Below its version |
|---|---|---|---|
| 1 | `topic-catalog` | Queue topics (`/v1/codeq/admin/topics`) in a Raft cluster | topic administration answers 503 |
| 1 | `schedule-catalog` | Recurring schedules (`/v1/codeq/admin/schedules`) in a Raft cluster | schedule administration answers 503 and no schedule fires |
| 2 | `finished-index` | The listings of finished tasks (`state=completed`, `failed` and `cancelled`) and the last attempts of a task (`attemptLog`, `claimedAt`, `finishedAt`) | the listings of finished tasks answer 503 and tasks keep no attempt log |
| 2 | `queue-state` | `pause`, `resume` and `purge` under `/v1/codeq/admin/queues/{command}` | pausing, resuming and purging a queue answers 503 |
| 2 | `schedules-v2` | Of [schedules](schedules.md): `jitterSeconds`, `catchUp`, `overlap`, the history, manual runs, Sunday as `7` and names of more than 63 characters | a manual run, and a schedule that uses a part new in v0.7.0, answer 503; no history is kept |
| 2 | `dispatch-limits` | [Dispatch limits](dispatch-limits.md): how much of a queue the workers get at once | tasks are dispatched without limits, and a topic with `maxDispatchPerSecond` answers 503 |
| 2 | `cancellation` | Canceling a task (`POST /v1/codeq/tasks/{id}/cancel`) | a cancel answers 503 |
| 2 | `queue-policy` | The policy of a topic applies to the tasks of its queue: attempts, retry, priorities, retention and the dead-letter topic | the policy of a topic is stored and not applied, except absolute expiry, and `retry` and `dlqRetentionSeconds` answer 503 |
| 2 | `concurrency-keys` | [Concurrency keys](dispatch-limits.md#tasks-that-share-a-key): how many tasks with the same key run at once, and their order | a create with a `concurrencyKey`, and a topic with `maxInFlightPerKey` or `ordered`, answer 503 |
| 3 | `audit-trail` | The [audit trail](audit.md) of administrative actions, `GET /v1/codeq/admin/audit` | administrative actions are in the log only, and the listing of the trail is empty |
| 3 | `schedule-reasons` | Why a slot created no task, in the [history](schedules.md#history) of the schedule: the outcome `refused` and `error` | the history of a schedule has a refused slot as `missed`, and no `error` |
| 3 | `cluster-members` | [The members of a running cluster](cluster-operations.md) (`/v1/codeq/admin/cluster`): adding and removing nodes and moving the leadership | listing and changing the members, and moving the leadership, answer 503 |
| 3 | `worker-names` | The header `X-Worker-Id`, with which [workers that share a token](security/scopes.md#working-on-tasks) name themselves over HTTP | the header `X-Worker-Id` has no effect: over HTTP a worker is the subject of its token |
| 3 | `cluster-backup` | A [backup](recovery.md) through any node (`POST /v1/codeq/admin/cluster/backup`) | the node that leads every shard takes a backup, as at every version, and the others answer 503 with its name |
| 4 | `worker-subscription-sweep` | What the [worker subscriptions](worker-subscriptions.md) of earlier releases have stored is deleted | what worker subscriptions have stored stays, because a node of v0.8.0 still uses it |
| 4 | `callback-outbox` | [Result callbacks](callbacks.md) are stored before they are sent, their body is an event, and an administrator can list and redeliver the ones that were given up | callbacks are kept in memory and have the body of v0.8, and `/v1/codeq/admin/callbacks` answers 503 |
| 4 | `topic-subscriptions` | [Subscriptions of a topic](subscriptions.md), so that several consumers get every message that is published to it | the subscriptions of a topic, and a publish to it, answer 503 |

The leader raises the version by itself, once every member of the Raft
configuration, voter or not, reports a build that supports a higher one. It
asks each member for `GET /version` at its address in `raft.peerHTTPAddrs`, or at
the one it was [added with](cluster-operations.md#the-addresses-of-the-nodes). A
member that does not answer, or has no address, holds the version where it is. The
version never goes down.

`GET /version` on any node shows where the cluster stands. It needs no token:

```json
{
  "version": "0.8.0", "commit": "…", "builtAt": "…", "goVersion": "…",
  "minClusterVersion": 0, "maxClusterVersion": 3, "clusterVersion": 2,
  "pinnedClusterVersion": 2, "clusterId": "…", "nodeId": "codeq-0", "empty": false
}
```

| Field | Meaning |
|---|---|
| `minClusterVersion`, `maxClusterVersion` | The cluster versions this build can run at |
| `clusterVersion` | The cluster version as this node knows it |
| `pinnedClusterVersion` | `raft.maxClusterVersion` of this node, when set |
| `clusterId` | The cluster this node belongs to; absent until the first raise |
| `nodeId` | `raft.selfId`; absent without Raft |
| `empty` | `true` on a node that holds nothing of a cluster: it starts for the first time, or it has [lost its data directory](storage-safety.md#a-node-that-starts-with-an-empty-data-directory); absent without Raft |
| `losses`, `stayed` | The nodes that the cluster has [gone on without](cluster-operations.md#when-the-quorum-is-lost-for-good) after it had lost its quorum for good, and those it went on with the last time; absent if that never happened |
| `workerStreamAddr`, `producerStreamAddr` | Where clients reach the [streams](../deploy/config/README.md#streams) of the node. A port alone goes with the host at which you reach the node. Absent while the listener is off |

## Rolling upgrade of a Raft cluster

1. Read [UPGRADING.md](../UPGRADING.md) from the release after yours up to the
   one you install, and check the configuration of each node with the new
   release: `codeq-server --validate` ([README](../README.md#configuration)). A
   setting that is gone would stop the node in step 4. So would, from v0.9.0 on,
   a Raft port without TLS on an address that other machines can reach: the
   check names `raft.allowInsecure`, and
   [the two ways out](security/transport.md#what-stays-plaintext). The other
   nodes go on while the first one does not start, and the old release still
   starts on it.
2. Check that every node names all of its peers in `raft.peerHTTPAddrs`
   (`RAFT_PEER_HTTP_ADDRS`), apart from those that `codeq cluster add` has added.
   Without the addresses the upgrade works, and the cluster version stays where it is.
3. Decide whether you want to be able to go back. If so, pin the cluster
   version on every node, together with the new release, at the version of the
   release you run now: its `maxClusterVersion` on `GET /version`, or `1` for a
   release before v0.7.0. Set the pin with the environment variable
   `RAFT_MAX_CLUSTER_VERSION`, which older releases ignore. The same setting in
   the configuration file, `raft.maxClusterVersion`, has to be deleted before
   you go back to v0.6.x: it refuses a file with a key it does not know. So
   does `syncIntervalMs` in `persistenceConfig`, which is new in v0.7.0 too.
4. Replace the nodes one at a time: stop one, start the new release on the
   same data directory, and wait until `GET /readyz` answers `200` before you
   go on. The order does not matter. While a node is down the other two keep
   the quorum.
   - A node of v0.8.0 or later
     [hands its work over](cluster-operations.md#stop-a-node) before it ends, at every
     cluster version, also to a node of an earlier release. Give it the time for that:
     what stops it must not kill it before `shutdown.gracePeriodSeconds` are over.
   - A node of v0.7.0 just ends. When it was the leader, writes pause for an election,
     which takes a second or two. The streams of its workers break, and a task whose
     result was not sent yet runs again when its lease is over.

   The new node is ready when it has [caught up](#when-a-new-node-does-not-catch-up)
   with the others. If the next one goes down before that, writes wait until it has.
5. When the last node runs the new release, the version rises within seconds,
   as far as the pin allows. Each node logs `cluster version raised` with the
   features that are on now.
6. If you pinned the version, remove the setting once you are satisfied with
   the release, and restart the nodes one at a time. The version rises when the
   last pinned node is gone. **From then on you cannot go back.**

With the [Helm chart](../helm/codeq/README.md#upgrades), `helm upgrade` is step 4:
it replaces one pod after the other and waits until each is ready. The addresses of
step 2 are there already, and the pin of step 3 goes into `extraEnv`.

A pin on a single node is enough to hold the whole cluster. It never lowers a
version: a pin below the version the cluster has reached is reported in the log
and has no effect.

### When a new node does not catch up

A node of v0.8.0 or later answers `503` on `/readyz` after its start until its store
has what the leader has, but for the last 1,000 entries of the log. The answer says
how far it is, and so does the log of the node, once a minute:

```
{"name":"replication","status":"failed","reason":"shard 2: 1240 entries behind"}
```

After a longer stop up to ten seconds can pass before the leader tries the node
again. Then the number has to get smaller. If it does not, the node cannot keep up
with the writes. In an upgrade from v0.7.0 that is most often the disk: by default
[the new nodes sync every write](storage-safety.md#when-an-acknowledged-write-is-on-the-disk)
and the old ones do not. There are three ways out:

- Wait until there is less to write. The other nodes serve in the meantime.
- Give the new nodes `"fsyncOnCommit": false` in `persistenceConfig`. They then write
  as v0.7.0 does, and the cluster is as safe as it was before. Later, when there is
  less to write, delete the setting and restart the nodes one at a time. The first of
  them has to keep up with others that do not sync, so under the same load you would
  get here again. If the load never goes down, set
  [`rateLimit.producer`](limits.md#rate-limits) together with `fsyncOnCommit: false`
  and delete both together: producers get `429 rate_limited` for what is over the
  limit until all nodes sync.
- Stop the next node all the same. No write is lost, but writes wait until the new
  node has caught up.

### When the version does not rise

The leader logs what it is waiting for, when that changes and every ten
minutes: `the cluster version cannot rise yet`, with one reason for each member.

| Reason | What to do |
|---|---|
| `… runs a build that supports cluster version N at most` | Upgrade that node |
| `… sets raft.maxClusterVersion to N` | Remove the pin when you want the version to rise |
| `… did not report its build: raft.peerHTTPAddrs has no address for …` | Add the address on every node |
| `… did not report its build: …` | The node is down or cannot be reached over HTTP from the leader. With an `https://` address the leader also has to trust its certificate ([the HTTP listeners of the nodes](security/transport.md#the-http-listeners-of-the-nodes)) |
| `… the address given for A, was answered by B` | The address leads to another node, such as a load balancer; give each node its own |
| `… belongs to another cluster, …` | That node runs on the volume of another cluster; see below |
| `… holds nothing of the cluster yet` | The cluster is new, and the node has not received anything of it. This passes within seconds. If it does not, the log of that node says why |

### A node that loses its data during the upgrade

A node of v0.8.0 or later that starts with an empty data directory [waits until you
have removed it from the cluster and added it
again](storage-safety.md#a-node-that-starts-with-an-empty-data-directory). The commands
for that need cluster version 3. So in an upgrade from v0.7:

1. Start the node with the new release and an empty data directory. It answers `503` on
   `GET /readyz`. Go on without waiting for it.
2. Upgrade the other nodes one at a time. In a cluster of three, writes stop while one
   of them restarts, because the empty node confirms none.
3. The version rises although that node waits. If you have pinned it, remove the pin
   first, on the empty node too.
4. [Remove the empty node and add it](cluster-operations.md#replace-a-node).

To keep the way back to v0.7, start the node with v0.7.0 and an empty data directory
instead. It takes its old place at once, so read [when that is
safe](https://github.com/osvaldoandrade/codeq/blob/v0.7.0/docs/storage-safety.md#a-node-that-starts-with-an-empty-data-directory)
first. v0.7.0 refuses a directory in which a newer release has asked the other nodes or
has waited to be added (`has data format 2`).

### The catalog protocol settings

`raft.topicCatalogProtocol` and `raft.scheduleCatalogProtocol` turned the two
catalogs on before the cluster version did. They still work in v0.9.0: a node that
sets one to `v1` has the catalog on at any cluster version. It logs a warning for
each, and `codeq-server --validate` names them too. v1.0.0 does not start with them, so
delete them once `clusterVersion` is 1 or above.

## A node without Raft

Stop the server and start the new release on the same data directory. There is
no other member to wait for, so the cluster version is the highest one the
build supports as soon as it has started. If you want to be able to go back,
set `RAFT_MAX_CLUSTER_VERSION` before the first start of the new release; it
holds back a node without Raft too.

A node that runs a release before v0.7.0 without `fsyncOnCommit` needs one more
step: before you stop it, stop the producers and workers that are connected to it
over gRPC. Such a release can end in a panic (`pebble: closed`) while they are
busy, and then lose the last writes it has acknowledged
([#786](https://github.com/osvaldoandrade/codeq/issues/786)). From v0.7.0 on a
stop finishes the requests in progress first, and from v0.8.0 on the workers on the
streams can [finish their tasks](cluster-operations.md#stop-a-node) too.

## Rolling back

**While the cluster version is not above the version of the old release**, go
back the way you came: stop one node, start the old release on the same data
directory, wait until it serves, go on with the next. The new release has added
a marker to each store and, from version 1 on, a record with the cluster
version; releases before v0.7.0 read neither. Going back to such a release, set
`raft.topicCatalogProtocol` and `raft.scheduleCatalogProtocol` to `v1` if you
use topics or schedules: it needs them. You can upgrade again later; the new
release then logs `data directory marked again`, because the old one did not
keep the marker.

**Once it is above it**, the replicated state can hold records the old release
does not know:

- A release from v0.7.0 on refuses to start and says so: `the cluster is at
  version 3 and this build supports 2 at most`. It also refuses to join such a
  cluster with an empty directory.
- A release before v0.7.0 does not know the cluster version and starts. **Do not
  do that**: it drops or misreads what it does not know, and a cluster led by
  it acts on the result. It hands out the tasks of a paused queue, for example,
  without a word about it.

The way back is then a copy from before the raise, and what happened since is lost.
Take it when every node runs the new release and the version is still pinned: stop
all nodes, copy the data directory of each, and start them again. When you put all
copies back, the cluster is the one from before the raise, and you can go back as
above. This works with every release.

A cluster with Raft can also be brought back from a [backup](recovery.md), which
needs no stop. It comes back as **one** node, because members are added from cluster
version 3 on, and v0.7.0 cannot add any. While the version is still pinned, take it
from the node that leads every shard: `codeq admin backup -o before-the-raise.tar`.
When several nodes lead, repeat it some seconds later: unless
`raft.keepLeadersTogether` is `false`,
[one of them leads every shard then](cluster-operations.md#one-leader-for-every-shard).
Restore the backup with the same release and the same pin, and go back with that node
once it has started.

If you cannot afford the loss, keep the pin until you are sure, and roll forward
after the raise.

## The data directory

From v0.7.0 on, every Pebble store in a data directory carries a marker:

```json
{"formatVersion": 1, "numShards": 4, "shardIndex": 2, "clusterId": "…", "createdBy": "0.7.0", "lastOpen": 57}
```

It belongs to the node and is never replicated: neither taking nor installing
a Raft snapshot changes it. A directory written by an earlier release is
adopted by the first start, with a line in the log (`data directory adopted`).
`lastOpen` is how a start sees that a release that does not know the marker
has opened the store in the meantime; the marker is then written again.

| `formatVersion` | Known to | What it is |
|---|---|---|
| 1 | v0.7.0 and later | The format of every directory that a server has created |
| 2 | v0.8.0 and later | A directory that [a restore](recovery.md) has written. The field `restored` names the cluster the backup was taken of, and is the only difference |
| 2, in the first store only | v0.8.0 and later | The directory of a node that holds nothing of a cluster and [asks the others](storage-safety.md#a-node-that-starts-with-an-empty-data-directory), that [waits to be added](cluster-operations.md#add-a-node), or that is being added |

Such a node puts the format back to 1 when it has the whole state, or has found out that
its cluster is new. An older release would take part in the cluster before that.

The node that forms a cluster with a restored directory puts the format back to 1
at that start: the state is in its Raft log then, and the directory is like any
other. A server without Raft keeps format 2, so it cannot go back to a release
before v0.8.0. Such a release would form a cluster with the directory whose other
nodes never get the restored tasks, and this is why it has to refuse it.

The server checks it at every start and refuses a directory it does not fit:

| Refusal | Cause | What to do |
|---|---|---|
| `created with numShards 4 and the configuration says 8` | `numShards` in `persistenceConfig` was changed | Set it back. The number of shards decides where each task is stored, so it is chosen before the first start; changing it for a directory that holds data needs an offline tool, which is planned after 1.0 |
| `is shard 1 and shard 0 belongs there` | A shard directory was renamed or mounted in the wrong place | Put each directory back |
| `belongs to cluster A and peer codeq-1 is cluster B` | The volume of another cluster is attached | Attach the right volume. If it is lost, [replace the node](cluster-operations.md#replace-a-node) |
| `has data format 2, written by codeQ …` | A later release wrote the store. The node [had started empty](#a-node-that-loses-its-data-during-the-upgrade) and was no member of a cluster yet, or its state is [from a backup](recovery.md) | Run a release that knows the format. Only if the node had started empty, you can empty its data directory instead: nothing is lost with it. If the cluster was there before, read [when the older release may start](#a-node-that-loses-its-data-during-the-upgrade) first |
| `holds a part of a backup only` | A restore into the directory was interrupted, or is still running | Run the same `codeq-server restore` command again |
| `holds the state of a backup, and a cluster has to begin with it` | A restored node starts with Raft and without `raft.bootstrap` | Set it on this node ([recovery](recovery.md#3-start-the-node)) |

Releases before v0.7.0 accepted a new `numShards`, and the stores that the new
number does not use stayed in the directory. The tasks in them have been out of
reach since:

- After a change between one shard and several, the server starts and logs the
  paths of the unused stores as a warning. Move them away once you do not need
  them.
- After a change to a lower number of shards, the first start of v0.7.0 refuses
  the directory, because it looks the same as one whose setting was changed a
  moment ago. If your server has been running with the lower number, do not
  raise it again: stop the server, move the stores above it (`shard2` and
  `shard3` when you went from 4 to 2) out of the data directory, and start.

The format of the Pebble files themselves does not change with a new binary
either. A release that needs a newer one raises it together with the cluster
version.

## What is tested

`make test-upgrade` builds the latest release and the current tree and runs a
three-node cluster of real processes with producers, workers and a schedule
([docs/resilience.md](resilience.md) describes the workload and the
invariants). CI runs it on every pull request, as the job `upgrade`:

- **Upgrade**: one new node and two old, two new and one old, each with an old
  node leading and then a new one; three new, then the raise. The audit trail
  stays empty until the raise and has records after it. In a cluster from before
  v0.7.0 the catalogs answer `503` until the raise.
- **Rollback**: every node goes to the new release with the version pinned, and
  back to the old release on the marked directories. A cluster from before
  v0.7.0 does this twice, pinned at `0` and at `1`. Then every node goes to the
  new release without the pin, up to the raise.
- **Back from the raise**: a backup is taken while the version is pinned, then the
  cluster is raised and all its nodes are lost. The backup is restored on one of
  them, which goes back to the old release and is upgraded again.
- **A lost disk**, when the old release is v0.7.0 or newer: a node starts empty with the
  new release while another one still runs the old one. The version rises although the
  node waits. With the old release the node waits as well, or ends when that release does
  not support the new version. v0.7.0 does not start. Then it is removed and added.
- **The way back without data**, when the old release is v0.7.0 or newer: a node starts
  empty with the new release, and once more while no other node answers. The old release
  says the same on its directory as the new one, or that it does not support the version
  of the cluster. v0.7.0 refuses the directory at the first of three stores and leaves the
  others as they are. This one has no workload.

Each of the others adds a schedule with `catchUp` once the cluster has the version that it asks
for. An ordered topic asks for one too. When the previous release is v0.7.0 or newer
the topic exists from the start, and the old and the new nodes work on it together. An
older release does not offer it, so it comes after the raise.

After each of those runs no acknowledged task may be lost, no task finished under a
valid lease may be delivered again, the concurrency keys must have held their
limits and their order, tasks must have been delivered in every phase, and all
nodes must hold the same state. What happened between the backup and the loss is
gone, as after every restore.

The previous release is the newest `v*` tag before the checked-out commit. A tag
on the commit itself does not count, and neither does a release candidate. To
test an upgrade from another one:
`make test-upgrade CHAOS_ARGS='-chaos.previous=v0.6.0'`.

`make test-helm`, the job `helm-e2e`, takes the same step in Kubernetes. It installs a
cluster with the chart and the image that the previous release has published, as the
README of that chart says, and upgrades it to the current tree with
[`helm upgrade`](../helm/codeq/README.md#upgrades), while producers and workers go on.
Afterwards no acknowledged task may be lost, and every node runs the current tree and
reports its highest cluster version. Another release goes into
`HELM_ARGS='-chart.previous=v0.8.0'`; v0.8.0 is the first one whose chart installs a
cluster.

## For contributors

A change that writes a record, a key or a field that the previous release does
not know is a feature of the cluster version of the release in progress.
Declare it with one line in `internal/core/clusterversion/features.go`, ask the
gate before the write, add its row to the table above, and say in the changelog
fragment what the raise turns on. The package documentation says what a feature
does below its version and how to test it there.

A new field of a record that both releases have needs the gate as well. The
`metadata` and the trace of a task are the one exception: an older leader drops
them when it writes the task again, and nothing else of the task is lost, so
the changelog only tells operators to send `metadata` once every node runs
v0.7.0. Another exception needs the same argument: what the older release does
with the field, and why that harms nobody.
