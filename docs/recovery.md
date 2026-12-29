# Backup and recovery

A backup is one file with everything a cluster stores. codeQ writes it while the
cluster serves tasks, and makes a new cluster from it when the old one is gone.

- [What to do when nodes are gone](#what-to-do-when-nodes-are-gone)
- [Take a backup](#take-a-backup), [what it holds](#what-a-backup-holds) and
  [how to protect it](#protect-the-backup)
- [Restore](#restore) and [what comes back](#what-comes-back)
- [From a single node to a cluster, and back](#from-a-single-node-to-a-cluster-and-back)
- [In Kubernetes](#in-kubernetes) and [with Docker](#with-docker)
- [When a command refuses](#when-a-command-refuses)

## What to do when nodes are gone

A cluster needs a majority of its nodes, its quorum: two of three, three of five.

| What has happened | What to do |
|---|---|
| Some nodes are gone, and the others are a majority | No backup is needed. The cluster goes on. [Replace the nodes](cluster-operations.md#replace-a-node) one at a time. |
| The majority is down, and its disks are there | Start the nodes again. The cluster goes on by itself, and nothing is lost. |
| The majority has lost its disks, and at least one node is left | [Go on with a node that is left](cluster-operations.md#when-the-quorum-is-lost-for-good). It has nearly always more than the last backup. |
| Every node has lost its disk | [Restore](#restore) the last backup. |
| Somebody has deleted or purged what is still needed | [Restore](#restore) the last backup into a second cluster, on machines of its own. See [below](#try-a-restore) for what it must not reach. |

A single node without Raft has no other node to go on with: when its disk is lost,
restore the last backup.

There is no recovery to a point in time. Everything since the last backup is lost,
so how often you take one decides how much that can be.

## Take a backup

```bash
export CODEQ_BASE_URL=http://codeq-0.internal:8080
export CODEQ_PRODUCER_TOKEN=...   # with the scope codeq:operator
codeq admin backup -o codeq-2026-12-25.tar
```

```
backup           codeq-2026-12-25.tar
taken            2026-12-25T21:00:03Z
cluster          0b0f3a52-6d0b-4b37-9c4e-2f1f6f0d3c11
cluster version  3
written by       codeq 0.8.0 (3f1c2ab)
shards           4
state            12.4 GiB
The backup is whole. It holds payloads, results and webhook URLs, and it is not encrypted: protect it like the data directory.
```

The command checks the file after it has arrived, and gives it its name only then.
It creates the file for its owner alone, and replaces one that is there only with
`--force`. It exits with a status other than 0 when the backup did not arrive
whole. `codeq admin backup --verify <file>` checks a file again later, without a
server: that every part is there, and that no byte has changed.

The backup is not compressed, and payloads often shrink to a fraction. `-o -`
writes it to the standard output, checks it on the way and says on the standard
error what it holds:

```bash
set -o pipefail
codeq admin backup -o - | zstd > codeq-2026-12-25.tar.zst
```

`pipefail` matters: without it the shell reports the status of `zstd`, which knows
nothing of a backup that ended early.

Without the command it is one request,
`POST /v1/codeq/admin/cluster/backup`, and the answer is the file. Check it with
`--verify` before you rely on it: an answer that was cut off has the status `200`
too.

### What it costs

- **The nodes go on.** A backup takes no lock that a task needs. It reads the
  store once, from one node, as fast as you read the answer.
- **Disk.** Until the backup has ended, the store keeps what was there when it
  began. What is deleted or replaced meanwhile takes up space as long as that. So
  the node ends a backup whose client has read nothing for a minute, refuses one
  while its data volume is above the
  [admission threshold](storage-safety.md#data-volume-admission-storage_capacity),
  and ends the one that is running when that happens.
- **Memory.** The node holds a few MiB of the backup at a time, however large the
  store is. Its cache of the store fills up while it reads, within the memory limit.
- **One at a time.** A second request to a node is answered `409` with the code
  `backup_in_progress`.
- **A stop does not wait for it.** A node that is stopped ends the backup that it
  sends, or passes on from the leader. The command then fails and leaves no file:
  repeat it.

An example, measured on 28 December 2026 on a runner of GitHub Actions with 4
processors and 16 GB of memory: one node with a memory limit of 1 GiB, 1.3 GiB of
state, and 1,000 tasks per second.

| The backup is read | It takes | p99 of a create | Memory of the node |
|---|---|---|---|
| Not at all, there is none | | 0.6 ms | 200 MiB |
| At 50 MiB/s | 26 s | 0.6 ms | 340 MiB |
| As fast as it comes, 430 to 510 MiB/s | 3 s | 1.5 ms | 500 MiB |

A node that already has as many tasks as it can take does about a fifth fewer while
a backup is read as fast as it comes. In a cluster of three nodes, where a create
takes longer anyway, its p99 rose from about 10 to 15 ms.

### Which node takes it

Every node takes the request and passes it on to the leader. (While a cluster is
being [upgraded](upgrading.md) from v0.7.0 it does not yet: ask the leader. The
answer of any other node has its name.)

One node has to lead every shard for a backup, and
[the nodes see to that](cluster-operations.md#one-leader-for-every-shard) some seconds
after an election. Until then the answer is `409` with the code `leadership_split` and
the name of each leader: repeat the request. With `raft.keepLeadersTogether: false` the
leaders stay apart, so [move the leadership](cluster-operations.md#move-the-leadership)
to one of them first:

```bash
codeq cluster transfer codeq-0
```

Ask a node directly. A proxy in between may hold back an answer of many gigabytes,
or cut it off after a time of its own.

The log of the node says when a backup starts, who has asked for it, and how it
ends: `event=codeq_backup_started`, `codeq_backup_sent` or `codeq_backup_failed`
with the reason.

## What a backup holds

Everything the cluster stores: tasks in every state with their payloads, results,
attempts and metadata, callbacks that have not arrived, topics, schedules with their
history, pauses, idempotency and deduplication keys, and the audit trail.

- Every write that was acknowledged before the request is in it.
- Each shard is captured in one moment, and the shards one right after the other.
  A task is always whole. Two tasks that were created during those milliseconds may
  not both be in it. If they are of one [message](subscriptions.md), publish the message
  again with its `messageId`: the subscription without a task gets it then.
- It holds nothing that belongs to a node: no configuration, no tokens, no Raft
  log, and no artifacts, which are files next to the store (`localArtifactsDir`).

The file is a tar archive. `manifest.json`, its last entry, says which cluster it
is of, which release has written it and when, and has the SHA-256 of every shard.

## Protect the backup

A backup is not encrypted, and it holds in plain text what your users have sent:
payloads, results, and the URLs of webhooks with any credentials in them. It also
holds who changed what in the audit trail. Whoever can read the file can read all of
that, of every tenant.

- Protect it, and every copy of it, like the data directories of the nodes.
- Encrypt it before it leaves the machine:

  ```bash
  codeq admin backup -o - | age --recipients-file ops.pub > codeq.tar.age
  ```

- Give the scope `codeq:operator` only to those who may see all of it. A token with
  `codeq:admin` cannot take a backup.
- Delete old backups. What a tenant has deleted since is still in them.

## Restore

`codeq-server restore` writes the data directory of **one** node. The node that
starts with it is a new cluster, and the others are added to it: they get
everything from the first one.

### 1. Stop what is left of the old cluster

Stop every old node and keep its data directory until you are done. As long as the
old ones run, workers may get tasks from both clusters.

The nodes of the old cluster have the names and addresses of the new ones, and the
two do not mix even so. Each cluster has an ID of its own, and a node does not start
when it finds only the other cluster at the addresses it knows. An old node that
comes back later with its machine is refused by the restored one, and by those that
were added to it.

### 2. Write the data directory

On one machine, as the user the server runs as:

```bash
codeq-server restore --from codeq-2026-12-25.tar --data-dir /var/lib/codeq/pebble
```

```
checking codeq-2026-12-25.tar
writing shard 1 of 4
writing shard 2 of 4
writing shard 3 of 4
writing shard 4 of 4
restored the backup of 2026-12-25T21:00:03Z into /var/lib/codeq/pebble
  cluster           5d1c0f5e-…, a new one; the backup is of cluster 0b0f3a52-…
  cluster version   3
  shards            4, and persistenceConfig.numShards has to say the same
Start one node with this directory. To form a cluster, set raft.bootstrap to true
on this node and on no other. Start the others with empty directories and raft.join,
and add them with codeq cluster add.
```

- `--data-dir` is `path` in `persistenceConfig` of the node. It has to be empty or
  missing.
- The command needs no server and no configuration. It checks the whole backup
  before it writes anything.
- When it is interrupted, run it again. It begins anew, and no server starts with
  the half that is there.
- On the machine of the [example](#what-it-costs) it wrote the 1.3 GiB in 8 seconds,
  and the directory was 1.4 times as large as the state.
- Do not run it on a second node. Each run makes a cluster of its own, and the two
  would refuse each other.

### 3. Start the node

A server without Raft starts with the directory as it is. Set `numShards` to the
number that the command has printed.

For a cluster, the configuration of this node needs three things:

```yaml
raft:
  enabled: true
  selfId: codeq-0
  bootstrap: true        # on this node, and on no other
  muxEnabled: true
  bindAddr: 0.0.0.0:7000
  peers:
    codeq-0: codeq-0.internal:7000   # the address the others will reach it at
```

The port of Raft needs what it has on every node of a cluster: certificates
(`tls.raft`), or `raft.allowInsecure: true` where something else protects it.
[Without one of them](security/transport.md#what-stays-plaintext) the server does
not start on an address like this one.

This node forms the cluster alone, whatever else `raft.peers` names. It serves
tasks as soon as it leads. The first start writes the state once more, as the
snapshot that the other nodes will get. This takes about as long as the restore,
and as much room on the disk as the state (`state` in the output of
`codeq admin backup`): in the example 7 seconds, and the directory had twice the
size of the state then. The node answers no request before that is done, so give a
startup probe the time. When the start is interrupted, the next one begins again.

The log then has a line for each shard: `the state of a backup is the beginning of
a new cluster` (`event=codeq_raft_formed_from_backup`).

### 4. Add the other nodes

Until a second and a third node are there, the cluster depends on the first one, as
a single node does. Start each of them with an empty data directory, without
`raft.bootstrap` and with `raft.join`, the HTTP address of the restored node, and
[add it](cluster-operations.md#add-a-node):

```bash
codeq cluster add codeq-1 --raft-addr codeq-1.internal:7000 --http-addr http://codeq-1.internal:8080
```

### Try a restore

A backup that was never restored is a hope. Restore one from time to time into a
directory of its own, and start a server with it.

That server is a copy of the real one, and it behaves like it. Its schedules fire,
and it sends the [callbacks](callbacks.md) that the backup owes and those of the tasks
that end. Start it where it reaches neither your workers nor your receivers.

## What comes back

The new cluster has everything as it was at the moment of the backup. Time has gone
on since:

| | After the restore |
|---|---|
| Tasks that were waiting | Wait again, in their old order. A delayed task becomes ready at its time, or at once when that has passed. |
| Tasks that were in progress | Are delivered again when their lease ends, as after the loss of a worker. That counts as an attempt. A worker that still holds a valid lease can send its result. |
| Tasks that finished after the backup | **Run again.** The new cluster does not know that they were done. |
| Tasks that were created after the backup | Are gone. A producer that repeats the whole request, with its `idempotencyKey` or `taskId`, creates the task again, and gets the old one if it is there. |
| Finished tasks and results | Are there until their retention ends. It counts from the end of the task, so some go soon after the start. |
| [Callbacks](callbacks.md) that had not arrived | Are sent, also the ones that have arrived since the backup. Those have the same `id` again. The end of a task that runs again has another one. |
| Tasks with an [absolute deadline](absolute-expiry.md) that has passed | Are gone. |
| Paused queues | **Stay paused.** Resume them when you are ready. |
| Schedules | Go on. What happens to the slots that were missed is up to [`catchUp`](schedules.md#missed-slots): by default the first one fires. A slot that fired at the moment of the backup does not fire twice. |
| Topics, keys, audit trail | Are as they were. |
| The cluster version | Is as it was, and rises [by itself](upgrading.md#the-cluster-version) when every node supports a higher one. |
| The ID and the members of the cluster | Are new. The log names the cluster the backup was taken of. |

Delivery is at least once, and a restore shows why a worker has to cope with a task
that it has done before.

## From a single node to a cluster, and back

A backup does not know how many nodes the cluster has that it is restored into. So
it is also the way from a server without Raft to a cluster:

1. Stop the producers, or let them wait: what is created after the backup stays
   behind.
2. Take a backup of the single node, and stop it.
3. [Restore](#restore) it into an empty directory, start that node with Raft and
   `raft.bootstrap`, and add the others.

The way back from a cluster to a single node is the same, without the last part.
The number of shards stays what it was. For a release of the Helm chart, its
[README](../helm/codeq/README.md#from-a-single-node-to-a-cluster) has the commands.

Turning Raft on in the configuration of a node that already has tasks is not a
way: the nodes that are added would not get them.

## In Kubernetes

The whole way, for a release called `codeq` of the [chart](../helm/codeq/README.md)
with three nodes, in the namespace `codeq`. A pod writes the volume of the first
node, and the chart goes on with it.

1. Uninstall the release. Its claims stay. Delete them once you have a copy of what
   you may still need: the restore needs an empty one, and so do the nodes that are
   added.

   ```bash
   helm uninstall codeq --wait
   kubectl delete pvc pebble-codeq-0 pebble-codeq-1 pebble-codeq-2
   ```

2. Write this to `codeq-restore.yaml`. The claim gets the size and the storage class
   of your values, and the image is the one of the release you install.

   ```yaml
   apiVersion: v1
   kind: PersistentVolumeClaim
   metadata:
     name: pebble-codeq-0
     labels: {app.kubernetes.io/instance: codeq}
   spec:
     accessModes: [ReadWriteOnce]
     resources: {requests: {storage: 20Gi}}
   ---
   apiVersion: v1
   kind: Pod
   metadata:
     name: codeq-restore
   spec:
     restartPolicy: OnFailure
     securityContext: {runAsNonRoot: true, runAsUser: 65532, runAsGroup: 65532, fsGroup: 65532}
     initContainers:
       - name: receive
         image: busybox:1.37
         command: [sh, -c, "until [ -e /backup/complete ]; do sleep 1; done"]
         volumeMounts:
           - {name: backup, mountPath: /backup}
     containers:
       - name: restore
         image: ghcr.io/osvaldoandrade/codeq-service:x.y.z
         args: [restore, --from, /backup/codeq.tar, --data-dir, /var/lib/codeq/pebble]
         volumeMounts:
           - {name: backup, mountPath: /backup}
           - {name: pebble, mountPath: /var/lib/codeq/pebble}
     volumes:
       - name: backup
         emptyDir: {}
       - name: pebble
         persistentVolumeClaim: {claimName: pebble-codeq-0}
   ```

   The container `receive` waits for you to copy the backup. One that downloads it, or
   a volume that has it already, does as well.

3. Restore. When the fifth command does not end, `kubectl logs codeq-restore` says
   why.

   ```bash
   kubectl apply -f codeq-restore.yaml
   kubectl wait pod/codeq-restore --for=jsonpath='{.status.initContainerStatuses[0].state.running}' --timeout=5m
   kubectl cp codeq.tar codeq-restore:/backup/codeq.tar --container receive
   kubectl exec codeq-restore --container receive -- touch /backup/complete
   kubectl wait pod/codeq-restore --for=jsonpath='{.status.phase}'=Succeeded --timeout=1h
   kubectl logs codeq-restore
   kubectl delete pod codeq-restore
   ```

4. Install the release again, without `--wait`. The chart takes care of what the last
   lines of the restore ask for: `codeq-0` forms the cluster alone and serves, and the
   others wait to be added.

   ```bash
   helm install codeq oci://ghcr.io/osvaldoandrade/charts/codeq --version x.y.z -f my-values.yaml
   kubectl wait pod/codeq-0 --for=create --timeout=1m
   kubectl wait pod/codeq-0 --for=condition=Ready --timeout=10m
   ```

   The first start writes the state once more: when that needs longer than
   `startupTimeoutSeconds`, 10 minutes, Kubernetes ends it and it begins again, so raise
   the value for a large state.

5. Look at the members of the cluster. There has to be one, `codeq-0`. Three mean that
   the release did not find the volume and formed a cluster without your tasks: the
   backup is as it was, so begin again with step 1.

   ```bash
   kubectl port-forward service/codeq 8080:80 &
   export CODEQ_BASE_URL=http://localhost:8080 CODEQ_PRODUCER_TOKEN=...
   codeq cluster members
   ```

6. Add the others. With a certificate for the HTTP listener the second address begins
   with `https://`.

   ```bash
   codeq cluster add codeq-1 --raft-addr codeq-1.codeq-headless.codeq.svc:7000 --http-addr http://codeq-1.codeq-headless.codeq.svc:8080
   codeq cluster add codeq-2 --raft-addr codeq-2.codeq-headless.codeq.svc:7000 --http-addr http://codeq-2.codeq-headless.codeq.svc:8080
   ```

Do not restore in an init container of the StatefulSet. It runs again whenever the
pod is replaced, finds a directory that is not empty, and keeps the pod from
starting.

## With Docker

The image runs the command too. This restores into a new volume and then serves it:

```bash
docker run --rm -v "$PWD:/backup:ro" -v codeq-restored:/var/lib/codeq/pebble \
  ghcr.io/osvaldoandrade/codeq-service:x.y.z \
  restore --from /backup/codeq-2026-12-25.tar --data-dir /var/lib/codeq/pebble
```

The user of the image, 65532, has to be able to read the backup, and
`codeq admin backup` creates it for its owner alone. Give that user a copy:
`sudo install -o 65532 -m 0400 codeq-2026-12-25.tar /srv/restore/`.

## When a command refuses

| It says | What to do |
|---|---|
| `one node has to lead every shard` (`leadership_split`) | Repeat it some seconds later. With `raft.keepLeadersTogether: false`, move the leadership with `codeq cluster transfer` first. |
| `the data volume is above its admission threshold` (`storage_capacity`) | Make room, or enlarge the volume. To back up a full node as it is, stop it and copy its data directory. |
| `the connection has ended before the backup` | Look for `codeq_backup_failed` in the log of the node. If there is nothing, look at what lies between. |
| `the backup is incomplete`, `the backup is damaged` | The file cannot be restored. Use another copy or an earlier backup. |
| `this is not a backup of codeQ` | The file is something else, or is still compressed or encrypted. |
| `directory … is not empty` | Restore into an empty directory. Move away what is there; the command never deletes it. |
| `this build cannot run what the backup holds` | Restore with the release it names, and upgrade from there ([one minor release at a time](upgrading.md#the-contract)). |
| At the start: `holds a part of a backup only` | The restore was interrupted. Run it again. |
| At the start: `created with numShards 4 and the configuration says 1` | Set `numShards` to the number of the backup. |
| At the start: `holds the state of a backup, and a cluster has to begin with it` | Set `raft.bootstrap` on this node. If it is not the first node of the cluster, it needs an empty directory instead. |
