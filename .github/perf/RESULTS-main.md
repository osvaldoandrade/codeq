# Performance of codeQ v0.9.0 and of main after the cleanup, side by side

Everything the repository can measure, taken for two builds on GitHub-hosted runners
on 2026-12-30:

| | Ref | Commit |
| --- | --- | --- |
| base | `v0.9.0` | `af8e185d87a366a08072c004246e75573091b3a0` |
| head | `origin/main` | `a4e094824c8edb888fc0678e8f9c523408903a14` |

Head is `main` after issue #1020, which took out everything that existed for earlier
releases: the cluster version and its gates, the readers of older stored forms, and
the settings and the fallbacks of the clients for earlier releases. Two nodes now
begin a connection for Raft with a greeting of 8 bytes, and a start reads the marker
of each store through a read-only open before it opens the store for writing.
[RESULTS.md](RESULTS.md) has the same figures for `186901072`, which was `main` 57
commits earlier, the release candidate `v1.0.0-rc.1` with repairs of tests.

## In short

**Head does what base does, with a little less work.** The tables below have
327 figures. None of head is worse than base by more than the turns of one build
differ among themselves. Twelve are better by more than that, all of them small, and
[each has its cause below](#what-got-better-or-worse): five allocations less for a
result, one to two less for a task in the full cycle, 1% to 2% less processor time for
a request over HTTP, and a benchmark of `encoding/json` that gains from where its code
lies in the binary.

What issue #1020 added costs nothing that these benchmarks see. A node that comes back
is ready as soon as before (99% to 101% of the time in the three cases, the read of
the markers included), and the greeting on a connection between two nodes happens once
for a connection.

| Figure | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| A single node over gRPC, tasks/s | 18,111 | 18,190 | 100% | 100% to 101% | 7% |  |
| Its processor time for a task, µs | 205 | 203 | 99% | 99% to 100% | 2% |  |
| Its allocations for a task | 270 | 268 | 99.5% | 99% to 100% | 0% | better |
| What it has written to the disk for a task, bytes | 2,781 | 2,783 | 100% | 100% to 100% | 1% |  |
| The same in batches, tasks/s | 26,989 | 26,943 | 100% | 99% to 100% | 3% |  |
| Three nodes over gRPC with the syncs, a disk of 0.3 ms, tasks/s | 9,949 | 10,033 | 101% | 100% to 102% | 11% |  |
| Three nodes over HTTP with the syncs, a disk of 0.3 ms, tasks/s | 1,280 | 1,275 | 100% | 98% to 101% | 3% |  |
| Three nodes in processes, four shards, gRPC, tasks/s | 9,544 | 9,634 | 101% | 100% to 101% | 3% |  |
| A node that was away, HTTP and one shard: caught up after, s | 1.78 | 1.75 | 99% | 98% to 99% | 5% |  |
| Claims from a backlog, IDs of the server, tasks/s | 20,066 | 20,685 | 103% | 100% to 108% | 9% |  |
| Claims from a backlog, random IDs, tasks/s | 15,688 | 15,862 | 101% | 98% to 107% | 16% |  |
| Creates over REST, creates/s | 11,088 | 11,112 | 100% | 100% to 100% | 2% |  |
| Creates over the stream, 64 at once, creates/s | 57,217 | 57,094 | 100% | 100% to 100% | 7% |  |
| k6, 500 tasks a second: a claim at the 99th percentile, ms | 9.79 | 9.79 | 100% | 96% to 103% | 14% |  |

**One figure leans without leaving the spread, and is not explained: what TLS between
the nodes costs.** Against plaintext in the same run it took 0.1% more processor time
for a task in base and 5.1% more in head (the medians of 18 runs of each build on six
runners). The processor time itself is at 102% of base (93% to 108%), and the profiles
show no more work for TLS in head. [Below](#within-the-spread).

## How it was measured

The rig is that of [RESULTS.md](RESULTS.md), which describes it in full.

- **Where.** The workflow `.github/workflows/zz-perf-full.yml` of the branch
  `trial/perf-full`, in the run
  [52734445605](https://github.com/osvaldoandrade/codeq/actions/runs/52734445605):
  15 jobs, 75 minutes. Nothing was measured on a developer's machine.
- **Both builds on the same runner, in turns.** A job builds base and head, and then
  runs them one after the other, base first in the odd rounds and head first in the
  even ones. The figure of a runner is the median of its turns. No figure compares two
  runners.
- **Three runners for every part**: `node` (one node in the process of the benchmark),
  `cluster` (three nodes in one process, and TLS), `procs` (servers in processes of
  their own), `ids` (the backlog) and `k6`.
- **The tables.** *base* and *head* are the geometric means of the runners' medians, so
  *head / base* is the geometric mean of the runners' percentages. *On the runners* has
  the lowest and the highest of those percentages. *Spread* says how far the turns of
  one build were apart on one runner: the highest minus the lowest, as a share of the
  median, for the build where that is larger. The table has the median of the runners'
  spreads.
- **Worse, better, more or less.** A figure is marked when head differs from base by
  more than that runner's spread on at least two runners, in the same direction. A
  count that is neither good nor bad, of compactions for example, is marked *more* or
  *less*. Figures that lean one way on every runner without that are [named
  below](#within-the-spread).
- **The builds.** Go 1.26.12 for both. Each build runs its own benchmarks. Their
  harness differs between the two in three things: a setting that head has removed
  (`LocalArtifactsDir`), two constants for a command that head has removed, and how
  the benchmarks of the store open it: v0.9.0 switched the finished index and the
  policies of topics on by hand, and head sets the defaults of a server
  (`SetPolicyDefaults`), because every store has those now.
- **The disk.** `/` was remounted with `barrier=1` first, as `docs/performance.md`
  says. The two slower disks are `null_blk` devices in memory with ext4, which take
  0.3 ms and 1 ms for every read and write.
- **New since RESULTS.md**: the bytes that a process has written to the disk
  (`/proc/<pid>/io`), and what Pebble did for the backlog (`TestPerfBacklogStore`).
  [The end of this file](#what-changed-in-the-rig) says what changed in the rig.

### The runners

All have 4 virtual processors and 16 GB.

| Runner | Processor | Processors | Memory | Kernel | A sync alone: a file that grows | one that has its size |
| --- | --- | ---: | ---: | --- | ---: | ---: |
| cluster-a | AMD EPYC 9V45 96-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.34 ms (0.32 to 0.37) | 0.12 ms (0.12 to 0.13) |
| cluster-b | AMD EPYC 9V45 96-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.36 ms (0.33 to 0.40) | 0.14 ms (0.13 to 0.14) |
| cluster-c | AMD EPYC 9V74 80-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.31 ms (0.29 to 0.33) | 0.11 ms (0.10 to 0.11) |
| ids-a | AMD EPYC 9V74 80-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.35 ms (0.32 to 0.37) | 0.12 ms (0.11 to 0.13) |
| ids-b | AMD EPYC 9V45 96-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.39 ms (0.36 to 0.43) | 0.14 ms (0.13 to 0.15) |
| ids-c | INTEL(R) XEON(R) PLATINUM 8573C | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.44 ms (0.40 to 0.48) | 0.12 ms (0.12 to 0.13) |
| k6-a | Intel(R) Xeon(R) 6975P-C | 4 | 16 GB | Linux 7.0.0-1021-aws | 0.19 ms (0.18 to 0.20) | 0.03 ms (0.03 to 0.03) |
| k6-b | INTEL(R) XEON(R) PLATINUM 8573C | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.50 ms (0.45 to 0.56) | 0.13 ms (0.12 to 0.15) |
| k6-c | AMD EPYC 9V45 96-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.34 ms (0.31 to 0.36) | 0.13 ms (0.13 to 0.14) |
| node-a | AMD EPYC 7763 64-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.34 ms (0.30 to 0.38) | 0.07 ms (0.07 to 0.07) |
| node-b | AMD EPYC 9V74 80-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.30 ms (0.28 to 0.33) | 0.11 ms (0.11 to 0.12) |
| node-c | AMD EPYC 7763 64-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.36 ms (0.32 to 0.39) | 0.06 ms (0.06 to 0.07) |
| procs-a | Intel(R) Xeon(R) 6975P-C | 4 | 16 GB | Linux 7.0.0-1021-aws | 0.19 ms (0.18 to 0.19) | 0.03 ms (0.03 to 0.03) |
| procs-b | Intel(R) Xeon(R) 6975P-C | 4 | 16 GB | Linux 7.0.0-1021-aws | 0.19 ms (0.19 to 0.20) | 0.03 ms (0.03 to 0.03) |
| procs-c | Intel(R) Xeon(R) 6975P-C | 4 | 16 GB | Linux 7.0.0-1021-aws | 0.20 ms (0.19 to 0.21) | 0.03 ms (0.03 to 0.03) |
| tls-a2 | INTEL(R) XEON(R) PLATINUM 8573C | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.57 ms (0.52 to 0.63) | 0.21 ms (0.20 to 0.23) |
| tls-b2 | Intel(R) Xeon(R) 6973P-C | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.61 ms (0.57 to 0.66) | 0.26 ms (0.25 to 0.28) |
| tls-c2 | INTEL(R) XEON(R) PLATINUM 8573C | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.45 ms (0.40 to 0.49) | 0.17 ms (0.16 to 0.19) |

*A sync alone* is the median of a thousand `fdatasync` calls, each after a write of
4 KiB, with nothing else going on; the middle half of them is in brackets. A file that
grows is what a new log file of the store costs. One that has its size is what a log
file costs that the store uses again.

How long a sync took under the two loads that sync every write, on the three runners
of the part `cluster`. `bpftrace` measured the `fdatasync` calls of the machine during
one more turn of each build; the times are those of the middle half of the syncs.

| Runner | Disk | Load | Syncs, base | Syncs, head | A sync takes, base | A sync takes, head |
| --- | --- | --- | ---: | ---: | ---: | ---: |
| cluster-a | its own | gRPC | 14,014 | 13,852 | 0.21 to 0.60 ms | 0.20 to 0.58 ms |
| cluster-a | its own | HTTP | 17,959 | 18,177 | 0.29 to 0.40 ms | 0.29 to 0.42 ms |
| cluster-a | 0.3 ms for every write | gRPC | 11,083 | 11,434 | 0.97 to 1.50 ms | 0.54 to 1.48 ms |
| cluster-a | 0.3 ms for every write | HTTP | 9,036 | 8,736 | 0.97 to 1.18 ms | 0.99 to 1.21 ms |
| cluster-a | 1 ms for every write | gRPC | 4,731 | 4,886 | 3.12 to 4.35 ms | 3.12 to 4.75 ms |
| cluster-a | 1 ms for every write | HTTP | 3,243 | 3,342 | 3.08 to 3.27 ms | 3.08 to 3.12 ms |
| cluster-b | its own | gRPC | 13,547 | 12,051 | 0.23 to 0.62 ms | 0.30 to 0.78 ms |
| cluster-b | its own | HTTP | 17,847 | 17,344 | 0.30 to 0.44 ms | 0.31 to 0.47 ms |
| cluster-b | 0.3 ms for every write | gRPC | 10,451 | 10,871 | 1.01 to 1.53 ms | 1.00 to 1.50 ms |
| cluster-b | 0.3 ms for every write | HTTP | 8,852 | 8,712 | 0.98 to 1.19 ms | 0.99 to 1.25 ms |
| cluster-b | 1 ms for every write | gRPC | 4,579 | 4,619 | 3.14 to 4.29 ms | 3.14 to 4.47 ms |
| cluster-b | 1 ms for every write | HTTP | 3,160 | 3,266 | 3.09 to 3.20 ms | 3.08 to 3.30 ms |
| cluster-c | its own | gRPC | 9,853 | 12,294 | 0.32 to 1.03 ms | 0.23 to 0.80 ms |
| cluster-c | its own | HTTP | 17,528 | 17,470 | 0.26 to 0.36 ms | 0.27 to 0.38 ms |
| cluster-c | 0.3 ms for every write | gRPC | 10,034 | 10,069 | 1.02 to 1.56 ms | 1.02 to 1.56 ms |
| cluster-c | 0.3 ms for every write | HTTP | 8,583 | 8,610 | 0.99 to 1.22 ms | 0.99 to 1.26 ms |
| cluster-c | 1 ms for every write | gRPC | 4,639 | 4,746 | 3.14 to 4.28 ms | 3.14 to 4.71 ms |
| cluster-c | 1 ms for every write | HTTP | 3,224 | 3,261 | 3.09 to 3.22 ms | 3.09 to 3.14 ms |

## 1. The figures of docs/performance.md

### A single node over gRPC

`TestProfile_FullCycle`: 32 producers and 128 worker slots, one task per request,
`fsyncOnCommit: false`, 20 seconds. Seven turns of each build on each runner.

| Figure | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| Single node over gRPC, tasks/s | 18,111 | 18,190 | 100% | 100% to 101% | 7% |  |

### Three nodes, with and without the syncs

`TestRaftBench_GRPC` (128 producers, 384 worker slots) and `TestRaftBench_SmartRouting`
(HTTP, 32 clients that send one request at a time), three nodes in one process with
one shard. `false` and `true` are `fsyncOnCommit`. Seven turns on the runner's own
disk, five on each of the slower ones.

| Disk and load, tasks/s | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| The runner's own: gRPC, `false` | 9,725 | 9,903 | 102% | 100% to 105% | 29% |  |
| The runner's own: gRPC, `true` | 11,422 | 11,273 | 99% | 98% to 100% | 6% |  |
| The runner's own: HTTP, `false` | 5,577 | 5,512 | 99% | 95% to 101% | 15% |  |
| The runner's own: HTTP, `true` | 2,581 | 2,541 | 98% | 95% to 101% | 31% |  |
| 0.3 ms for every write: gRPC, `false` | 15,215 | 15,273 | 100% | 100% to 102% | 4% |  |
| 0.3 ms for every write: gRPC, `true` | 9,949 | 10,033 | 101% | 100% to 102% | 11% |  |
| 0.3 ms for every write: HTTP, `false` | 5,610 | 5,587 | 100% | 99% to 100% | 9% |  |
| 0.3 ms for every write: HTTP, `true` | 1,280 | 1,275 | 100% | 98% to 101% | 3% |  |
| 1 ms for every write: gRPC, `false` | 14,891 | 14,806 | 99% | 98% to 101% | 8% |  |
| 1 ms for every write: gRPC, `true` | 4,346 | 4,366 | 100% | 99% to 101% | 2% |  |
| 1 ms for every write: HTTP, `false` | 5,517 | 5,502 | 100% | 96% to 103% | 12% |  |
| 1 ms for every write: HTTP, `true` | 461 | 463 | 100% | 100% to 101% | 4% |  |

On their own disks the runners scatter, as the page says: the turns of one build were
6% to 31% apart. On the disks in memory they were 2% to 12% apart, and head is between
96% and 103% of base on every runner.

The same with four shards, on the runner's own disk and with `GOMAXPROCS=16`, as the
page says to run it. Five turns.

| Four shards, the runner's own disk, tasks/s | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| gRPC, `false` | 10,763 | 10,877 | 101% | 100% to 102% | 14% |  |
| gRPC, `true` | 10,055 | 9,846 | 98% | 94% to 102% | 13% |  |
| HTTP, `false` | 4,729 | 4,637 | 98% | 96% to 99% | 9% |  |
| HTTP, `true` | 2,603 | 2,561 | 98% | 96% to 100% | 14% |  |

### A node that was away

Three servers of one build, each a process with a disk of its own that takes 0.3 ms
for every write, `fsyncOnCommit: true`, under the load of 64 clients on two of them.
The third is killed, started again after 30 seconds, and watched until it lacks at
most eight entries of each shard. *Caught up after* starts with the first entry that
the node applies, as on the page; *first entry after* and *ready after* start with the
process. Three turns.

| Figure | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| HTTP, one shard: entries missed | 8,200 | 8,273 | 101% | 101% to 101% | 2% |  |
| HTTP, one shard: caught up after, s | 1.78 | 1.75 | 99% | 98% to 99% | 5% |  |
| HTTP, one shard: first entry after, s | 0.853 | 0.857 | 100% | 99% to 101% | 2% |  |
| HTTP, one shard: ready after, s | 2.51 | 2.48 | 99% | 98% to 100% | 4% |  |
| HTTP, one shard: tasks/s with three nodes | 2,439 | 2,459 | 101% | 100% to 101% | 2% |  |
| HTTP, one shard: tasks/s with two | 2,899 | 2,923 | 101% | 101% to 101% | 2% |  |
| HTTP, one shard: tasks/s while it catches up | 2,735 | 2,776 | 101% | 98% to 107% | 4% |  |
| HTTP, three shards: entries missed | 19,061 | 19,091 | 100% | 99% to 101% | 1% |  |
| HTTP, three shards: caught up after, s | 1.10 | 1.12 | 101% | 97% to 105% | 5% |  |
| HTTP, three shards: first entry after, s | 0.817 | 0.823 | 101% | 100% to 101% | 6% |  |
| HTTP, three shards: ready after, s | 1.81 | 1.83 | 101% | 99% to 103% | 4% |  |
| HTTP, three shards: tasks/s with three nodes | 2,431 | 2,437 | 100% | 100% to 101% | 2% |  |
| HTTP, three shards: tasks/s with two | 2,446 | 2,437 | 100% | 99% to 100% | 1% |  |
| HTTP, three shards: tasks/s while it catches up | 1,739 | 1,724 | 99% | 98% to 100% | 3% |  |
| gRPC, three shards: entries missed | 19,074 | 19,086 | 100% | 100% to 100% | 2% |  |
| gRPC, three shards: caught up after, s | 3.71 | 3.67 | 99% | 99% to 99% | 4% |  |
| gRPC, three shards: first entry after, s | 0.86 | 0.86 | 100% | 99% to 101% | 6% |  |
| gRPC, three shards: ready after, s | 4.37 | 4.35 | 99% | 98% to 101% | 3% |  |
| gRPC, three shards: tasks/s with three nodes | 6,771 | 6,771 | 100% | 100% to 100% | 3% |  |
| gRPC, three shards: tasks/s with two | 7,592 | 7,597 | 100% | 100% to 100% | 2% |  |
| gRPC, three shards: tasks/s while it catches up | 5,220 | 5,269 | 101% | 99% to 104% | 7% |  |

Over gRPC the first entry reached the node 0.9 seconds after its start, on all three
runners and in both builds. In [RESULTS.md](RESULTS.md) it came after 11.1 seconds on
two runners of three: a leader asks a node that does not answer less and less often,
every 10 seconds in the end, and the node comes back just when it asks again, so a few
milliseconds decide which of the two it is.

### Several shards

Servers in processes of their own with `fsyncOnCommit: true`, each on a disk that
takes 0.3 ms for every write, under the loads of the two benchmarks above for eight
seconds each. The server gives itself one thread more than it has shards where the
page says so; these are the columns "with" of its table, and the metrics of the
servers confirm the threads. With two processors each server is bound to two of the
four (`taskset`), and two of three nodes share theirs. Three turns.

| Nodes, processors, shards and load, tasks/s | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| 1 node, 4 processors, 1 shard: gRPC | 21,156 | 21,264 | 101% | 99% to 102% | 2% |  |
| 1 node, 4 processors, 1 shard: HTTP | 4,384 | 4,393 | 100% | 100% to 100% | 0% |  |
| 1 node, 4 processors, 4 shards: gRPC | 19,601 | 19,869 | 101% | 101% to 102% | 3% |  |
| 1 node, 4 processors, 4 shards: HTTP | 3,757 | 3,767 | 100% | 100% to 100% | 1% |  |
| 1 node, 4 processors, 6 shards: gRPC | 18,491 | 18,730 | 101% | 101% to 101% | 2% |  |
| 1 node, 4 processors, 6 shards: HTTP | 3,731 | 3,749 | 100% | 97% to 103% | 3% |  |
| 1 node, 4 processors, 8 shards: gRPC | 17,321 | 17,594 | 102% | 101% to 103% | 2% |  |
| 1 node, 4 processors, 8 shards: HTTP | 3,761 | 3,755 | 100% | 100% to 100% | 2% |  |
| 1 node, 2 processors, 2 shards: gRPC | 17,481 | 17,614 | 101% | 100% to 102% | 2% |  |
| 1 node, 2 processors, 2 shards: HTTP | 3,898 | 3,877 | 99% | 99% to 100% | 2% |  |
| 1 node, 2 processors, 3 shards: gRPC | 16,294 | 16,635 | 102% | 101% to 102% | 3% |  |
| 1 node, 2 processors, 3 shards: HTTP | 3,613 | 3,617 | 100% | 100% to 100% | 1% |  |
| 1 node, 2 processors, 4 shards: gRPC | 15,566 | 15,713 | 101% | 100% to 101% | 3% |  |
| 1 node, 2 processors, 4 shards: HTTP | 3,685 | 3,694 | 100% | 100% to 101% | 0% |  |
| 1 node, 2 processors, 8 shards: gRPC | 12,898 | 13,089 | 101% | 101% to 102% | 3% |  |
| 1 node, 2 processors, 8 shards: HTTP | 3,738 | 3,749 | 100% | 100% to 101% | 1% |  |
| 3 nodes, 4 processors, 1 shard: gRPC | 11,288 | 11,297 | 100% | 99% to 102% | 3% |  |
| 3 nodes, 4 processors, 1 shard: HTTP | 1,420 | 1,417 | 100% | 99% to 101% | 1% |  |
| 3 nodes, 4 processors, 4 shards: gRPC | 9,544 | 9,634 | 101% | 100% to 101% | 3% |  |
| 3 nodes, 4 processors, 4 shards: HTTP | 1,357 | 1,357 | 100% | 98% to 101% | 1% |  |
| 3 nodes, 4 processors, 6 shards: gRPC | 8,590 | 8,527 | 99% | 98% to 100% | 5% |  |
| 3 nodes, 4 processors, 6 shards: HTTP | 1,362 | 1,363 | 100% | 100% to 100% | 1% |  |
| 3 nodes, 4 processors, 8 shards: gRPC | 8,735 | 8,673 | 99% | 98% to 100% | 4% |  |
| 3 nodes, 4 processors, 8 shards: HTTP | 1,386 | 1,389 | 100% | 99% to 101% | 1% |  |
| 3 nodes, 4 processors, 12 shards: gRPC | 7,379 | 7,453 | 101% | 99% to 102% | 3% |  |
| 3 nodes, 4 processors, 12 shards: HTTP | 1,420 | 1,422 | 100% | 100% to 101% | 1% |  |
| 3 nodes, 2 processors, 2 shards: gRPC | 9,334 | 9,496 | 102% | 102% to 102% | 3% |  |
| 3 nodes, 2 processors, 2 shards: HTTP | 1,394 | 1,395 | 100% | 100% to 101% | 2% |  |
| 3 nodes, 2 processors, 4 shards: gRPC | 8,288 | 8,222 | 99% | 98% to 100% | 4% |  |
| 3 nodes, 2 processors, 4 shards: HTTP | 1,330 | 1,327 | 100% | 98% to 101% | 1% |  |
| 3 nodes, 2 processors, 8 shards: gRPC | 7,196 | 7,191 | 100% | 99% to 100% | 4% |  |
| 3 nodes, 2 processors, 8 shards: HTTP | 1,349 | 1,351 | 100% | 100% to 101% | 2% |  |

What the servers wrote and kept meanwhile. The bytes are those that the processes had
written to their disks during the eight seconds, for each task that was completed;
the size is that of the stores at the end, from `codeq_pebble_disk_usage_bytes`:

| Servers in processes of their own | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| 1 node, 1 shard, gRPC: bytes written to the disk for a task | 3,349 | 3,351 | 100% | 100% to 101% | 1% |  |
| 1 node, 1 shard, gRPC: processor time of the servers for a task, µs | 115 | 113 | 99% | 99% to 100% | 1% |  |
| 1 node, 1 shard, gRPC: the stores at the end, MB | 279 | 279 | 100% | 100% to 100% | 0% |  |
| 1 node, 1 shard, HTTP: bytes written to the disk for a task | 3,109 | 3,108 | 100% | 100% to 100% | 0% |  |
| 1 node, 1 shard, HTTP: processor time of the servers for a task, µs | 256 | 254 | 99.0% | 99% to 99% | 1% | better |
| 1 node, 1 shard, HTTP: the stores at the end, MB | 44.1 | 44.2 | 100% | 100% to 101% | 1% |  |
| 1 node, 4 shards, gRPC: bytes written to the disk for a task | 3,136 | 3,122 | 100% | 99% to 100% | 1% |  |
| 1 node, 4 shards, gRPC: processor time of the servers for a task, µs | 138 | 136 | 98% | 98% to 99% | 3% |  |
| 1 node, 4 shards, gRPC: the stores at the end, MB | 308 | 309 | 100% | 98% to 102% | 3% |  |
| 1 node, 4 shards, HTTP: bytes written to the disk for a task | 5,088 | 5,078 | 100% | 100% to 100% | 1% |  |
| 1 node, 4 shards, HTTP: processor time of the servers for a task, µs | 335 | 330 | 98.5% | 98% to 99% | 1% | better |
| 1 node, 4 shards, HTTP: the stores at the end, MB | 79.1 | 79.3 | 100% | 100% to 101% | 1% |  |
| 1 node, 8 shards, gRPC: bytes written to the disk for a task | 2,768 | 2,762 | 100% | 100% to 100% | 0% |  |
| 1 node, 8 shards, gRPC: processor time of the servers for a task, µs | 169 | 166 | 98% | 97% to 99% | 2% |  |
| 1 node, 8 shards, gRPC: the stores at the end, MB | 435 | 441 | 101% | 101% to 102% | 2% |  |
| 1 node, 8 shards, HTTP: bytes written to the disk for a task | 7,786 | 7,796 | 100% | 100% to 100% | 1% |  |
| 1 node, 8 shards, HTTP: processor time of the servers for a task, µs | 378 | 372 | 98.4% | 98% to 99% | 1% | better |
| 1 node, 8 shards, HTTP: the stores at the end, MB | 79.9 | 79.8 | 100% | 100% to 100% | 1% |  |
| 3 nodes, 1 shard, gRPC: bytes written to the disk for a task | 17,179 | 17,322 | 101% | 100% to 102% | 4% |  |
| 3 nodes, 1 shard, gRPC: processor time of the servers for a task, µs | 224 | 225 | 100% | 99% to 101% | 2% |  |
| 3 nodes, 1 shard, gRPC: the stores at the end, MB | 892 | 892 | 100% | 97% to 103% | 3% |  |
| 3 nodes, 1 shard, HTTP: bytes written to the disk for a task | 17,320 | 17,318 | 100% | 100% to 100% | 0% |  |
| 3 nodes, 1 shard, HTTP: processor time of the servers for a task, µs | 846 | 853 | 101% | 97% to 106% | 4% |  |
| 3 nodes, 1 shard, HTTP: the stores at the end, MB | 154 | 154 | 99% | 92% to 104% | 14% |  |
| 3 nodes, 4 shards, gRPC: bytes written to the disk for a task | 15,424 | 15,406 | 100% | 100% to 100% | 0% |  |
| 3 nodes, 4 shards, gRPC: processor time of the servers for a task, µs | 296 | 292 | 98% | 98% to 99% | 5% |  |
| 3 nodes, 4 shards, gRPC: the stores at the end, MB | 510 | 510 | 100% | 92% to 107% | 42% |  |
| 3 nodes, 4 shards, HTTP: bytes written to the disk for a task | 30,378 | 30,468 | 100% | 99% to 101% | 1% |  |
| 3 nodes, 4 shards, HTTP: processor time of the servers for a task, µs | 1,185 | 1,179 | 99% | 98% to 100% | 2% |  |
| 3 nodes, 4 shards, HTTP: the stores at the end, MB | 143 | 142 | 99% | 94% to 102% | 21% |  |
| 3 nodes, 12 shards, gRPC: bytes written to the disk for a task | 16,842 | 16,841 | 100% | 100% to 100% | 0% |  |
| 3 nodes, 12 shards, gRPC: processor time of the servers for a task, µs | 403 | 402 | 100% | 99% to 102% | 2% |  |
| 3 nodes, 12 shards, gRPC: the stores at the end, MB | 930 | 997 | 107% | 101% to 117% | 14% |  |
| 3 nodes, 12 shards, HTTP: bytes written to the disk for a task | 58,067 | 58,103 | 100% | 100% to 100% | 1% |  |
| 3 nodes, 12 shards, HTTP: processor time of the servers for a task, µs | 1,787 | 1,776 | 99% | 99% to 100% | 1% |  |
| 3 nodes, 12 shards, HTTP: the stores at the end, MB | 153 | 163 | 107% | 99% to 121% | 18% |  |

Head is between 99% and 102% of base in all 32 cases, and writes the same bytes for a
task in every one of the twelve that were counted.

### The IDs

`TestBacklogBench`, the command of the page: two stores with a backlog of two million
tasks, one with the IDs of the server and one with random IDs, and 64 workers that
claim and complete for twenty turns of two seconds, with `fsyncOnCommit: true` on the
runner's own disk. Three runs of each build on each runner. A block read is one that
was not in the cache of the store.

| Figure | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| IDs that begin with the time: tasks/s | 20,066 | 20,685 | 103% | 100% to 108% | 9% |  |
| IDs that begin with the time: blocks read for a task | 1.06 | 1.05 | 99% | 97% to 101% | 10% |  |
| IDs that begin with the time: a claim, median, ms | 1.05 | 1.04 | 99% | 98% to 101% | 6% |  |
| IDs that begin with the time: a claim, 99th percentile, ms | 12.6 | 10.5 | 83% | 54% to 105% | 59% |  |
| Random IDs: tasks/s | 15,688 | 15,862 | 101% | 98% to 107% | 16% |  |
| Random IDs: blocks read for a task | 2.72 | 2.76 | 102% | 100% to 104% | 6% |  |
| Random IDs: a claim, median, ms | 1.28 | 1.29 | 101% | 100% to 102% | 6% |  |
| Random IDs: a claim, 99th percentile, ms | 10.8 | 12.5 | 115% | 100% to 150% | 92% |  |

What Pebble did meanwhile, from `TestPerfBacklogStore` of the rig: the same two stores
and ten turns, two runs of each build on each runner. While the backlog was claimed
and completed:

| While the backlog is claimed | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| IDs that begin with the time: tasks/s | 24,399 | 22,943 | 94% | 79% to 105% | 12% |  |
| IDs that begin with the time: blocks read for a task | 3.86 | 3.77 | 98% | 93% to 102% | 8% |  |
| IDs that begin with the time: blocks from the cache for a task | 13.9 | 13.8 | 99% | 97% to 100% | 2% |  |
| IDs that begin with the time: bytes that the store wrote for a task | 5,566 | 5,483 | 99% | 97% to 100% | 4% |  |
| IDs that begin with the time: – into its log | 1,909 | 1,909 | 100% | 100% to 100% | 0% |  |
| IDs that begin with the time: – by flushes | 454 | 449 | 99% | 97% to 101% | 6% |  |
| IDs that begin with the time: – by compactions | 3,202 | 3,122 | 98% | 96% to 100% | 8% |  |
| IDs that begin with the time: flushes | 55.0 | 55.1 | 100% | 94% to 109% | 19% |  |
| IDs that begin with the time: compactions | 124 | 126 | 101% | 96% to 108% | 7% |  |
| IDs that begin with the time: – that only move a table | 16.5 | 17.1 | 104% | 91% to 119% | 20% |  |
| IDs that begin with the time: – that only delete | 0 | 0 | – | – | 0% |  |
| IDs that begin with the time: – that only drop tombstones | 0 | 0 | – | – | 0% |  |
| IDs that begin with the time: tables at the end | 307 | 308 | 101% | 100% to 101% | 2% |  |
| IDs that begin with the time: – in level 0 | 248 | 247 | 100% | 97% to 101% | 1% |  |
| IDs that begin with the time: tombstones at the end | 233,859 | 190,121 | 81% | 58% to 100% | 48% |  |
| IDs that begin with the time: the store at the end, MB | 764 | 771 | 101% | 100% to 102% | 4% |  |
| Random IDs: tasks/s | 18,768 | 18,618 | 99% | 93% to 104% | 7% |  |
| Random IDs: blocks read for a task | 6.53 | 6.60 | 101% | 101% to 101% | 4% |  |
| Random IDs: blocks from the cache for a task | 17.0 | 17.1 | 100% | 100% to 101% | 3% |  |
| Random IDs: bytes that the store wrote for a task | 8,123 | 8,065 | 99% | 99% to 100% | 5% |  |
| Random IDs: – into its log | 1,909 | 1,909 | 100% | 100% to 100% | 0% |  |
| Random IDs: – by flushes | 520 | 521 | 100% | 97% to 103% | 8% |  |
| Random IDs: – by compactions | 5,693 | 5,634 | 99% | 99% to 99% | 8% |  |
| Random IDs: flushes | 41.5 | 40.9 | 99% | 92% to 104% | 13% |  |
| Random IDs: compactions | 102 | 99.6 | 98% | 91% to 102% | 9% |  |
| Random IDs: – that only move a table | 0.5 | 0 | 0% | 0% to 133% | 200% |  |
| Random IDs: – that only delete | 0 | 0 | – | – | 0% |  |
| Random IDs: – that only drop tombstones | 0 | 0 | – | – | 0% |  |
| Random IDs: tables at the end | 158 | 162 | 103% | 100% to 106% | 2% |  |
| Random IDs: – in level 0 | 5.40 | 6.65 | 123% | 67% to 240% | 57% |  |
| Random IDs: tombstones at the end | 329,719 | 381,861 | 116% | 85% to 161% | 28% |  |
| Random IDs: the store at the end, MB | 911 | 923 | 101.4% | 100% to 103% | 2% | more |

While it was planted, two million tasks in batches of 250:

| While the backlog is planted | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| IDs that begin with the time: bytes that the store wrote for a task | 1,342 | 1,342 | 100% | 100% to 100% | 0% |  |
| IDs that begin with the time: – into its log | 590 | 590 | 100% | 100% to 100% | 0% |  |
| IDs that begin with the time: – by flushes | 312 | 312 | 100% | 100% to 100% | 0% |  |
| IDs that begin with the time: – by compactions | 439 | 440 | 100% | 100% to 100% | 1% |  |
| IDs that begin with the time: flushes | 79.0 | 79.0 | 100% | 100% to 100% | 0% |  |
| IDs that begin with the time: compactions | 65.5 | 65.5 | 100% | 100% to 100% | 0% |  |
| IDs that begin with the time: – that only move a table | 10.0 | 10.0 | 100% | 100% to 100% | 0% |  |
| IDs that begin with the time: tables at the end | 313 | 313 | 100% | 100% to 100% | 0% |  |
| IDs that begin with the time: the store at the end, MB | 685 | 684 | 100% | 100% to 100% | 1% |  |
| Random IDs: bytes that the store wrote for a task | 3,219 | 3,210 | 100% | 99% to 100% | 1% |  |
| Random IDs: – into its log | 590 | 590 | 100% | 100% to 100% | 0% |  |
| Random IDs: – by flushes | 341 | 341 | 100% | 100% to 100% | 0% |  |
| Random IDs: – by compactions | 2,288 | 2,279 | 100% | 98% to 100% | 2% |  |
| Random IDs: flushes | 79.0 | 79.0 | 100% | 100% to 100% | 0% |  |
| Random IDs: compactions | 331 | 337 | 101.7% | 97% to 105% | 2% | more |
| Random IDs: – that only move a table | 0 | 0 | – | – | 0% |  |
| Random IDs: tables at the end | 120 | 120 | 100% | 99% to 103% | 4% |  |
| Random IDs: the store at the end, MB | 731 | 730 | 100% | 100% to 100% | 1% |  |

One runner of the three (`ids-a`) had an unsteady disk: the runs of one build were
52% and 80% apart there, and it has the 108% and the 150% of the first table. The 99th
percentile of a claim scatters on a second runner too (the 54%, with runs 59% apart).

Pebble did the same work in both builds. The planting is the same to the digit: 79
flushes, the same bytes into the log and into the tables, 313 and 120 tables at the
end. While the backlog is claimed, everything is within the spread. The two builds
open these stores in other ways (v0.9.0 switched the finished index and the policies
on for the benchmark, head has them in every store), and write the same.

## 2. The full cycle with its profile

`TestProfile_FullCycle` once more, with the processor time, the allocations and the
bytes written to the disk of the process counted from the start of its window to its
end (`getrusage`, `runtime.MemStats`, `/proc/self/io`) and divided by the tasks that
the window completed. Five turns.

The benchmark runs the server and the Go clients in one process. The CPU profile and
the allocation profile of each turn divide the cost between them: a sample goes to
the side of the first function of its stack, from the start of the goroutine on, that
belongs to one. The clients are `pkg/workerclient`, `pkg/producerclient`,
`pkg/internal/remote`, the load of the benchmark and the client half of gRPC. The
server is every other package of codeQ, Pebble, and the server half of gRPC. What has
neither is the collector in the background and the scheduler.

One task for each request, one shard:

| Figure | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| Tasks/s | 18,199 | 18,329 | 101% | 100% to 101% | 3% |  |
| Processor time per task, µs | 205 | 203 | 99% | 99% to 100% | 2% |  |
| – the server, µs | 149 | 148 | 99% | 99% to 99% | 2% |  |
| – the Go clients, µs | 40.5 | 40.7 | 101% | 100% to 101% | 9% |  |
| – collector and scheduler, µs | 15.1 | 15.1 | 100% | 98% to 103% | 10% |  |
| Allocations per task | 270 | 268 | 99.5% | 99% to 100% | 0% | better |
| – the server | 201 | 201 | 100% | 99% to 100% | 3% |  |
| – the Go clients | 68.1 | 67.1 | 99% | 98% to 100% | 7% |  |
| Allocated per task, kB | 22.0 | 21.9 | 100% | 100% to 100% | 1% |  |
| – the server, kB | 16.9 | 16.9 | 100% | 100% to 100% | 1% |  |
| – the Go clients, kB | 5.08 | 5.06 | 100% | 98% to 100% | 5% |  |
| Written to the disk per task, bytes | 2,781 | 2,783 | 100% | 100% to 100% | 1% |  |

In batches (`PHASE8_SHARDS=4 PHASE6_BATCH=32 PHASE6_PROD_BATCH=8`): a producer creates
8 tasks with a request, and a worker asks for 32 at a time.

| Figure | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| Tasks/s | 26,989 | 26,943 | 100% | 99% to 100% | 3% |  |
| Processor time per task, µs | 135 | 135 | 100% | 100% to 101% | 2% |  |
| – the server, µs | 106 | 106 | 100% | 100% to 100% | 2% |  |
| – the Go clients, µs | 15.7 | 15.8 | 101% | 99% to 102% | 11% |  |
| – collector and scheduler, µs | 12.8 | 12.9 | 100% | 96% to 104% | 6% |  |
| Allocations per task | 201 | 201 | 100% | 100% to 100% | 0% |  |
| – the server | 164 | 164 | 100% | 100% to 101% | 1% |  |
| – the Go clients | 37.1 | 37.0 | 100% | 97% to 102% | 6% |  |
| Allocated per task, kB | 25.8 | 25.8 | 100% | 100% to 100% | 1% |  |
| – the server, kB | 21.8 | 21.8 | 100% | 100% to 100% | 1% |  |
| – the Go clients, kB | 4.00 | 4.01 | 100% | 99% to 101% | 4% |  |
| Written to the disk per task, bytes | 2,581 | 2,598 | 101% | 100% to 102% | 2% |  |

`TestProfile_FullCycleKeyed`, three turns:

| Figure | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| With a concurrency key on every task, tasks/s | 16,481 | 16,767 | 102% | 101% to 103% | 3% |  |

## 3. The streams at saturation, and stream against REST

`TestSaturation_ProducerStreamPath` and `TestSaturation_StreamPath`: one client, six
seconds for each number of callers or slots. Five turns.

| Producer stream, creates/s | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| 1 at once | 6,938 | 7,018 | 101% | 100% to 102% | 2% |  |
| 4 at once | 21,018 | 21,187 | 101% | 100% to 101% | 3% |  |
| 16 at once | 43,028 | 43,420 | 101% | 101% to 101% | 5% |  |
| 32 at once | 51,999 | 52,168 | 100% | 100% to 101% | 3% |  |
| 64 at once | 57,217 | 57,094 | 100% | 100% to 100% | 7% |  |
| 128 at once | 60,930 | 60,724 | 100% | 98% to 101% | 8% |  |
| 256 at once | 62,593 | 62,272 | 99% | 99% to 100% | 7% |  |
| 512 at once | 62,024 | 62,288 | 100% | 98% to 102% | 8% |  |

| Worker stream, tasks/s | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| 1 slot | 611 | 615 | 101% | 100% to 101% | 4% |  |
| 4 slots | 1,909 | 1,919 | 101% | 100% to 101% | 4% |  |
| 16 slots | 4,713 | 4,751 | 101% | 100% to 102% | 5% |  |
| 32 slots | 6,969 | 7,019 | 101% | 100% to 101% | 5% |  |
| 64 slots | 9,480 | 9,600 | 101% | 101% to 102% | 4% |  |
| 128 slots | 12,400 | 12,515 | 101% | 101% to 101% | 6% |  |
| 256 slots | 16,660 | 16,645 | 100% | 98% to 101% | 6% |  |
| 512 slots | 12,852 | 13,030 | 101% | 99% to 103% | 8% |  |

`TestProducerThroughput_*` and `TestThroughput_*`: 32 at once for six seconds. Five
turns.

| Figure | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| Creates over REST, creates/s | 11,088 | 11,112 | 100% | 100% to 100% | 2% |  |
| Creates over the stream, creates/s | 54,349 | 54,479 | 100% | 100% to 100% | 4% |  |
| Creates over the stream in batches of 16, creates/s | 117,957 | 116,988 | 99% | 97% to 101% | 9% |  |
| Claims and results over REST, tasks/s | 3,639 | 3,650 | 100% | 100% to 101% | 2% |  |
| Claims and results over the stream, tasks/s | 6,995 | 7,059 | 101% | 100% to 102% | 6% |  |

## 4. The Go benchmarks of internal/bench

`-bench=. -benchmem -benchtime=3s -count=1`, as `benchmark-regression.yml` runs them,
and with `-run='^$'`, because the tests of the package are measured above. Five turns.
The delivery to an idle worker (`IdleDelivery`) reports percentiles in milliseconds
and no time per operation.

| Benchmark | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| `GCPressure_ClaimSubmitCycle`, ns/op | 67,719 | 66,029 | 98% | 97% to 99% | 7% |  |
| `GCPressure_ClaimSubmitCycle`, B/op | 13,793 | 13,610 | 98.7% | 99% to 99% | 1% | better |
| `GCPressure_ClaimSubmitCycle`, allocs/op | 141 | 136 | 96% | 96% to 96% | 0% | better |
| `GCPressure_SustainedEnqueue`, ns/op | 14,407 | 13,924 | 97% | 94% to 99% | 7% |  |
| `GCPressure_SustainedEnqueue`, B/op | 2,577 | 2,575 | 100% | 100% to 100% | 1% |  |
| `GCPressure_SustainedEnqueue`, allocs/op | 33.0 | 33.0 | 100% | 100% to 100% | 0% |  |
| `HTTP_CreateClaimComplete`, ns/op | 153,059 | 153,017 | 100% | 99% to 103% | 4% |  |
| `HTTP_CreateClaimComplete`, B/op | 46,600 | 46,444 | 100% | 99% to 100% | 1% |  |
| `HTTP_CreateClaimComplete`, allocs/op | 335 | 330 | 98.5% | 99% to 99% | 0% | better |
| `IdleDelivery/long-poll`, p50-ms | 0.519 | 0.504 | 97% | 88% to 102% | 10% |  |
| `IdleDelivery/long-poll`, p99-ms | 0.622 | 0.677 | 109% | 101% to 120% | 86% |  |
| `IdleDelivery/long-poll`, create-p99-ms | 0.517 | 0.494 | 95% | 90% to 99% | 52% |  |
| `IdleDelivery/long-poll`, B/op | 48,939 | 47,649 | 97% | 95% to 99% | 15% |  |
| `IdleDelivery/long-poll`, allocs/op | 537 | 529 | 98% | 98% to 99% | 5% |  |
| `IdleDelivery/worker-stream/slots=1`, p50-ms | 0.428 | 0.435 | 102% | 101% to 102% | 14% |  |
| `IdleDelivery/worker-stream/slots=1`, p99-ms | 0.831 | 0.824 | 99% | 69% to 138% | 104% |  |
| `IdleDelivery/worker-stream/slots=1`, create-p99-ms | 0.559 | 0.566 | 101% | 86% to 124% | 145% |  |
| `IdleDelivery/worker-stream/slots=1`, B/op | 44,948 | 44,272 | 98% | 97% to 100% | 15% |  |
| `IdleDelivery/worker-stream/slots=1`, allocs/op | 396 | 390 | 98% | 98% to 99% | 2% |  |
| `IdleDelivery/worker-stream/slots=1000`, p50-ms | 0.46 | 0.456 | 99% | 96% to 103% | 11% |  |
| `IdleDelivery/worker-stream/slots=1000`, p99-ms | 0.908 | 0.779 | 86% | 60% to 107% | 121% |  |
| `IdleDelivery/worker-stream/slots=1000`, create-p99-ms | 0.654 | 0.51 | 78% | 46% to 103% | 46% |  |
| `IdleDelivery/worker-stream/slots=1000`, B/op | 42,151 | 42,050 | 100% | 89% to 108% | 26% |  |
| `IdleDelivery/worker-stream/slots=1000`, allocs/op | 388 | 382 | 98.4% | 98% to 99% | 1% | better |
| `Scheduler_CreateClaimComplete`, ns/op | 67,353 | 65,467 | 97% | 97% to 99% | 7% |  |
| `Scheduler_CreateClaimComplete`, B/op | 13,736 | 13,570 | 98.8% | 98% to 99% | 1% | better |
| `Scheduler_CreateClaimComplete`, allocs/op | 141 | 136 | 96% | 96% to 96% | 0% | better |
| `Scheduler_CreateOnly`, ns/op | 14,159 | 13,881 | 98% | 97% to 100% | 8% |  |
| `Scheduler_CreateOnly`, B/op | 2,571 | 2,574 | 100% | 100% to 101% | 1% |  |
| `Scheduler_CreateOnly`, allocs/op | 33.0 | 33.0 | 100% | 100% to 100% | 0% |  |
| `Sonic_MarshalTask_Large`, ns/op | 2,860 | 2,810 | 98% | 97% to 101% | 13% |  |
| `Sonic_MarshalTask_Large`, B/op | 10,342 | 10,340 | 100% | 100% to 100% | 0% |  |
| `Sonic_MarshalTask_Large`, allocs/op | 7.00 | 7.00 | 100% | 100% to 100% | 0% |  |
| `Sonic_MarshalTask_Medium`, ns/op | 1,181 | 1,187 | 101% | 100% to 101% | 14% |  |
| `Sonic_MarshalTask_Medium`, B/op | 2,109 | 2,109 | 100% | 100% to 100% | 0% |  |
| `Sonic_MarshalTask_Medium`, allocs/op | 7.00 | 7.00 | 100% | 100% to 100% | 0% |  |
| `Sonic_MarshalTask_Small`, ns/op | 890 | 916 | 103% | 102% to 104% | 10% |  |
| `Sonic_MarshalTask_Small`, B/op | 1,092 | 1,091 | 100% | 100% to 100% | 0% |  |
| `Sonic_MarshalTask_Small`, allocs/op | 7.00 | 7.00 | 100% | 100% to 100% | 0% |  |
| `Sonic_UnmarshalTask_Large`, ns/op | 4,640 | 4,560 | 98% | 97% to 100% | 14% |  |
| `Sonic_UnmarshalTask_Large`, B/op | 19,688 | 19,705 | 100% | 100% to 100% | 0% |  |
| `Sonic_UnmarshalTask_Large`, allocs/op | 4.00 | 4.00 | 100% | 100% to 100% | 0% |  |
| `Sonic_UnmarshalTask_Medium`, ns/op | 1,480 | 1,386 | 94% | 90% to 100% | 11% |  |
| `Sonic_UnmarshalTask_Medium`, B/op | 3,130 | 3,129 | 100% | 100% to 100% | 0% |  |
| `Sonic_UnmarshalTask_Medium`, allocs/op | 4.00 | 4.00 | 100% | 100% to 100% | 0% |  |
| `Sonic_UnmarshalTask_Small`, ns/op | 983 | 985 | 100% | 97% to 105% | 7% |  |
| `Sonic_UnmarshalTask_Small`, B/op | 1,051 | 1,050 | 100% | 100% to 100% | 0% |  |
| `Sonic_UnmarshalTask_Small`, allocs/op | 4.00 | 4.00 | 100% | 100% to 100% | 0% |  |
| `StdJSON_MarshalTask_Large`, ns/op | 11,824 | 11,774 | 100% | 98% to 100% | 9% |  |
| `StdJSON_MarshalTask_Large`, B/op | 10,110 | 10,110 | 100% | 100% to 100% | 0% |  |
| `StdJSON_MarshalTask_Large`, allocs/op | 6.00 | 6.00 | 100% | 100% to 100% | 0% |  |
| `StdJSON_MarshalTask_Medium`, ns/op | 3,115 | 3,122 | 100% | 100% to 101% | 6% |  |
| `StdJSON_MarshalTask_Medium`, B/op | 2,041 | 2,041 | 100% | 100% to 100% | 0% |  |
| `StdJSON_MarshalTask_Medium`, allocs/op | 6.00 | 6.00 | 100% | 100% to 100% | 0% |  |
| `StdJSON_MarshalTask_Small`, ns/op | 1,933 | 1,928 | 100% | 98% to 101% | 8% |  |
| `StdJSON_MarshalTask_Small`, B/op | 1,048 | 1,048 | 100% | 100% to 100% | 0% |  |
| `StdJSON_MarshalTask_Small`, allocs/op | 6.00 | 6.00 | 100% | 100% to 100% | 0% |  |
| `StdJSON_UnmarshalTask_Large`, ns/op | 56,775 | 52,474 | 92% | 91% to 94% | 4% | better |
| `StdJSON_UnmarshalTask_Large`, B/op | 19,792 | 19,792 | 100% | 100% to 100% | 0% |  |
| `StdJSON_UnmarshalTask_Large`, allocs/op | 13.0 | 13.0 | 100% | 100% to 100% | 0% |  |
| `StdJSON_UnmarshalTask_Medium`, ns/op | 10,774 | 10,122 | 94% | 94% to 95% | 5% | better |
| `StdJSON_UnmarshalTask_Medium`, B/op | 3,152 | 3,152 | 100% | 100% to 100% | 0% |  |
| `StdJSON_UnmarshalTask_Medium`, allocs/op | 13.0 | 13.0 | 100% | 100% to 100% | 0% |  |
| `StdJSON_UnmarshalTask_Small`, ns/op | 4,599 | 4,510 | 98% | 97% to 99% | 4% |  |
| `StdJSON_UnmarshalTask_Small`, B/op | 1,024 | 1,024 | 100% | 100% to 100% | 0% |  |
| `StdJSON_UnmarshalTask_Small`, allocs/op | 13.0 | 13.0 | 100% | 100% to 100% | 0% |  |

## 5. What TLS costs

`TestRaftBench_GRPCWithTLS`: three clusters of three nodes in one process take turns,
90 times for a second each, with `fsyncOnCommit: false`. Three runs of each build on
each of six runners: the three of the part `cluster`, and three of a second run,
[52746942642](https://github.com/osvaldoandrade/codeq/actions/runs/52746942642), which
ran this benchmark alone (`tls-a2`, `tls-b2`, `tls-c2`). What a build pays for TLS, as
the benchmark says it: the median of the 18 runs, and the lowest and the highest of
them.

| Compared with plaintext | base, tasks/s | head, tasks/s | base, processor time per task | head, processor time per task |
| --- | ---: | ---: | ---: | ---: |
| TLS between the nodes | -1.5% (-9.9% to +9.1%) | -3.1% (-8.7% to +9.1%) | +0.1% (-9.9% to +7.3%) | +5.1% (-3.1% to +13.7%) |
| TLS between the nodes and on the streams | -3.7% (-10.9% to +11.5%) | -2.6% (-8.9% to +9.1%) | +4.9% (-6.3% to +11.7%) | +7.2% (+0.4% to +15.9%) |

A single run cannot tell either from nothing: the ranges include zero, as they do in
`docs/security/transport.md`. The 18 runs of a build together lean: TLS between the
nodes costs head more processor time than it costs base, and [the end of this
file](#within-the-spread) says what was found about it. The absolute figures of the
same runs:

| Figure | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| Plaintext, tasks/s | 11,061 | 10,884 | 98% | 95% to 104% | 11% |  |
| Plaintext, processor time per task, µs | 244 | 242 | 99% | 97% to 104% | 9% |  |
| TLS between the nodes, tasks/s | 10,763 | 10,621 | 99% | 96% to 102% | 6% |  |
| TLS between the nodes, processor time per task, µs | 251 | 255 | 102% | 93% to 108% | 9% |  |
| TLS between the nodes and on the streams, tasks/s | 10,685 | 10,684 | 100% | 94% to 106% | 6% |  |
| TLS between the nodes and on the streams, processor time per task, µs | 251 | 259 | 103% | 97% to 107% | 7% |  |

## 6. The k6 scenarios against one node

A runner does them in under twenty minutes only when they are shortened. As they are,
four of the six last five minutes each, which makes 23 minutes for one turn of one
build. So each scenario ran for 25 seconds (`DURATION=25s`, and `DRAIN_DURATION=25s`
after the burst; `04` creates its 100,000 tasks as it is; `06` delays a task by 10
seconds at most, so that the delayed ones come due). With three turns of each build,
each against a new server with an empty store, a runner needed 14 minutes. The server
is `cmd/server` with the environment of
`deploy/docker-compose/local-dev/compose.yaml`, but for `LOG_LEVEL=error`: that stack
logs every request. k6 is v0.55.0, the version of that file.

| Scenario | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| 01-sustained: create, median, ms | 0.207 | 0.207 | 100% | 99% to 102% | 4% |  |
| 01-sustained: create, 99th percentile, ms | 5.44 | 5.51 | 101% | 98% to 103% | 17% |  |
| 01-sustained: claim, median, ms | 1.24 | 1.23 | 100% | 98% to 101% | 13% |  |
| 01-sustained: claim, 99th percentile, ms | 9.79 | 9.79 | 100% | 96% to 103% | 14% |  |
| 01-sustained: result, median, ms | 0.997 | 1.03 | 103% | 103% to 104% | 23% |  |
| 01-sustained: result, 99th percentile, ms | 8.32 | 8.67 | 104% | 95% to 115% | 15% |  |
| 01-sustained: tasks completed | 12,489 | 12,493 | 100% | 100% to 100% | 0% |  |
| 01-sustained: processor time of the server per completed task, µs | 639 | 627 | 98% | 97% to 99% | 3% |  |
| 02-burst: create, median, ms | 0.236 | 0.235 | 99% | 98% to 101% | 13% |  |
| 02-burst: create, 99th percentile, ms | 12.9 | 14.6 | 113% | 100% to 134% | 42% |  |
| 02-burst: claim, median, ms | 0.976 | 0.994 | 102% | 98% to 104% | 12% |  |
| 02-burst: claim, 99th percentile, ms | 12.1 | 12.2 | 101% | 94% to 105% | 22% |  |
| 02-burst: result, median, ms | 0.47 | 0.5 | 106% | 102% to 110% | 28% |  |
| 02-burst: result, 99th percentile, ms | 13.1 | 14.7 | 111% | 100% to 130% | 28% |  |
| 02-burst: tasks completed | 10,001 | 10,001 | 100% | 100% to 100% | 0% |  |
| 02-burst: processor time of the server per completed task, µs | 943 | 927 | 98% | 97% to 99% | 3% |  |
| 03-many-workers: create, median, ms | 0.199 | 0.201 | 101% | 99% to 104% | 3% |  |
| 03-many-workers: create, 99th percentile, ms | 8.43 | 8.24 | 98% | 94% to 100% | 15% |  |
| 03-many-workers: claim, median, ms | 1.37 | 1.34 | 98% | 92% to 103% | 16% |  |
| 03-many-workers: claim, 99th percentile, ms | 12.0 | 12.0 | 101% | 93% to 114% | 12% |  |
| 03-many-workers: result, median, ms | 1.07 | 1.09 | 102% | 88% to 115% | 26% |  |
| 03-many-workers: result, 99th percentile, ms | 11.0 | 11.0 | 100% | 92% to 117% | 11% |  |
| 03-many-workers: tasks completed | 19,984 | 19,996 | 100% | 100% to 100% | 0% |  |
| 03-many-workers: processor time of the server per completed task, µs | 557 | 556 | 100% | 97% to 102% | 4% |  |
| 04-prefill: create, median, ms | 8.79 | 8.70 | 99% | 98% to 100% | 5% |  |
| 04-prefill: create, 99th percentile, ms | 47.2 | 46.9 | 99% | 96% to 102% | 4% |  |
| 04-prefill: creates/s | 16,243 | 16,338 | 101% | 100% to 102% | 4% |  |
| 05-mixed-priorities: create, median, ms | 0.238 | 0.235 | 99% | 98% to 99% | 5% |  |
| 05-mixed-priorities: create, 99th percentile, ms | 14.1 | 13.9 | 99% | 91% to 108% | 17% |  |
| 05-mixed-priorities: claim, median, ms | 0.929 | 1.03 | 111% | 106% to 116% | 23% |  |
| 05-mixed-priorities: claim, 99th percentile, ms | 16.5 | 16.9 | 102% | 92% to 109% | 14% |  |
| 05-mixed-priorities: result, median, ms | 0.616 | 0.674 | 109% | 99% to 120% | 20% |  |
| 05-mixed-priorities: result, 99th percentile, ms | 14.3 | 14.2 | 99% | 90% to 107% | 13% |  |
| 05-mixed-priorities: tasks completed | 25,000 | 24,984 | 100% | 100% to 100% | 0% |  |
| 05-mixed-priorities: processor time of the server per completed task, µs | 631 | 617 | 98% | 96% to 99% | 4% |  |
| 05-mixed-priorities: wait in the queue, median, ms | 2.52 | 2.71 | 108% | 100% to 125% | 25% |  |
| 06-delayed: create, median, ms | 0.225 | 0.224 | 99% | 98% to 101% | 6% |  |
| 06-delayed: create, 99th percentile, ms | 15.9 | 13.5 | 85% | 70% to 102% | 41% |  |
| 06-delayed: claim, median, ms | 1.18 | 1.26 | 107% | 103% to 112% | 20% |  |
| 06-delayed: claim, 99th percentile, ms | 23.4 | 22.1 | 95% | 88% to 107% | 28% |  |
| 06-delayed: result, median, ms | 1.52 | 1.53 | 101% | 94% to 108% | 22% |  |
| 06-delayed: result, 99th percentile, ms | 32.8 | 31.6 | 96% | 90% to 109% | 33% |  |
| 06-delayed: tasks completed | 11,242 | 11,251 | 100% | 99% to 101% | 1% |  |
| 06-delayed: processor time of the server per completed task, µs | 1,086 | 1,066 | 98% | 97% to 100% | 5% |  |
| 06-delayed: wait in the queue, median, ms | 51.9 | 52.1 | 100% | 96% to 104% | 11% |  |

The scenarios create at a set rate, so their figures are the times of the requests.
The processor time of the server is that of its process from its start to the end of
the scenario, for each task that it completed. No request failed, and every check
passed. k6 could not start some iterations in time
with the virtual users that the scenarios give it. The largest number of a run:

| Scenario | build | requests that failed, % | checks passed, % | iterations dropped |
| --- | --- | ---: | ---: | ---: |
| 01-sustained | base | 0 | 100 | 0 |
| 01-sustained | head | 0 | 100 | 0 |
| 02-burst | base | 0 | 100 | 0 |
| 02-burst | head | 0 | 100 | 0 |
| 03-many-workers | base | 0 | 100 | 0 |
| 03-many-workers | head | 0 | 100 | 0 |
| 04-prefill | base | 0 | 100 | 0 |
| 04-prefill | head | 0 | 100 | 0 |
| 05-mixed-priorities | base | 0 | 100 | 14 |
| 05-mixed-priorities | head | 0 | 100 | 3 |
| 06-delayed | base | 0 | 100 | 0 |
| 06-delayed | head | 0 | 100 | 7 |

## What got better or worse

### Marked beyond the spread: twelve better, and two counts that are more

| Figure | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| The backlog while it is claimed: random IDs: the store at the end, MB | 911 | 923 | 101.4% | 100% to 103% | 2% | more |
| The backlog while it is planted: random IDs: compactions | 331 | 337 | 101.7% | 97% to 105% | 2% | more |
| 1 node, 1 shard, HTTP: processor time of the servers for a task, µs | 256 | 254 | 99.0% | 99% to 99% | 1% | better |
| 1 node, 4 shards, HTTP: processor time of the servers for a task, µs | 335 | 330 | 98.5% | 98% to 99% | 1% | better |
| 1 node, 8 shards, HTTP: processor time of the servers for a task, µs | 378 | 372 | 98.4% | 98% to 99% | 1% | better |
| The full cycle: allocations per task | 270 | 268 | 99.5% | 99% to 100% | 0% | better |
| `GCPressure_ClaimSubmitCycle`, B/op | 13,793 | 13,610 | 98.7% | 99% to 99% | 1% | better |
| `GCPressure_ClaimSubmitCycle`, allocs/op | 141 | 136 | 96% | 96% to 96% | 0% | better |
| `HTTP_CreateClaimComplete`, allocs/op | 335 | 330 | 98.5% | 99% to 99% | 0% | better |
| `IdleDelivery/worker-stream/slots=1000`, allocs/op | 388 | 382 | 98.4% | 98% to 99% | 1% | better |
| `Scheduler_CreateClaimComplete`, B/op | 13,736 | 13,570 | 98.8% | 98% to 99% | 1% | better |
| `Scheduler_CreateClaimComplete`, allocs/op | 141 | 136 | 96% | 96% to 96% | 0% | better |
| `StdJSON_UnmarshalTask_Large`, ns/op | 56,775 | 52,474 | 92% | 91% to 94% | 4% | better |
| `StdJSON_UnmarshalTask_Medium`, ns/op | 10,774 | 10,122 | 94% | 94% to 95% | 5% | better |

- **Five allocations less for a result that goes through the service**
  (`Scheduler_CreateClaimComplete` and `GCPressure_ClaimSubmitCycle` 141 to 136,
  `HTTP_CreateClaimComplete` 335 to 330), and 1.2% fewer bytes with them. Four are
  those of [RESULTS.md](RESULTS.md#what-got-better-or-worse): in v0.9.0
  `resultsService.Submit` called `storeUploads` for every result, with or without
  files, and head takes no files (`af346bd73`). The fifth is new in this head: v0.9.0
  made a context for the callback of every result (`context.WithoutCancel`, which has
  0.7 to 1.4 objects for an operation in the allocation profiles of base and none in
  those of head), and in head every callback goes through the outbox (`efb027752`).
  The time for an operation is at 97% to 100%, within its spread.
- **Six less for a delivery to an idle worker** (`IdleDelivery` with a thousand slots,
  388 to 382): those five, and the text of the lease that the worker client no longer
  writes for a task (`4aefd0c73`).
- **One to two less for a task in the full cycle** (269.0 to 267.6, 270.6 to 269.2
  and 269.0 to 267.7 on the three runners, never more than 0.5 apart from turn to
  turn). In the allocation profiles the worker client of base formats a time for every
  task (`pkg/workerclient.leaseText`, 1.1 objects for a task) and that of head does
  not; the rest is the share of the results that travel alone on a stream and pass
  `Submit`. With claims of 32 tasks nothing changes (201 and 201).
- **1% to 2% less processor time of the server for a task over HTTP**, on one node in
  a process of its own with 1, 4 and 8 shards (99.0%, 98.5% and 98.4%, with turns 1%
  apart). Over gRPC the same servers are at 98% to 99%, within their spread. The cause
  was not shown: no profile was taken of a server in a process. What head no longer
  does for a request is ask the gates of the cluster version, in the middleware that
  names a worker (`NameWorker`) and in the services.
- **`encoding/json` decodes a task 6% to 8% faster** (`StdJSON_UnmarshalTask_Medium`
  and `_Large`). This is no change of codeQ, as in [RESULTS.md](RESULTS.md): the
  benchmark, `domain.Task` and Go are the same in both builds, and the decoder that
  the server uses (`Sonic_UnmarshalTask_*`) is at 94% to 100%, within its spread.

Two counts of the store are marked *more*: the compactions while a backlog with random
IDs is planted (331 and 337) and the size of that store after the claims (911 and
923 MB). The bytes that the store wrote are the same in both (100% and 99%).

### Worse, beyond the spread

Nothing.

### Within the spread

- **What TLS between the nodes costs.** The benchmark compares its three clusters round
  by round. With TLS between the nodes a task took 0.1% more processor time than in
  plaintext in base (-9.9% to +7.3% in 18 runs) and 5.1% more in head (-3.1% to
  +13.7%); with TLS on the streams as well, 4.9% and 7.2%. The first nine runs of each
  build had it stronger (0.3% and 9.3%), which is why three more runners ran this
  benchmark alone, with a CPU profile. Taken by itself, a task with TLS between the
  nodes needed 102% of the processor time of base on the six runners (93% to 108%, with
  turns 9% apart), and a task in plaintext 99%.

  The profiles do not show more work for TLS in head. `crypto/*` has 2.4% more, 0.4%
  more and 15.6% less processor time for a task on the three runners,
  `tls.(*Conn).Read` and `Write` are within 3% but for one that is 8% lower, and
  handshakes are 0.03% of the processor time in both builds. The greeting of #1020
  wraps every connection between two nodes (`raft.greetedConn`) and costs one check
  for a read or a write. It is not the cause either: [RESULTS.md](RESULTS.md) had 3.5%
  for `186901072`, which has no greeting, and -0.4% for v0.9.0, and the run for the
  pull request 1026 had 4.3% for this head on three other runners.

  So a build since `v1.0.0-rc.1` may pay 3 to 5 points more for TLS between the nodes
  than v0.9.0, with or without the cleanup. No cause was found, and the single runs
  are too far apart to be sure of the difference: each has a range of some ten points
  around its figure.
- **The times of k6**: the median of a claim is 11% longer in scenario 05 and 7% longer
  in 06, with turns 23% and 20% apart, and the 99th percentile of a create is 13%
  longer in 02 and 15% shorter in 06. Pair by pair, the same turn of both builds on the
  same runner, head was slower in 75 of 144 at the median, in 80 of 144 at the 95th
  percentile and in 73 of 144 at the 99th. The processor time of the server for a
  completed task, its start included, is at 98% to 100% in every scenario.
- **Three nodes on the runner's own disk** are at 98% to 102% with one shard and at 98%
  to 101% with four, with turns 6% to 31% apart.
- **Claims from the backlog** are at 103% with the IDs of the server and at 101% with
  random IDs; without the runner with the unsteady disk, at 100% to 101% and at 99% to
  107%.

## What was not measured

- **The k6 scenarios at their own length.** Five minutes each for four of them is 23
  minutes for one turn of one build. They ran for 25 seconds each, with the rates and
  the virtual users that they have.
- **The backlog under a memory limit**, which is how the table of the page was taken.
  The kernel ends `TestBacklogBench` under 600 MB and under 1 GB while it plants its
  backlog ([RESULTS.md](RESULTS.md#what-was-not-measured)); it was not tried again.
- **The other rows of the table about the IDs**: creates per second, the whole cycle
  and its processor time, with four million tasks in the store and random IDs from
  the server. They came from a harness that is not in the repository.
- **"Several shards" without the additional thread, and with a CPU limit.** These two
  describe a setting of the operator, not a build.
- **"A sync per entry"**, the column of the page for v0.7.0 and before, and **the
  figures of a Mac** on the page.
- **TLS with `fsyncOnCommit: true`.** The benchmark does not have it.
- **A sync under load on the runners of the other parts.** Every runner has the time
  of a sync alone; the three of `cluster` have it under load.
- **Benchmarks outside the six groups**: `TestRaftBench_VsSingleNode`,
  `TestRaftBench_AnswersWithoutACommit`, `TestRaftBench_MultiShardScale`, the two
  `TestRaftProfile_*`, `TestKeyWalkBench` and `TestRetentionWalkBench` of the store,
  `TestReproDelayedResultFailures`, and the `Benchmark*` functions of other packages.

## What changed in the rig

Nothing had to be repaired. The two files that the workflow copies into each build
(`zz_perf_test.go`, `zz_perf_processes_test.go`) compile against `a4e094824` and
`53b22a08f` as they were, and the processes rig found what it reads where it was:
`/readyz`, `/metrics`, `/v1/codeq/raft/status` and every setting that it gives a
server. It never read `GET /version` or the cluster version, and a node that needs a
second more before it is ready only waits a second longer in `/readyz`.

What was added, in the commits `a0e44604d` to `ba1e026c4` of the branch:

- **`zz_perf_store_test.go`**, a third file that the workflow copies, into
  `internal/storage/adapter/pebble`. Its `TestPerfBacklogStore` is `TestBacklogBench`
  with ten turns and the metrics of Pebble. It uses the helpers of that benchmark
  (`backlogStore` with `open`, `plant` and `consume`), so it follows a build that
  changes how the benchmark opens its stores. The part `ids` runs it twice for each
  build after the three runs of `TestBacklogBench`, and once more with a CPU profile.
- **Bytes written to the disk.** The full cycle reads `/proc/self/io` at the start and
  the end of its window (the line `PERF` has `written=` and `read=`). The processes
  rig reads `/proc/<pid>/io` of every server, and the size of its stores and the bytes
  that wait for a compaction from `/metrics`.
- **A commit of a pull request.** `perf.sh` fetches a ref of `.github/perf/refs` that
  the checkout did not bring, so a commit that is on no branch can be measured.
- **Two pairs at once.** Every push has a run of its own, and a later push ends none:
  the group of the workflow has the commit in its name. `gh run cancel` ends a run.
- **The scripts in `.github/perf/read`** know the new values, have the tables
  `store-claims`, `store-plant` and `procs-disk`, and mark a count that is neither
  good nor bad as *more* or *less*.
- **TLS alone.** A commit message with `[only tls]` runs `TestRaftBench_GRPCWithTLS`
  three times for each build and once more with a CPU profile, without the rest of
  the part `cluster`.

## How to run it again

`.github/perf/refs` of the branch `trial/perf-full` has the two refs, each a tag, a
branch or a commit. Change a line and push: every push starts a run, unless its
message has `[skip ci]`, and a later push ends none. A message with `[smoke]` runs one
short turn of every part, and one with `[only node]` (or `k6`, `ids`, `cluster`,
`procs`; several are fine) runs those parts alone.

The scripts of `.github/perf/read` turn the artifacts of a run into the tables of this
file, on the machine that downloads them:

```bash
bash .github/perf/read/fetch.sh <run id> <directory>   # each artifact into <directory>/<run id>/<artifact>/
python3 -I .github/perf/read/collect.py <directory>/<run id> > values.jsonl
python3 -I .github/perf/read/split.py <directory>/<run id> > split.jsonl   # needs go, for "go tool pprof"
python3 -I .github/perf/read/report.py values.jsonl split.jsonl tables
python3 -I .github/perf/read/funcs.py <directory>/<run id>/perf-node-a cycle-counted cpu
```

`tables/all.md` has every figure of every runner, `flagged.md` what is beyond the
spread, and `leaning.md` what leans one way on every runner.
