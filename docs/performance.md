# Performance

What the benchmarks in this repository measure, their figures, and how to take
them on your own machine. The figures depend on the processors and, for a cluster,
on the disks.

- [What the benchmarks do](#what-the-benchmarks-do)
- [A cluster with and without the syncs](#a-cluster-with-and-without-the-syncs)
- [A node that was away](#a-node-that-was-away)
- [Several shards](#several-shards)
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
| The machine's own | 0.5 to 1 ms | 6,400 | 6,100 (96%) | 3,900 | 1,900 (48%) |
| 0.3 ms for every write | 1.2 to 1.5 ms | 7,900 | 5,600 (71%) | 3,800 | 1,100 (30%) |
| 1 ms for every write | 3.9 to 4.7 ms | 7,900 | 3,000 (38%) | 3,700 | 440 (12%) |

A single node did 16,200 tasks per second over gRPC on the same machine, with
`fsyncOnCommit: false`.

Each figure is the median of three runs on 2026-12-25 on a GitHub-hosted runner of
the type `ubuntu-latest`, with 4 virtual processors (Intel Xeon Platinum 8573C) and
16 GB of memory. The two slower disks are in memory and take a set time for every
read and write, with ext4 on them. With their own disks, runners with other
processors kept 86% to 88% over gRPC and 62% to 65% over HTTP.

- **Many requests at once make the syncs cheap.** A write waits for three syncs, one
  after the other, and as a rule for the end of the three before them. Writes that
  arrive meanwhile share the next three. So a load of hundreds of requests at once
  loses little, and a client that waits for each answer feels every sync: on the
  second disk a request over HTTP took about 9 ms instead of 3 ms.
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

Each shard has a store of its own, with its own log file to sync. The three nodes of
the benchmark have twelve stores with four shards, all in one process, and there the
syncs can stop everything else: a goroutine that waits for the disk occupies one of
the threads that run Go code until the runtime notices, and there are only as many
of them as processors. `GOMAXPROCS` sets their number. Four shards with
`fsyncOnCommit: true` on the second disk of the table above, on a runner with 4
virtual processors (AMD EPYC 9V74), two runs each:

| `GOMAXPROCS` | gRPC | HTTP |
| --- | --- | --- |
| 4, the default there | 2,100 and 6,500 | 430 and 420 |
| 8 | 6,800 and 6,400 | 1,000 and 1,000 |
| 16 | 6,600 and 6,500 | 1,200 and 1,200 |

One shard did 6,100 to 6,300 over gRPC and 1,200 over HTTP with each of them.

In production every node has a process of its own. Measured that way on four
processors, a cluster lost nothing with four shards, and with eight it did 890 tasks
per second over HTTP instead of 1,400 with `GOMAXPROCS=12`. So if a node has more
shards than processors, set `GOMAXPROCS` in the environment of its server to the
number of processors plus the number of shards. In a container with a CPU limit, that
limit is the number of processors. Do not do it without the syncs: 16 instead of 4
then cost 10% to 15%.

## How to repeat it

```bash
go test -tags=bench -v -run='^TestProfile_FullCycle$' -count=3 -timeout=15m ./internal/bench
go test -tags=bench -v -run='^TestRaftBench_GRPC$' -count=3 -timeout=15m ./internal/bootstrap/server
go test -tags=bench -v -run='^TestRaftBench_SmartRouting$' -count=3 -timeout=15m ./internal/bootstrap/server
```

The two benchmarks of a cluster run with `fsyncOnCommit` on and off, each with one
shard and with four. Nothing else should run on the machine.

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

[loadtest/README.md](../loadtest/README.md) describes the other benchmarks and the
load tests over HTTP.
