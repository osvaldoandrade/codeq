# Moving to another release

A build of codeQ reads and writes one format of data. The format has a number, and
every data directory carries the number it was written with. Whether an installation
can move to another release depends on that number alone: with the same number the
new build takes over the data directories, and with another number it starts with
empty ones. Nothing is converted, in either direction.

The changelog of a release says whether it has changed the number.

## The data format

| Where | What it shows |
|---|---|
| `GET /version`, `codeq version --server` | `dataFormatVersion`: the format that the build of that node reads and writes |
| The log of a server, when it starts | The line `data directory`, with `formatVersion` |
| `codeq admin backup` | `data format`: the format of the data in the backup |
| The marker of a store | `formatVersion`: the format of that store |

`GET /version` also has `formed`, which is true once the cluster of the node has
[its ID](cluster-operations.md#the-id-of-the-cluster). The answer leaves it out while
it is false: in a new cluster, until the leader has heard from every member.

Every Pebble store of a data directory has a marker. It belongs to the node and is
never replicated: neither taking nor installing a Raft snapshot changes it.

```json
{"formatVersion": 3, "numShards": 4, "shardIndex": 2, "clusterId": "…", "createdBy": "1.0.0"}
```

The number covers the records and keys of the stores, the commands that the nodes
of a cluster replicate, the layout of the directory, and what the nodes say to each
other. The nodes of a cluster run builds with the same number:

- Every connection between two nodes for Raft begins with the number of each. A
  node ends a connection that names another number, or none, before it reads or
  sends a request on it. So a build of another data format gets nothing of the
  cluster and gives it nothing: no entry, no snapshot, no vote and no heartbeat. Each
  of the two logs it once for every peer, with both numbers
  (`event=codeq_raft_data_format_refused`). A build from before v1.0.0, which knows
  no such number, logs `unknown rpc type 192` for every attempt of a node of this
  build instead.
- A node with another number is not added
  ([Add a node](cluster-operations.md#add-a-node)), and a node that is to join a
  cluster of another number stops at its start. These two say why before the
  connections do.

## The same data format

Replace the build node after node, as for a restart:

1. Check the configuration of each node with the new build:
   `codeq-server --validate` ([README](../README.md#configuration)).
2. Stop one node, start the new build on the same data directory, and wait until
   `GET /readyz` answers `200`. A node
   [hands its work over](cluster-operations.md#stop-a-node) before it ends. Give it
   the time for that: what stops it must not kill it before
   `shutdown.gracePeriodSeconds` are over.
3. Go on with the next node. The order does not matter. While a node is down the
   others keep the quorum.

With the [Helm chart](../helm/codeq/README.md#upgrades), `helm upgrade` does steps 2
and 3: it replaces one pod after the other and waits until each is ready.

A server without Raft is stopped and started with the new build.

### When a node does not catch up

After its start a node answers `503` on `/readyz` until its store has what the
leader has, but for the last 1,000 entries of the log. The answer says how far it
is, and so does the log of the node, once a minute:

```
{"name":"replication","status":"failed","reason":"shard 2: 1240 entries behind"}
```

After a longer stop up to ten seconds can pass before the leader tries the node
again. Then the number has to get smaller. If it does not, the node cannot keep up
with the writes. There are two ways out:

- Wait until there is less to write. The other nodes serve in the meantime.
- Stop the next node all the same. No write is lost, but writes wait until the
  node has caught up.

## Another data format

The new build opens no data directory of the old one, and the old build opens none
of the new one. The server says so at its start and changes nothing:

```
the store in /var/lib/codeq has data format 1, written by codeQ 0.9.0, and this build
reads and writes data format 3 only. Nothing is converted: run the release that wrote
the directory, or start this build with an empty data directory (docs/upgrading.md)
```

A store that holds data and no marker is refused in the same way
(`holds data and no marker that names its data format`).

Moving to such a release is a new installation:

1. Let the workers finish what the old installation holds, or decide to leave it
   there.
2. Install the new release with empty data directories, as
   [a new cluster](cluster-operations.md).
3. Create the topics and the schedules again, and point the producers and the
   workers to the new installation.

A backup carries the number of its data, and `codeq-server restore` refuses a
backup with another number than its own
(`the backup holds data format 1 … and this build reads and writes data format 3 only`).
Restore it with the release that wrote it.

## The data directory

The server reads the markers at every start and refuses a directory that does not
fit:

| Refusal | Cause | What to do |
|---|---|---|
| `has data format 1, written by codeQ …, and this build reads and writes data format 3 only` | Another release wrote the store | Run that release, or start with an empty data directory ([another data format](#another-data-format)) |
| `holds data and no marker that names its data format` | The same, or the store was not written by a server | The same |
| `created with numShards 4 and the configuration says 8` | `numShards` in `persistenceConfig` was changed | Set it back. The number of shards decides where each task is stored, so it is chosen before the first start; changing it for a directory that holds data needs an offline tool, which codeQ does not have |
| `is shard 1 and shard 0 belongs there` | A shard directory was renamed or mounted in the wrong place | Put each directory back |
| `belongs to cluster A and peer codeq-1 is cluster B` | The volume of another cluster is attached | Attach the right volume. If it is lost, [replace the node](cluster-operations.md#replace-a-node) |
| `holds a part of a backup only` | A restore into the directory was interrupted, or is still running | Run the same `codeq-server restore` command again |
| `holds the state of a backup, and a cluster has to begin with it` | A restored node starts with Raft and without `raft.bootstrap` | Set it on this node ([recovery](recovery.md#3-start-the-node)) |

A store that `numShards` does not use and that holds nothing does not keep the
server from starting. The log names it as a warning; move it away.
