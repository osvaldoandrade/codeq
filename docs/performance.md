# Performance

What the benchmarks in this repository measure, their figures, and how to take
them on your own machine. The figures depend on the processors and, for a cluster,
on the disks.

- [What the benchmarks do](#what-the-benchmarks-do)
- [A cluster with and without the syncs](#a-cluster-with-and-without-the-syncs)
- [A node that was away](#a-node-that-was-away)
- [Several shards](#several-shards)
- [IDs that begin with the time](#ids-that-begin-with-the-time)
- [How to repeat it](#how-to-repeat-it)

## What the benchmarks do

A benchmark runs its nodes, its producers and its workers in one process, and they
talk over loopback. Its figure is the number of tasks per second that were created,
claimed and completed, with one task per request and a payload of a few bytes.

| Benchmark | Nodes | Load |
| --- | --- | --- |
| `TestProfile_FullCycle` in `internal/bench` | 1 | gRPC, 32 producers and 128 worker slots. It also records profiles, which slows it down |
| `TestRaftBench_GRPC` in `internal/bootstrap/server` | 3 | gRPC, 128 producers and 384 worker slots |
| `TestRaftBench_SmartRouting` in `internal/bootstrap/server` | 3 | HTTP, 32 clients that send one request at a time |

The loads differ, so a figure over gRPC and one over HTTP do not compare the two
protocols. What TLS costs a cluster has
[a benchmark of its own](security/transport.md#what-it-costs).

## A cluster with and without the syncs

A write to a cluster waits for the disks by default (`fsyncOnCommit: true`), and a
write to a single node does not
([storage safety](storage-safety.md#when-an-acknowledged-write-is-on-the-disk)).
Three nodes with one shard, in tasks per second:

| Disk | A sync takes | gRPC, `false` | gRPC, `true` | HTTP, `false` | HTTP, `true` |
| --- | --- | --- | --- | --- | --- |
| The machine's own | 0.4 to 1 ms | 8,800 | 9,000 (103%) | 4,200 | 2,000 (48%) |
| 0.3 ms for every write | 1 to 1.6 ms | 12,300 | 8,000 (65%) | 4,300 | 1,200 (28%) |
| 1 ms for every write | 3.1 to 4.3 ms | 12,100 | 4,100 (34%) | 4,300 | 450 (10%) |

A single node did 19,400 tasks per second over gRPC on the same machine, with
`fsyncOnCommit: false`.

Each figure is the median of three runs of v0.9.0 on 2026-12-29 on a GitHub-hosted
runner of the type `ubuntu-latest`, with 4 virtual processors (Intel Xeon Platinum
8573C) and 16 GB of memory. The two slower disks are in memory and take a set time
for every read and write, with ext4 on them. The time of a sync is that of the middle
half of the syncs under these loads: a quarter of them were faster, and a quarter
slower.

Other runners on the same day, with their own disks:

| Processor | Single node | gRPC, `false` | gRPC, `true` | HTTP, `false` | HTTP, `true` |
| --- | --- | --- | --- | --- | --- |
| Intel Xeon Platinum 8573C | 19,400 | 8,400 | 7,500 (89%) | 4,300 | 1,900 (46%) |
| AMD EPYC 7763 | 16,300 | 9,600 | 8,900 (93%) | 3,200 | 1,900 (60%) |
| AMD EPYC 7763 | 16,200 | 9,300 | 9,000 (96%) | 3,300 | 1,900 (59%) |
| AMD EPYC 9V74 | 22,300 | 8,800 | 9,000 (102%) | 4,900 | 2,000 (41%) |
| AMD EPYC 9V74 | 21,900 | 9,200 | 6,700 (73%) | 4,700 | 1,200 (27%) |

The processor decides what a single node does, and what a cluster does over HTTP
without the syncs. With the syncs it is the disk, and the disk of a runner is not
always the same: on those with an EPYC 9V74 the three runs with the syncs over gRPC
were between 2,500 and 10,700 tasks per second on one, and between 4,100 and 7,300
on the other. On the disks in memory the three runs of a figure were at most 12%
apart on every runner.

- **Many requests at once make the syncs cheap.** A write waits for three syncs, one
  after the other, and as a rule for the end of the three before them. Writes that
  arrive meanwhile share the next three. So a load of hundreds of requests at once
  loses the least, and a client that waits for each answer feels every sync: on the
  second disk a request over HTTP took about 9 ms instead of 2.5 ms.
- **Without the syncs a disk can still hold a cluster back.** On the disk of this
  runner the cluster was no faster over gRPC without them: 8,800 and 9,000 tasks per
  second are within what three runs differ by. On the disks in memory it did 12,300
  without them.
- **A batch waits like a single request.** All that it creates, claims or submits in a
  shard is written together. Three nodes on a Mac, where a sync takes long, answered a
  create after 32 ms, a batch of 10 creates after 32 ms and one of 50 after 37 ms. A
  batch create writes more than once in a shard when its tasks have more than 1 MiB
  together, or when a `taskId`, an `idempotencyKey` or a `deduplicationKey` comes twice.
- **Three nodes on one drive are the worst case for that drive**, because their syncs
  wait for each other. In production each node has a drive and processors of its own.
- **Network volumes of a cloud** need about 1 ms for a write. When a log file still
  grows, a sync of it takes three writes on ext4, one after the other. Later Pebble
  writes into log files that it has used before, and then a sync takes one. The
  benchmarks end before that. So a cluster on such a volume starts in the last row and
  comes near the middle one later.
- **What a sync takes on your disk** is in `codeq_storage_sync_duration_seconds`, as
  long as the server syncs in the background. A cluster does that with v0.7.0, or
  with `fsyncOnCommit: false`. Under load a sync in the background carries more
  data than that of a commit and takes longer.

## A node that was away

A node that comes back applies what it has missed while the others go on, and
[is not ready before that](upgrading.md#when-a-new-node-does-not-catch-up). With
`fsyncOnCommit: true` it applies up to 64 entries of the Raft log with one sync. Up
to v0.7.0 each entry took a sync of its own. Three nodes under the load of 64
clients, one of them killed and started again after 30 s:

| Load | Entries missed | Caught up after, a sync per entry | Caught up after, now |
| --- | --- | --- | --- |
| HTTP, one shard | 6,600 | 13.2 s | 2.4 s |
| HTTP, three shards | 16,900 | 17.1 s | 1.6 s |
| gRPC, three shards | 14,200 | 12.7 s | 6.4 s |

Each figure is the median of three runs on 2026-12-28 on the second disk of the
table above. Every node had a process and a disk of its own, and all shared 4
virtual processors (AMD EPYC 9V74) with the clients.

- **The time starts with the first entry that the node gets.** The leader tries a
  node that does not answer less and less often, after a while every 10 s. Over gRPC
  the first entry came 11 s after the start of the node, over HTTP within 1 s.
- **The others are slower meanwhile**, by 8% to 37% here, where they share the
  processors with the node that catches up.
- **It does not make a cluster faster in which every node keeps up.** There a node
  gets one entry at a time, which holds the writes that arrived together. With 1, 16
  and 64 clients the throughput stayed within 3%.

## Several shards

Each shard has a store of its own, with its own log file to sync. A goroutine that
waits for the disk occupies one of the threads that run Go code until the runtime
notices, which can take 10 ms. By default there are as many of these threads as
processors. So on a node with as many shards as processors, or more, all of them can
wait for the disk at once. Nothing else runs then, although the processors are idle.

**So the server gives itself one thread more than it has shards.** It raises
`GOMAXPROCS`, the number of these threads, if

- it has several shards, and at least as many as processors,
- it syncs every write (`fsyncOnCommit: true`, the default of a cluster),
- its container has no CPU limit below the number of processors, and
- its environment does not set `GOMAXPROCS`.

Its log says at the start which value it has and why (event `codeq_gomaxprocs`). The
server looks again every 30 seconds, because a CPU limit can change while it runs.

Tasks per second with and without that, on disks that take 0.3 ms for every write:

| Nodes | Processors | Shards | gRPC, without | gRPC, with | HTTP, without | HTTP, with |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | 4 | 4 | 15,000 | 15,800 | 3,500 | 3,500 |
| 1 | 4 | 6 | 14,300 | 15,300 | 2,900 | 3,600 |
| 1 | 4 | 8 | 9,800 | 14,300 | 1,100 | 3,600 |
| 1 | 2 | 2 | 6,300 | 10,600 | 3,000 | 3,600 |
| 1 | 2 | 3 | 3,300 | 11,300 | 650 | 3,500 |
| 1 | 2 | 4 | 1,840 | 10,700 | 3,300 | 3,500 |
| 1 | 2 | 8 | 680 | 9,600 | 550 | 3,600 |
| 3 | 4 | 4 | 6,300 | 6,500 | 1,270 | 1,300 |
| 3 | 4 | 6 | 5,900 | 6,700 | 1,110 | 1,270 |
| 3 | 4 | 8 | 5,500 | 6,200 | 920 | 1,310 |
| 3 | 4 | 12 | 4,700 | 5,500 | 710 | 1,290 |
| 3 | 2 | 2 | 6,200 | 6,300 | 1,280 | 1,300 |
| 3 | 2 | 4 | 4,800 | 6,200 | 1,230 | 1,250 |
| 3 | 2 | 8 | 3,100 | 5,700 | 1,170 | 1,260 |

Each figure is the median of five runs on 2026-12-28, before v0.9.0, on a runner with
4 virtual processors (AMD EPYC 9V74). Every node had `fsyncOnCommit: true`, a process
of its own and a disk of its own. With 2 processors each process could run on two of
the four, and two of the three nodes of a cluster shared theirs.

- **Without the additional thread the figures swing.** On two processors a node with
  three shards did 630 tasks per second over HTTP in one run and 3,500 in another. With
  it the five runs of a case were at most 12% apart.
- **Requests wait less.** With two shards on two processors one request in a hundred took
  25 ms or longer over HTTP, and 5 ms with the third thread.
- **Several shards do not make this load faster.** With one shard the cluster did 6,400
  tasks per second over gRPC and 1,330 over HTTP on 4 processors.

### With a CPU limit

A container with a CPU limit is stopped for a moment whenever it has used up its share,
and more threads use it up sooner. So they can also slow a node down, and the server
leaves `GOMAXPROCS` to Go there. Go takes the limit, rounded up, and at least 2. If the
node has as many shards as that, or more, the line in the log names a value to try. Tasks
per second of three nodes, each with a CPU limit of its own:

| CPU limit of a node | Shards | gRPC, by default | gRPC, shards + 1 | HTTP, by default | HTTP, shards + 1 |
| --- | --- | --- | --- | --- | --- |
| 1 | 2 | 6,000 | 5,300 | 1,310 | 1,340 |
| 1 | 4 | 4,900 | 4,600 | 1,220 | 1,280 |
| 1 | 8 | 3,200 | 3,900 | 490 | 1,200 |
| 2 | 2 | 6,200 | 6,400 | 1,310 | 1,340 |
| 2 | 4 | 4,800 | 6,300 | 1,210 | 1,270 |
| 2 | 8 | 3,200 | 5,900 | 480 | 1,280 |

With a limit of 2 the higher value helped in every case. With a limit of 1 it cost up to
10% over gRPC here, and up to 19% on a runner with other processors (AMD EPYC 7763). To
try it, set `GOMAXPROCS` in the environment of the server and compare your own
throughput.

Do not raise `GOMAXPROCS` for a node that does not sync every write. It has nothing to
wait for, and more threads cost it up to 5%, or up to 23% with a CPU limit.

## IDs that begin with the time

The store keeps the tasks in the order of their IDs. The server and the Go clients give
UUIDs of version 7, which begin with the time. So tasks that were created one after the
other lie side by side. With a random ID, which the server gave before v0.9.0 and which a
client may still choose, every task has a place of its own among all the others. One shard
with four million tasks in its store:

| | Random IDs | IDs that begin with the time |
| --- | --- | --- |
| Creates per second, 64 at once | 132,000 | 172,000 |
| Tasks created, claimed and completed per second, 64 at once | 44,000 | 48,000 |
| Processor time of one of these | 94 µs | 72 µs |
| Tasks claimed and completed per second from a backlog on the disk, 64 at once | 10,800 | 22,400 |
| Read from the disk for one of these | 12 kB | 1 kB |

Each figure is the median of 20 to 36 turns of 1.5 or 2 seconds on 2026-12-29 on runners
with 4 virtual processors (Intel Xeon 6975P-C, and 6973P-C for the backlog). Two stores took
turns, and differed only in the IDs. The calls came from the same process, without a request
over the network, and `fsyncOnCommit` was `true`.

- **A long backlog gains the most.** When the waiting tasks do not fit into memory any more,
  a claim reads its task from the disk. With random IDs that is a read for every task, and
  with these about one for six. The backlog was 1.5 GB here, and the server had 600 MB for
  everything. With most of it in memory, the workers were still a third faster on one
  processor and three quarters on another.
- **The store writes less.** New tasks go to the end of its files, where there is nothing to
  merge them with. Beside its log it wrote a third as much for a whole task, and a fifth as
  much for a create.
- **Behind a network less of it shows**, because the requests take most of the time. Over
  gRPC on one machine, 1 to 64 producers created 6% to 18% more tasks per second.
- **A server that has little to do gains little.** At 3,000 tasks per second the creates,
  the claims and the results took about as long as with random IDs.
- **An ID shows when its task was created**, to everybody who sees it.

What it means for the removal of finished tasks is
[in the page about the metrics](observability.md#what-the-server-removes-by-itself).

## How to repeat it

```bash
go test -tags=bench -v -run='^TestProfile_FullCycle$' -count=3 -timeout=15m ./internal/bench
go test -tags=bench -v -run='^TestRaftBench_GRPC$' -count=3 -timeout=15m ./internal/bootstrap/server
go test -tags=bench -v -run='^TestRaftBench_SmartRouting$' -count=3 -timeout=15m ./internal/bootstrap/server
```

The two benchmarks of a cluster run with `fsyncOnCommit` on and off, each with one
shard and with four. Nothing else should run on the machine. Their three nodes are in
one process, for which nothing raises `GOMAXPROCS`. With four shards there are twelve
stores, so set it to 16. The figures of [several shards](#several-shards) come from
servers in processes of their own, under the loads of these two benchmarks.

The stores are in the directory for temporary files, so `TMPDIR` chooses the disk.
Look at what is behind it: some systems keep `/tmp` in memory, where a sync costs
nothing. The runners of GitHub mount their disk with `nobarrier`, and then a sync
does not empty the cache of the drive. The figures above were taken after
`sudo mount -o remount,barrier=1 /`, which changes that. On macOS a sync always
empties the cache, so a cluster is much slower there than on a Linux server.

On Linux this makes a disk in memory that takes 0.3 ms for every read and write. The
benchmarks fill up to 7 GB of it:

```bash
sudo modprobe null_blk nr_devices=1 gb=32 bs=4096 memory_backed=1 discard=1 \
  irqmode=2 completion_nsec=300000 hw_queue_depth=128
sudo mkfs.ext4 -q -E lazy_itable_init=0,lazy_journal_init=0 /dev/nullb0
sudo mkdir -p /mnt/slow
sudo mount -o discard /dev/nullb0 /mnt/slow
sudo chown "$USER" /mnt/slow
TMPDIR=/mnt/slow go test -tags=bench -v -run='^TestRaftBench_GRPC$' -count=3 -timeout=15m ./internal/bootstrap/server
```

`sudo umount /mnt/slow && sudo modprobe -r null_blk` removes it. The benchmarks do
not print how long a sync took. For the table above
[bpftrace](https://github.com/bpftrace/bpftrace) measured the `fdatasync` calls of
the process.

Claims from a long backlog, for [the section above](#ids-that-begin-with-the-time), have a
benchmark of their own with two million tasks:

```bash
go test -tags=bench -v -run='^TestBacklogBench$' -timeout=20m ./internal/storage/adapter/pebble
```

It says how many blocks a task needs that are not in the cache of the store. A machine with
much memory finds most of them in its page cache, so there the difference in tasks per second
is smaller than the one in the table. For the backlog in the table a process with 600 MB
worked on stores that another process had filled, with four million tasks each.

[loadtest/README.md](../loadtest/README.md) describes the other benchmarks and the
load tests over HTTP.
