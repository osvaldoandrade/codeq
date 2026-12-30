# Performance of codeQ v0.9.0 and of main, side by side

Everything the repository can measure, taken for two builds on GitHub-hosted runners
on 2026-12-30:

| | Ref | Commit |
| --- | --- | --- |
| base | `v0.9.0` | `af8e185d87a366a08072c004246e75573091b3a0` |
| head | `origin/main` when the work began | `186901072303d051696dcbb7039a84d5a1b4df1e` |

Head is `v1.0.0-rc.1` (`0152cf1e6`) and seven commits after it. They change tests,
documents and the tool that writes the changelog, and two lines of `pkg/config/removed.go`.
The server and the clients are those of the release candidate.

`origin/main` has moved on while this was measured, to `97dc33d27` when this was
written. The twelve commits after `186901072` take out of the configuration loader, the
command line, the Go clients and the requests of the API what earlier releases needed
(29 Go files, 99 lines more and 516 fewer). They are not in these figures.

## In short

**Head does what base does.** The tables below have 239 figures. None of head is
worse than base by more than the turns of one build differ among themselves. Seven are
better by more than that, all of them small, and [each has its cause
below](#what-got-better-or-worse).

| Figure | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| A single node over gRPC, tasks/s | 20,940 | 21,096 | 101% | 99% to 102% | 5% |  |
| Its processor time for a task, µs | 165 | 164 | 100% | 99% to 100% | 2% |  |
| Its allocations for a task | 270 | 269 | 99.6% | 100% to 100% | 0% | better |
| The same in batches, tasks/s | 28,447 | 28,568 | 100% | 99% to 103% | 6% |  |
| Three nodes over gRPC with the syncs, a disk of 0.3 ms, tasks/s | 9,990 | 10,166 | 102% | 99% to 104% | 15% |  |
| Three nodes over HTTP with the syncs, a disk of 0.3 ms, tasks/s | 1,285 | 1,282 | 100% | 97% to 101% | 4% |  |
| Three nodes in processes, four shards, gRPC, tasks/s | 7,938 | 7,848 | 99% | 97% to 101% | 4% |  |
| A node that was away, HTTP and one shard: caught up after, s | 1.73 | 1.75 | 101% | 98% to 105% | 11% |  |
| Claims from a backlog, IDs of the server, tasks/s | 24,082 | 22,518 | 94% | 72% to 100% | 4% |  |
| Creates over REST, creates/s | 12,660 | 12,666 | 100% | 100% to 100% | 2% |  |
| k6, 500 tasks a second: a claim at the 99th percentile, ms | 9.21 | 9.51 | 103% | 103% to 103% | 11% |  |

The 94% of the backlog is one runner of six, whose disk was unsteady: 72%, with turns
63% apart. The other five are at 95% to 100%.

Three things could not be measured as planned, and [the list is
below](#what-was-not-measured): the k6 scenarios at their own length, the backlog
under a memory limit, and those rows of the page about the IDs that came from a
harness which is not in the repository.

## How it was measured

- **Where.** The workflow `.github/workflows/zz-perf-full.yml` of the branch
  `trial/perf-full`, in the run
  [52702262107](https://github.com/osvaldoandrade/codeq/actions/runs/52702262107)
  (79 minutes, 15 jobs). A second run,
  [52713765193](https://github.com/osvaldoandrade/codeq/actions/runs/52713765193), took
  the backlog again on three more runners, and tried it with 1 GB of memory. Nothing
  was measured on a developer's machine.
- **Both builds on the same runner, in turns.** A job builds base and head, and then
  runs them one after the other, base first in the odd rounds and head first in the
  even ones. The figure of a runner is the median of its turns. No figure compares two
  runners.
- **Three runners for every part**, because a runner can have a slow disk or another
  processor. The parts are `node` (one node in the process of the benchmark), `cluster`
  (three nodes in one process, and TLS), `procs` (servers in processes of their own),
  `ids` (the backlog) and `k6`. The backlog has six runners, three of each run; those
  of the second run are `ids-a2`, `ids-b2` and `ids-c2`.
- **The tables.** *base* and *head* are the geometric means of the runners' medians, so
  *head / base* is the geometric mean of the runners' percentages. *On the runners* has
  the lowest and the highest of those percentages. *Spread* says how far the turns of
  one build were apart on one runner: the highest minus the lowest, as a share of the
  median, for the build where that is larger. The table has the median of the runners'
  spreads.
- **Worse or better.** A figure is marked when head differs from base by more than
  that runner's spread on at least two runners, in the same direction. Figures that
  lean one way on every runner without that are [named below](#within-the-spread).
- **The builds.** Go 1.26.12 for both (`.go-version` is the same). Each build runs its
  own benchmarks: the harness in `internal/bench` and `internal/bootstrap/server`
  differs between the two only by a setting that head has removed
  (`LocalArtifactsDir`). The test binaries were built once (`go test -c -tags=bench`)
  and run with `-test.count=1` for each turn, instead of `go test -count=3`, so that
  the builds can take turns.
- **The disk.** `/` was remounted with `barrier=1` first, as `docs/performance.md`
  says. The two slower disks are `null_blk` devices in memory with ext4, which take
  0.3 ms and 1 ms for every read and write.

### The runners

All have 4 virtual processors and 16 GB. The image is `ubuntu26` 20261214.36.1.

| Runner | Processor | Processors | Memory | Kernel | A sync alone: a file that grows | one that has its size |
| --- | --- | ---: | ---: | --- | ---: | ---: |
| cluster-a | AMD EPYC 9V45 96-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.34 ms (0.31 to 0.38) | 0.13 ms (0.12 to 0.14) |
| cluster-b | AMD EPYC 9V45 96-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.36 ms (0.33 to 0.39) | 0.13 ms (0.12 to 0.14) |
| cluster-c | AMD EPYC 9V74 80-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.29 ms (0.27 to 0.32) | 0.11 ms (0.11 to 0.12) |
| ids-a | AMD EPYC 9V74 80-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.34 ms (0.32 to 0.38) | 0.12 ms (0.11 to 0.13) |
| ids-a2 | AMD EPYC 7763 64-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.34 ms (0.30 to 0.38) | 0.07 ms (0.07 to 0.09) |
| ids-b | AMD EPYC 7763 64-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.33 ms (0.30 to 0.36) | 0.07 ms (0.07 to 0.07) |
| ids-b2 | AMD EPYC 9V45 96-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.36 ms (0.33 to 0.39) | 0.14 ms (0.14 to 0.15) |
| ids-c | AMD EPYC 9V45 96-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.36 ms (0.33 to 0.40) | 0.14 ms (0.13 to 0.15) |
| ids-c2 | AMD EPYC 7763 64-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.33 ms (0.30 to 0.37) | 0.07 ms (0.07 to 0.07) |
| k6-a | AMD EPYC 9V45 96-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.35 ms (0.33 to 0.39) | 0.14 ms (0.13 to 0.15) |
| k6-b | INTEL(R) XEON(R) PLATINUM 8573C | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.44 ms (0.40 to 0.48) | 0.16 ms (0.15 to 0.17) |
| k6-c | AMD EPYC 9V74 80-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.34 ms (0.32 to 0.38) | 0.14 ms (0.12 to 0.15) |
| node-a | AMD EPYC 9V45 96-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.31 ms (0.29 to 0.33) | 0.13 ms (0.12 to 0.13) |
| node-b | INTEL(R) XEON(R) PLATINUM 8573C | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.44 ms (0.41 to 0.48) | 0.12 ms (0.12 to 0.13) |
| node-c | AMD EPYC 7763 64-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.32 ms (0.29 to 0.36) | 0.07 ms (0.06 to 0.07) |
| procs-a | Intel(R) Xeon(R) 6973P-C | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.64 ms (0.60 to 0.78) | 0.26 ms (0.25 to 0.28) |
| procs-b | Intel(R) Xeon(R) 6975P-C | 4 | 16 GB | Linux 7.0.0-1021-aws | 0.20 ms (0.19 to 0.21) | 0.03 ms (0.03 to 0.03) |
| procs-c | AMD EPYC 7763 64-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.33 ms (0.29 to 0.37) | 0.06 ms (0.06 to 0.08) |

*A sync alone* is the median of a thousand `fdatasync` calls, each after a write of
4 KiB, with nothing else going on; the middle half of them is in brackets. A file that
grows is what a new log file of the store costs. One that has its size is what a log
file costs that the store uses again.

How long a sync took under the two loads that sync every write, on the three runners
of the part `cluster`. `bpftrace` measured the `fdatasync` calls of the machine during
one more turn of each build; the times are those of the middle half of the syncs.

| Runner | Disk | Load | Syncs, base | Syncs, head | A sync takes, base | A sync takes, head |
| --- | --- | --- | ---: | ---: | ---: | ---: |
| cluster-a | its own | gRPC | 12,927 | 13,682 | 0.22 to 0.66 ms | 0.21 to 0.72 ms |
| cluster-a | its own | HTTP | 17,472 | 18,304 | 0.29 to 0.43 ms | 0.29 to 0.40 ms |
| cluster-a | 0.3 ms for every write | gRPC | 11,996 | 12,197 | 0.37 to 1.46 ms | 0.35 to 1.45 ms |
| cluster-a | 0.3 ms for every write | HTTP | 9,186 | 9,216 | 0.97 to 1.26 ms | 0.97 to 1.29 ms |
| cluster-a | 1 ms for every write | gRPC | 4,818 | 4,839 | 3.12 to 4.33 ms | 3.12 to 4.58 ms |
| cluster-a | 1 ms for every write | HTTP | 3,298 | 3,256 | 3.08 to 3.13 ms | 3.08 to 3.22 ms |
| cluster-b | its own | gRPC | 10,294 | 10,813 | 0.33 to 0.91 ms | 0.32 to 0.80 ms |
| cluster-b | its own | HTTP | 14,477 | 13,264 | 0.30 to 0.43 ms | 0.29 to 0.42 ms |
| cluster-b | 0.3 ms for every write | gRPC | 12,131 | 11,575 | 0.35 to 1.45 ms | 0.40 to 1.47 ms |
| cluster-b | 0.3 ms for every write | HTTP | 9,358 | 9,257 | 0.97 to 1.09 ms | 0.97 to 1.04 ms |
| cluster-b | 1 ms for every write | gRPC | 4,737 | 4,748 | 3.13 to 4.33 ms | 3.13 to 4.31 ms |
| cluster-b | 1 ms for every write | HTTP | 3,200 | 3,225 | 3.08 to 3.23 ms | 3.08 to 3.53 ms |
| cluster-c | its own | gRPC | 7,965 | 8,588 | 0.35 to 1.24 ms | 0.36 to 1.20 ms |
| cluster-c | its own | HTTP | 15,727 | 8,950 | 0.28 to 0.41 ms | 0.28 to 0.76 ms |
| cluster-c | 0.3 ms for every write | gRPC | 8,819 | 8,891 | 1.05 to 1.62 ms | 1.05 to 1.61 ms |
| cluster-c | 0.3 ms for every write | HTTP | 8,211 | 8,397 | 1.00 to 1.28 ms | 1.00 to 1.15 ms |
| cluster-c | 1 ms for every write | gRPC | 4,595 | 4,612 | 3.15 to 4.43 ms | 3.15 to 4.45 ms |
| cluster-c | 1 ms for every write | HTTP | 3,211 | 3,163 | 3.10 to 3.17 ms | 3.10 to 3.39 ms |

The disk of `cluster-c` had slow moments in both builds: over HTTP with the syncs its
turns were between 1,428 and 2,314 tasks per second, and the turn of head that was
timed here did 1,087.

## 1. The figures of docs/performance.md

### A single node over gRPC

`TestProfile_FullCycle`: 32 producers and 128 worker slots, one task per request,
`fsyncOnCommit: false`, 20 seconds. Seven turns of each build on each runner.

| Figure | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| Single node over gRPC, tasks/s | 20,940 | 21,096 | 101% | 99% to 102% | 5% |  |

### Three nodes, with and without the syncs

`TestRaftBench_GRPC` (128 producers, 384 worker slots) and `TestRaftBench_SmartRouting`
(HTTP, 32 clients that send one request at a time), three nodes in one process with
one shard. `false` and `true` are `fsyncOnCommit`. Seven turns on the runner's own
disk, five on each of the slower ones.

| Disk and load, tasks/s | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| The runner's own: gRPC, `false` | 9,890 | 9,624 | 97% | 92% to 100% | 31% |  |
| The runner's own: gRPC, `true` | 10,437 | 10,608 | 102% | 94% to 112% | 38% |  |
| The runner's own: HTTP, `false` | 5,560 | 5,505 | 99% | 97% to 101% | 20% |  |
| The runner's own: HTTP, `true` | 2,453 | 2,316 | 94% | 89% to 98% | 40% |  |
| 0.3 ms for every write: gRPC, `false` | 15,158 | 15,349 | 101% | 100% to 102% | 8% |  |
| 0.3 ms for every write: gRPC, `true` | 9,990 | 10,166 | 102% | 99% to 104% | 15% |  |
| 0.3 ms for every write: HTTP, `false` | 5,656 | 5,697 | 101% | 98% to 103% | 14% |  |
| 0.3 ms for every write: HTTP, `true` | 1,285 | 1,282 | 100% | 97% to 101% | 4% |  |
| 1 ms for every write: gRPC, `false` | 15,012 | 14,821 | 99% | 98% to 100% | 6% |  |
| 1 ms for every write: gRPC, `true` | 4,343 | 4,399 | 101% | 101% to 102% | 3% |  |
| 1 ms for every write: HTTP, `false` | 5,460 | 5,505 | 101% | 100% to 103% | 10% |  |
| 1 ms for every write: HTTP, `true` | 460 | 465 | 101% | 100% to 102% | 3% |  |

On their own disks the runners scatter, as the page says: the turns of one build were
20% to 40% apart. On the disks in memory they were 3% to 15% apart, and head is between
97% and 104% of base on every runner.

The same with four shards, on the runner's own disk and with `GOMAXPROCS=16`, as the
page says to run it. Five turns.

| Four shards, the runner's own disk, tasks/s | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| gRPC, `false` | 10,594 | 10,328 | 97% | 89% to 104% | 17% |  |
| gRPC, `true` | 8,820 | 8,433 | 96% | 84% to 106% | 34% |  |
| HTTP, `false` | 4,591 | 4,397 | 96% | 93% to 101% | 11% |  |
| HTTP, `true` | 2,409 | 2,383 | 99% | 96% to 102% | 28% |  |

### A node that was away

Three servers of one build, each a process with a disk of its own that takes 0.3 ms
for every write, `fsyncOnCommit: true`, under the load of 64 clients on two of them.
The third is killed, started again after 30 seconds, and watched until it lacks at
most eight entries of each shard. *Caught up after* starts with the first entry that
the node applies, as on the page; *first entry after* and *ready after* start with the
process. Three turns.

| Figure | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| HTTP, one shard: entries missed | 7,009 | 7,022 | 100% | 99% to 101% | 2% |  |
| HTTP, one shard: caught up after, s | 1.73 | 1.75 | 101% | 98% to 105% | 11% |  |
| HTTP, one shard: first entry after, s | 0.857 | 0.846 | 99% | 98% to 100% | 2% |  |
| HTTP, one shard: ready after, s | 2.43 | 2.41 | 99% | 96% to 102% | 8% |  |
| HTTP, one shard: tasks/s with three nodes | 2,222 | 2,239 | 101% | 100% to 103% | 3% |  |
| HTTP, one shard: tasks/s with two | 2,481 | 2,484 | 100% | 99% to 101% | 2% |  |
| HTTP, one shard: tasks/s while it catches up | 2,094 | 2,138 | 102% | 100% to 104% | 6% |  |
| HTTP, three shards: entries missed | 17,467 | 17,464 | 100% | 100% to 100% | 2% |  |
| HTTP, three shards: caught up after, s | 1.28 | 1.34 | 104% | 97% to 119% | 16% |  |
| HTTP, three shards: first entry after, s | 0.83 | 0.836 | 101% | 99% to 102% | 8% |  |
| HTTP, three shards: ready after, s | 1.99 | 2.02 | 102% | 98% to 110% | 8% |  |
| HTTP, three shards: tasks/s with three nodes | 2,189 | 2,181 | 100% | 99% to 100% | 2% |  |
| HTTP, three shards: tasks/s with two | 2,221 | 2,231 | 100% | 100% to 101% | 2% |  |
| HTTP, three shards: tasks/s while it catches up | 1,397 | 1,379 | 99% | 96% to 101% | 4% |  |
| gRPC, three shards: entries missed | 16,098 | 16,240 | 101% | 100% to 102% | 1% |  |
| gRPC, three shards: caught up after, s | 5.10 | 5.03 | 99% | 95% to 101% | 8% |  |
| gRPC, three shards: first entry after, s | 4.79 | 4.79 | 100% | 99% to 100% | 3% |  |
| gRPC, three shards: ready after, s | 10.5 | 10.6 | 101% | 100% to 103% | 10% |  |
| gRPC, three shards: tasks/s with three nodes | 6,141 | 6,148 | 100% | 99% to 101% | 3% |  |
| gRPC, three shards: tasks/s with two | 6,428 | 6,472 | 101% | 100% to 101% | 2% |  |
| gRPC, three shards: tasks/s while it catches up | 5,588 | 5,649 | 101% | 100% to 102% | 8% |  |

Over gRPC the first entry reached the node 11.1 seconds after its start on two runners
and 0.9 seconds after it on the third, in both builds alike (one turn of base on one
runner had 1.1 seconds). The page has the 11 seconds: a leader asks a node that does
not answer less and less often. The mean in the table is of the three.

### Several shards

Servers in processes of their own with `fsyncOnCommit: true`, each on a disk that
takes 0.3 ms for every write, under the loads of the two benchmarks above for eight
seconds each. The server gives itself one thread more than it has shards where the
page says so; these are the columns "with" of its table, and the metrics of the
servers confirm the threads. With two processors each server is bound to two of the
four (`taskset`), and two of three nodes share theirs. Three turns.

| Nodes, processors, shards and load, tasks/s | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| 1 node, 4 processors, 1 shard: gRPC | 17,043 | 16,736 | 98% | 97% to 99% | 3% |  |
| 1 node, 4 processors, 1 shard: HTTP | 3,991 | 4,019 | 101% | 100% to 102% | 1% |  |
| 1 node, 4 processors, 4 shards: gRPC | 16,615 | 16,181 | 97% | 95% to 99% | 4% |  |
| 1 node, 4 processors, 4 shards: HTTP | 3,524 | 3,537 | 100% | 100% to 101% | 1% |  |
| 1 node, 4 processors, 6 shards: gRPC | 15,296 | 15,271 | 100% | 99% to 101% | 2% |  |
| 1 node, 4 processors, 6 shards: HTTP | 3,553 | 3,534 | 99% | 99% to 100% | 3% |  |
| 1 node, 4 processors, 8 shards: gRPC | 14,381 | 14,477 | 101% | 100% to 102% | 2% |  |
| 1 node, 4 processors, 8 shards: HTTP | 3,544 | 3,543 | 100% | 100% to 100% | 1% |  |
| 1 node, 2 processors, 2 shards: gRPC | 13,476 | 13,235 | 98% | 97% to 100% | 3% |  |
| 1 node, 2 processors, 2 shards: HTTP | 3,616 | 3,608 | 100% | 100% to 100% | 1% |  |
| 1 node, 2 processors, 3 shards: gRPC | 13,037 | 12,880 | 99% | 98% to 100% | 2% |  |
| 1 node, 2 processors, 3 shards: HTTP | 3,428 | 3,425 | 100% | 99% to 100% | 2% |  |
| 1 node, 2 processors, 4 shards: gRPC | 12,206 | 12,240 | 100% | 99% to 101% | 2% |  |
| 1 node, 2 processors, 4 shards: HTTP | 3,459 | 3,476 | 100% | 100% to 101% | 2% |  |
| 1 node, 2 processors, 8 shards: gRPC | 10,353 | 10,337 | 100% | 99% to 101% | 3% |  |
| 1 node, 2 processors, 8 shards: HTTP | 3,495 | 3,499 | 100% | 100% to 100% | 1% |  |
| 3 nodes, 4 processors, 1 shard: gRPC | 9,202 | 9,163 | 100% | 98% to 101% | 5% |  |
| 3 nodes, 4 processors, 1 shard: HTTP | 1,298 | 1,301 | 100% | 100% to 101% | 2% |  |
| 3 nodes, 4 processors, 4 shards: gRPC | 7,938 | 7,848 | 99% | 97% to 101% | 4% |  |
| 3 nodes, 4 processors, 4 shards: HTTP | 1,267 | 1,259 | 99% | 99% to 100% | 2% |  |
| 3 nodes, 4 processors, 6 shards: gRPC | 7,301 | 7,311 | 100% | 100% to 101% | 5% |  |
| 3 nodes, 4 processors, 6 shards: HTTP | 1,262 | 1,259 | 100% | 99% to 100% | 3% |  |
| 3 nodes, 4 processors, 8 shards: gRPC | 7,008 | 7,054 | 101% | 99% to 103% | 4% |  |
| 3 nodes, 4 processors, 8 shards: HTTP | 1,263 | 1,260 | 100% | 99% to 100% | 2% |  |
| 3 nodes, 4 processors, 12 shards: gRPC | 5,918 | 5,905 | 100% | 99% to 101% | 3% |  |
| 3 nodes, 4 processors, 12 shards: HTTP | 1,255 | 1,259 | 100% | 100% to 101% | 1% |  |
| 3 nodes, 2 processors, 2 shards: gRPC | 7,192 | 7,069 | 98% | 97% to 100% | 6% |  |
| 3 nodes, 2 processors, 2 shards: HTTP | 1,276 | 1,270 | 100% | 99% to 100% | 3% |  |
| 3 nodes, 2 processors, 4 shards: gRPC | 6,433 | 6,435 | 100% | 100% to 100% | 4% |  |
| 3 nodes, 2 processors, 4 shards: HTTP | 1,229 | 1,227 | 100% | 99% to 101% | 1% |  |
| 3 nodes, 2 processors, 8 shards: gRPC | 5,700 | 5,634 | 99% | 97% to 101% | 2% |  |
| 3 nodes, 2 processors, 8 shards: HTTP | 1,217 | 1,224 | 101% | 100% to 102% | 1% |  |

### The IDs

`TestBacklogBench`, the command of the page: two stores with a backlog of two million
tasks, one with the IDs of the server and one with random IDs, and 64 workers that
claim and complete for twenty turns of two seconds, with `fsyncOnCommit: true` on the
runner's own disk. Three runs of each build on each of six runners. A block read is
one that was not in the cache of the store.

| Figure | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| IDs that begin with the time: tasks/s | 24,082 | 22,518 | 94% | 72% to 100% | 4% |  |
| IDs that begin with the time: blocks read for a task | 1.01 | 1.04 | 103% | 101% to 106% | 8% |  |
| IDs that begin with the time: a claim, median, ms | 1.07 | 1.07 | 101% | 100% to 102% | 4% |  |
| IDs that begin with the time: a claim, 99th percentile, ms | 6.52 | 7.13 | 109% | 100% to 148% | 16% |  |
| Random IDs: tasks/s | 18,296 | 18,204 | 99% | 92% to 106% | 7% |  |
| Random IDs: blocks read for a task | 2.66 | 2.70 | 102% | 98% to 104% | 5% |  |
| Random IDs: a claim, median, ms | 1.31 | 1.33 | 101% | 99% to 102% | 4% |  |
| Random IDs: a claim, 99th percentile, ms | 8.57 | 8.78 | 103% | 99% to 107% | 15% |  |

One runner of the six (`ids-a`) had an unsteady disk: its turns were between 956 and
28,220 tasks per second in both builds, and its runs 63% apart. It is the 72% and the
148%. On the other five head has 95% to 100% of the tasks per second of base with the
IDs of the server, and 99% to 106% with random IDs.

## 2. The full cycle with its profile

`TestProfile_FullCycle` once more, with the processor time and the allocations of the
process counted from the start of its window to its end (`getrusage`,
`runtime.MemStats`) and divided by the tasks that the window completed. Five turns.

The benchmark runs the server and the Go clients in one process. The CPU profile and
the allocation profile of each turn divide the cost between them: a sample goes to
the side of the first function of its stack, from the start of the goroutine on, that
belongs to one. The clients are `pkg/workerclient`, `pkg/producerclient`,
`pkg/internal/remote`, the load of the benchmark and the client half of gRPC. The
server is every other package of codeQ, Pebble, and the server half of gRPC. What has
neither is the collector in the background and the scheduler. The CPU profiles hold
99.4% to 99.8% of the processor time that the process used.

One task for each request, one shard:

| Figure | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| Tasks/s | 21,627 | 21,758 | 101% | 100% to 101% | 2% |  |
| Processor time per task, µs | 165 | 164 | 100% | 99% to 100% | 2% |  |
| – the server, µs | 119 | 119 | 100% | 100% to 101% | 2% |  |
| – the Go clients, µs | 32.5 | 32.4 | 100% | 95% to 103% | 6% |  |
| – collector and scheduler, µs | 13.0 | 12.6 | 97% | 94% to 101% | 8% |  |
| Allocations per task | 270 | 269 | 99.6% | 100% to 100% | 0% | better |
| – the server | 203 | 202 | 100% | 98% to 100% | 1% |  |
| – the Go clients | 67.2 | 66.8 | 99% | 97% to 104% | 4% |  |
| Allocated per task, kB | 22.1 | 22.0 | 100% | 100% to 100% | 0% |  |
| – the server, kB | 17.0 | 16.9 | 100% | 99% to 100% | 2% |  |
| – the Go clients, kB | 5.09 | 5.05 | 99% | 98% to 101% | 4% |  |

In batches (`PHASE8_SHARDS=4 PHASE6_BATCH=32 PHASE6_PROD_BATCH=8`): a producer creates
8 tasks with a request, and a worker asks for 32 at a time.

| Figure | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| Tasks/s | 28,447 | 28,568 | 100% | 99% to 103% | 6% |  |
| Processor time per task, µs | 117 | 116 | 99% | 98% to 100% | 4% |  |
| – the server, µs | 91.7 | 91.3 | 100% | 98% to 100% | 3% |  |
| – the Go clients, µs | 13.6 | 13.3 | 98% | 96% to 100% | 10% |  |
| – collector and scheduler, µs | 11.7 | 11.5 | 98% | 94% to 101% | 14% |  |
| Allocations per task | 201 | 201 | 100% | 100% to 100% | 0% |  |
| – the server | 164 | 165 | 100% | 100% to 101% | 2% |  |
| – the Go clients | 37.1 | 36.3 | 98% | 98% to 98% | 8% |  |
| Allocated per task, kB | 25.8 | 25.8 | 100% | 100% to 100% | 1% |  |
| – the server, kB | 21.8 | 21.8 | 100% | 100% to 100% | 1% |  |
| – the Go clients, kB | 3.99 | 3.97 | 99% | 99% to 100% | 3% |  |

`TestProfile_FullCycleKeyed`, three turns:

| Figure | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| With a concurrency key on every task, tasks/s | 19,408 | 19,419 | 100% | 98% to 103% | 3% |  |

## 3. The streams at saturation, and stream against REST

`TestSaturation_ProducerStreamPath` and `TestSaturation_StreamPath`: one client, six
seconds for each number of callers or slots. Five turns.

| Producer stream, creates/s | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| 1 at once | 10,165 | 10,235 | 101% | 100% to 102% | 5% |  |
| 4 at once | 29,767 | 29,798 | 100% | 100% to 100% | 3% |  |
| 16 at once | 54,665 | 54,382 | 99% | 99% to 100% | 2% |  |
| 32 at once | 63,936 | 63,342 | 99% | 98% to 100% | 5% |  |
| 64 at once | 68,973 | 69,372 | 101% | 100% to 103% | 7% |  |
| 128 at once | 72,470 | 71,123 | 98% | 96% to 99% | 7% |  |
| 256 at once | 73,393 | 73,731 | 100% | 99% to 102% | 9% |  |
| 512 at once | 74,089 | 73,004 | 99% | 96% to 100% | 8% |  |

| Worker stream, tasks/s | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| 1 slot | 683 | 688 | 101% | 100% to 102% | 6% |  |
| 4 slots | 2,173 | 2,174 | 100% | 100% to 101% | 3% |  |
| 16 slots | 5,733 | 5,763 | 101% | 100% to 101% | 4% |  |
| 32 slots | 8,465 | 8,614 | 102% | 101% to 103% | 6% |  |
| 64 slots | 12,129 | 12,074 | 100% | 97% to 102% | 5% |  |
| 128 slots | 15,473 | 15,658 | 101% | 98% to 104% | 5% |  |
| 256 slots | 19,692 | 19,491 | 99% | 98% to 100% | 8% |  |
| 512 slots | 14,295 | 14,388 | 101% | 98% to 105% | 11% |  |

`TestProducerThroughput_*` and `TestThroughput_*`: 32 at once for six seconds. Five
turns.

| Figure | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| Creates over REST, creates/s | 12,660 | 12,666 | 100% | 100% to 100% | 2% |  |
| Creates over the stream, creates/s | 67,051 | 65,472 | 98% | 94% to 100% | 5% |  |
| Creates over the stream in batches of 16, creates/s | 128,901 | 127,580 | 99% | 99% to 100% | 7% |  |
| Claims and results over REST, tasks/s | 4,473 | 4,460 | 100% | 99% to 100% | 4% |  |
| Claims and results over the stream, tasks/s | 8,656 | 8,710 | 101% | 100% to 101% | 7% |  |

## 4. The Go benchmarks of internal/bench

`-bench=. -benchmem -benchtime=3s -count=1`, as `benchmark-regression.yml` runs them,
and with `-run='^$'`, because the tests of the package are measured above. Five turns.
The delivery to an idle worker (`IdleDelivery`) reports percentiles in milliseconds
and no time per operation.

| Benchmark | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| `GCPressure_ClaimSubmitCycle`, ns/op | 55,070 | 55,139 | 100% | 99% to 102% | 5% |  |
| `GCPressure_ClaimSubmitCycle`, B/op | 13,787 | 13,625 | 99% | 99% to 99% | 1% |  |
| `GCPressure_ClaimSubmitCycle`, allocs/op | 141 | 137 | 97% | 97% to 97% | 0% | better |
| `GCPressure_SustainedEnqueue`, ns/op | 12,094 | 12,129 | 100% | 99% to 102% | 5% |  |
| `GCPressure_SustainedEnqueue`, B/op | 2,571 | 2,567 | 100% | 100% to 100% | 1% |  |
| `GCPressure_SustainedEnqueue`, allocs/op | 33.0 | 33.0 | 100% | 100% to 100% | 0% |  |
| `HTTP_CreateClaimComplete`, ns/op | 108,947 | 109,726 | 101% | 98% to 103% | 8% |  |
| `HTTP_CreateClaimComplete`, B/op | 46,399 | 46,168 | 100% | 99% to 100% | 1% |  |
| `HTTP_CreateClaimComplete`, allocs/op | 335 | 332 | 99.1% | 99% to 99% | 0% | better |
| `IdleDelivery/long-poll`, p50-ms | 0.523 | 0.453 | 87% | 69% to 103% | 21% |  |
| `IdleDelivery/long-poll`, p99-ms | 0.702 | 0.667 | 95% | 93% to 99% | 103% |  |
| `IdleDelivery/long-poll`, create-p99-ms | 0.526 | 0.498 | 95% | 88% to 101% | 40% |  |
| `IdleDelivery/long-poll`, B/op | 48,561 | 47,462 | 98% | 96% to 99% | 15% |  |
| `IdleDelivery/long-poll`, allocs/op | 536 | 531 | 99% | 99% to 99% | 4% |  |
| `IdleDelivery/worker-stream/slots=1`, p50-ms | 0.347 | 0.34 | 98% | 80% to 119% | 50% |  |
| `IdleDelivery/worker-stream/slots=1`, p99-ms | 0.652 | 0.637 | 98% | 83% to 107% | 65% |  |
| `IdleDelivery/worker-stream/slots=1`, create-p99-ms | 0.479 | 0.499 | 104% | 87% to 118% | 91% |  |
| `IdleDelivery/worker-stream/slots=1`, B/op | 42,231 | 42,818 | 101% | 98% to 106% | 14% |  |
| `IdleDelivery/worker-stream/slots=1`, allocs/op | 392 | 388 | 99% | 98% to 100% | 2% |  |
| `IdleDelivery/worker-stream/slots=1000`, p50-ms | 0.379 | 0.377 | 99% | 93% to 112% | 45% |  |
| `IdleDelivery/worker-stream/slots=1000`, p99-ms | 1.21 | 0.683 | 57% | 38% to 101% | 173% |  |
| `IdleDelivery/worker-stream/slots=1000`, create-p99-ms | 0.487 | 0.453 | 93% | 75% to 109% | 200% |  |
| `IdleDelivery/worker-stream/slots=1000`, B/op | 41,871 | 42,651 | 102% | 100% to 103% | 22% |  |
| `IdleDelivery/worker-stream/slots=1000`, allocs/op | 388 | 383 | 98.7% | 99% to 99% | 1% | better |
| `Scheduler_CreateClaimComplete`, ns/op | 55,211 | 54,752 | 99% | 97% to 101% | 9% |  |
| `Scheduler_CreateClaimComplete`, B/op | 13,728 | 13,556 | 99% | 99% to 99% | 2% |  |
| `Scheduler_CreateClaimComplete`, allocs/op | 141 | 137 | 97% | 97% to 97% | 0% | better |
| `Scheduler_CreateOnly`, ns/op | 12,245 | 12,124 | 99% | 97% to 101% | 9% |  |
| `Scheduler_CreateOnly`, B/op | 2,569 | 2,566 | 100% | 100% to 100% | 1% |  |
| `Scheduler_CreateOnly`, allocs/op | 33.0 | 33.0 | 100% | 100% to 100% | 0% |  |
| `Sonic_MarshalTask_Large`, ns/op | 2,427 | 2,433 | 100% | 99% to 102% | 28% |  |
| `Sonic_MarshalTask_Large`, B/op | 10,329 | 10,330 | 100% | 100% to 100% | 1% |  |
| `Sonic_MarshalTask_Large`, allocs/op | 7.00 | 7.00 | 100% | 100% to 100% | 0% |  |
| `Sonic_MarshalTask_Medium`, ns/op | 999 | 1,012 | 101% | 100% to 103% | 15% |  |
| `Sonic_MarshalTask_Medium`, B/op | 2,107 | 2,107 | 100% | 100% to 100% | 0% |  |
| `Sonic_MarshalTask_Medium`, allocs/op | 7.00 | 7.00 | 100% | 100% to 100% | 0% |  |
| `Sonic_MarshalTask_Small`, ns/op | 760 | 773 | 102% | 101% to 103% | 8% |  |
| `Sonic_MarshalTask_Small`, B/op | 1,091 | 1,091 | 100% | 100% to 100% | 0% |  |
| `Sonic_MarshalTask_Small`, allocs/op | 7.00 | 7.00 | 100% | 100% to 100% | 0% |  |
| `Sonic_UnmarshalTask_Large`, ns/op | 3,970 | 3,915 | 99% | 96% to 100% | 19% |  |
| `Sonic_UnmarshalTask_Large`, B/op | 19,694 | 19,692 | 100% | 100% to 100% | 0% |  |
| `Sonic_UnmarshalTask_Large`, allocs/op | 4.00 | 4.00 | 100% | 100% to 100% | 0% |  |
| `Sonic_UnmarshalTask_Medium`, ns/op | 1,177 | 1,191 | 101% | 99% to 104% | 14% |  |
| `Sonic_UnmarshalTask_Medium`, B/op | 3,129 | 3,129 | 100% | 100% to 100% | 0% |  |
| `Sonic_UnmarshalTask_Medium`, allocs/op | 4.00 | 4.00 | 100% | 100% to 100% | 0% |  |
| `Sonic_UnmarshalTask_Small`, ns/op | 820 | 835 | 102% | 99% to 106% | 9% |  |
| `Sonic_UnmarshalTask_Small`, B/op | 1,051 | 1,051 | 100% | 100% to 100% | 0% |  |
| `Sonic_UnmarshalTask_Small`, allocs/op | 4.00 | 4.00 | 100% | 100% to 100% | 0% |  |
| `StdJSON_MarshalTask_Large`, ns/op | 9,841 | 9,846 | 100% | 97% to 102% | 7% |  |
| `StdJSON_MarshalTask_Large`, B/op | 10,111 | 10,110 | 100% | 100% to 100% | 0% |  |
| `StdJSON_MarshalTask_Large`, allocs/op | 6.00 | 6.00 | 100% | 100% to 100% | 0% |  |
| `StdJSON_MarshalTask_Medium`, ns/op | 2,652 | 2,650 | 100% | 98% to 101% | 4% |  |
| `StdJSON_MarshalTask_Medium`, B/op | 2,041 | 2,041 | 100% | 100% to 100% | 0% |  |
| `StdJSON_MarshalTask_Medium`, allocs/op | 6.00 | 6.00 | 100% | 100% to 100% | 0% |  |
| `StdJSON_MarshalTask_Small`, ns/op | 1,651 | 1,658 | 100% | 100% to 102% | 4% |  |
| `StdJSON_MarshalTask_Small`, B/op | 1,048 | 1,048 | 100% | 100% to 100% | 0% |  |
| `StdJSON_MarshalTask_Small`, allocs/op | 6.00 | 6.00 | 100% | 100% to 100% | 0% |  |
| `StdJSON_UnmarshalTask_Large`, ns/op | 47,272 | 44,114 | 93% | 91% to 96% | 7% | better |
| `StdJSON_UnmarshalTask_Large`, B/op | 19,792 | 19,792 | 100% | 100% to 100% | 0% |  |
| `StdJSON_UnmarshalTask_Large`, allocs/op | 13.0 | 13.0 | 100% | 100% to 100% | 0% |  |
| `StdJSON_UnmarshalTask_Medium`, ns/op | 9,240 | 8,680 | 94% | 91% to 95% | 6% | better |
| `StdJSON_UnmarshalTask_Medium`, B/op | 3,152 | 3,152 | 100% | 100% to 100% | 0% |  |
| `StdJSON_UnmarshalTask_Medium`, allocs/op | 13.0 | 13.0 | 100% | 100% to 100% | 0% |  |
| `StdJSON_UnmarshalTask_Small`, ns/op | 3,952 | 3,847 | 97% | 95% to 99% | 3% |  |
| `StdJSON_UnmarshalTask_Small`, B/op | 1,024 | 1,024 | 100% | 100% to 100% | 0% |  |
| `StdJSON_UnmarshalTask_Small`, allocs/op | 13.0 | 13.0 | 100% | 100% to 100% | 0% |  |

## 5. What TLS costs

`TestRaftBench_GRPCWithTLS`: three clusters of three nodes in one process take turns,
90 times for a second each, with `fsyncOnCommit: false`. Three runs of each build on
each runner. What a build pays for TLS, as the benchmark says it: the median of the
nine runs, and the lowest and the highest of them.

| Compared with plaintext | base, tasks/s | head, tasks/s | base, processor time per task | head, processor time per task |
| --- | ---: | ---: | ---: | ---: |
| TLS between the nodes | -2.0% (-11.3% to +3.7%) | +0.0% (-7.8% to +9.5%) | -0.4% (-7.3% to +14.0%) | +3.5% (-3.1% to +8.6%) |
| TLS between the nodes and on the streams | -4.1% (-8.7% to +4.6%) | -1.5% (-14.6% to +7.5%) | +4.1% (+0.5% to +10.3%) | +5.1% (-3.4% to +8.3%) |

Head pays no more than base. A single run cannot tell either from nothing: the ranges
include zero, as they do in `docs/security/transport.md`. The absolute figures of the
same runs:

| Figure | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| Plaintext, tasks/s | 10,765 | 10,655 | 99% | 95% to 103% | 8% |  |
| Plaintext, processor time per task, µs | 235 | 231 | 98% | 92% to 105% | 6% |  |
| TLS between the nodes, tasks/s | 10,356 | 10,698 | 103% | 100% to 106% | 8% |  |
| TLS between the nodes, processor time per task, µs | 240 | 235 | 98% | 92% to 101% | 7% |  |
| TLS between the nodes and on the streams, tasks/s | 10,534 | 10,207 | 97% | 90% to 104% | 11% |  |
| TLS between the nodes and on the streams, processor time per task, µs | 238 | 240 | 101% | 93% to 110% | 10% |  |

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
| 01-sustained: create, 99th percentile, ms | 5.05 | 5.40 | 107% | 102% to 111% | 10% |  |
| 01-sustained: claim, median, ms | 1.22 | 1.27 | 104% | 100% to 109% | 15% |  |
| 01-sustained: claim, 99th percentile, ms | 9.21 | 9.51 | 103% | 103% to 103% | 11% |  |
| 01-sustained: result, median, ms | 0.982 | 1.01 | 103% | 100% to 109% | 21% |  |
| 01-sustained: result, 99th percentile, ms | 8.19 | 8.52 | 104% | 101% to 107% | 19% |  |
| 01-sustained: tasks completed | 12,485 | 12,496 | 100% | 100% to 100% | 0% |  |
| 01-sustained: processor time of the server per completed task, µs | 646 | 644 | 100% | 98% to 101% | 4% |  |
| 02-burst: create, median, ms | 0.231 | 0.234 | 101% | 99% to 102% | 8% |  |
| 02-burst: create, 99th percentile, ms | 13.0 | 11.9 | 91% | 75% to 127% | 38% |  |
| 02-burst: claim, median, ms | 0.957 | 0.967 | 101% | 93% to 106% | 13% |  |
| 02-burst: claim, 99th percentile, ms | 11.5 | 11.1 | 96% | 82% to 123% | 17% |  |
| 02-burst: result, median, ms | 0.43 | 0.484 | 113% | 99% to 121% | 34% |  |
| 02-burst: result, 99th percentile, ms | 13.9 | 12.3 | 89% | 79% to 106% | 33% |  |
| 02-burst: tasks completed | 10,001 | 9,999 | 100% | 100% to 100% | 0% |  |
| 02-burst: processor time of the server per completed task, µs | 936 | 925 | 99% | 98% to 101% | 10% |  |
| 03-many-workers: create, median, ms | 0.207 | 0.206 | 100% | 99% to 100% | 3% |  |
| 03-many-workers: create, 99th percentile, ms | 8.16 | 8.07 | 99% | 90% to 106% | 24% |  |
| 03-many-workers: claim, median, ms | 1.35 | 1.35 | 100% | 93% to 106% | 19% |  |
| 03-many-workers: claim, 99th percentile, ms | 11.9 | 11.8 | 99% | 92% to 110% | 13% |  |
| 03-many-workers: result, median, ms | 1.11 | 1.12 | 101% | 92% to 106% | 17% |  |
| 03-many-workers: result, 99th percentile, ms | 11.4 | 11.1 | 97% | 92% to 100% | 13% |  |
| 03-many-workers: tasks completed | 19,988 | 19,986 | 100% | 100% to 100% | 0% |  |
| 03-many-workers: processor time of the server per completed task, µs | 568 | 565 | 100% | 99% to 101% | 3% |  |
| 04-prefill: create, median, ms | 8.57 | 8.60 | 100% | 99% to 101% | 6% |  |
| 04-prefill: create, 99th percentile, ms | 44.5 | 43.6 | 98% | 97% to 99% | 5% |  |
| 04-prefill: creates/s | 16,585 | 16,729 | 101% | 100% to 102% | 7% |  |
| 05-mixed-priorities: create, median, ms | 0.244 | 0.24 | 99% | 98% to 99% | 5% |  |
| 05-mixed-priorities: create, 99th percentile, ms | 12.5 | 13.8 | 111% | 102% to 118% | 14% |  |
| 05-mixed-priorities: claim, median, ms | 0.916 | 1.02 | 111% | 96% to 130% | 22% |  |
| 05-mixed-priorities: claim, 99th percentile, ms | 15.0 | 15.5 | 103% | 99% to 107% | 13% |  |
| 05-mixed-priorities: result, median, ms | 0.619 | 0.666 | 108% | 88% to 127% | 21% |  |
| 05-mixed-priorities: result, 99th percentile, ms | 12.6 | 13.3 | 106% | 102% to 110% | 16% |  |
| 05-mixed-priorities: tasks completed | 24,995 | 24,983 | 100% | 100% to 100% | 0% |  |
| 05-mixed-priorities: processor time of the server per completed task, µs | 648 | 631 | 97% | 96% to 99% | 3% |  |
| 05-mixed-priorities: wait in the queue, median, ms | 2.29 | 2.47 | 108% | 83% to 150% | 20% |  |
| 06-delayed: create, median, ms | 0.22 | 0.221 | 100% | 99% to 102% | 4% |  |
| 06-delayed: create, 99th percentile, ms | 14.4 | 15.1 | 105% | 100% to 112% | 41% |  |
| 06-delayed: claim, median, ms | 1.24 | 1.16 | 94% | 87% to 99% | 13% |  |
| 06-delayed: claim, 99th percentile, ms | 21.3 | 24.2 | 113% | 103% to 123% | 27% |  |
| 06-delayed: result, median, ms | 1.65 | 1.44 | 87% | 78% to 98% | 24% |  |
| 06-delayed: result, 99th percentile, ms | 30.7 | 33.8 | 110% | 102% to 118% | 35% |  |
| 06-delayed: tasks completed | 11,195 | 11,246 | 100% | 100% to 101% | 2% |  |
| 06-delayed: processor time of the server per completed task, µs | 1,056 | 1,058 | 100% | 99% to 101% | 5% |  |
| 06-delayed: wait in the queue, median, ms | 54.3 | 51.8 | 95% | 91% to 102% | 25% |  |

The scenarios create at a set rate, so their figures are the times of the requests.
The processor time of the server is that of its process from its start to the end of
the scenario, for each task that it completed. No request failed, and every check
passed. k6 could not start some iterations in time
with the virtual users that the scenarios give it. The largest number of a run:

| Scenario | build | requests that failed, % | checks passed, % | iterations dropped |
| --- | --- | ---: | ---: | ---: |
| 01-sustained | base | 0 | 100 | 0 |
| 01-sustained | head | 0 | 100 | 0 |
| 02-burst | base | 0 | 100 | 192 |
| 02-burst | head | 0 | 100 | 222 |
| 03-many-workers | base | 0 | 100 | 42 |
| 03-many-workers | head | 0 | 100 | 0 |
| 04-prefill | base | 0 | 100 | 0 |
| 04-prefill | head | 0 | 100 | 0 |
| 05-mixed-priorities | base | 0 | 100 | 3 |
| 05-mixed-priorities | head | 0 | 100 | 57 |
| 06-delayed | base | 0 | 100 | 0 |
| 06-delayed | head | 0 | 100 | 259 |

## What got better or worse

### Better, beyond the spread

| Figure | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| The full cycle: allocations per task | 270 | 269 | 99.6% | 100% to 100% | 0% | better |
| `GCPressure_ClaimSubmitCycle`, allocs/op | 141 | 137 | 97% | 97% to 97% | 0% | better |
| `HTTP_CreateClaimComplete`, allocs/op | 335 | 332 | 99.1% | 99% to 99% | 0% | better |
| `IdleDelivery/worker-stream/slots=1000`, allocs/op | 388 | 383 | 98.7% | 99% to 99% | 1% | better |
| `Scheduler_CreateClaimComplete`, allocs/op | 141 | 137 | 97% | 97% to 97% | 0% | better |
| `StdJSON_UnmarshalTask_Large`, ns/op | 47,272 | 44,114 | 93% | 91% to 96% | 7% | better |
| `StdJSON_UnmarshalTask_Medium`, ns/op | 9,240 | 8,680 | 94% | 91% to 95% | 6% | better |

- **One allocation less for a task in the full cycle** (271.0 to 269.8, 269.7 to
  268.6 and 268.9 to 267.8 on the three runners, and never more than 0.5 apart from
  turn to turn). The worker client of v0.9.0 wrote the end of the lease of every task
  as a text, for `Task.LeaseUntil`, which v0.9.0 had deprecated. Head has removed the
  field (`4aefd0c73`, "remove what v0.9.0 deprecated"). The allocation profiles show it:
  `time.Time.Format` made 2.0 to 2.3 objects for a task in base and 1.0 to 1.1 in head,
  on all three runners. The rest is the next cause, for the results that travel alone
  on a stream: `storeUploads` made 0.3 objects for a task in base. With claims of 32
  tasks nothing changes (201 and 201), because v0.9.0 wrote that text once for a claim
  and the results travel together.
- **Three to five allocations less for a result that goes through the service**
  (`Scheduler_CreateClaimComplete` and `GCPressure_ClaimSubmitCycle` 141 to 137,
  `HTTP_CreateClaimComplete` 335 to 332, `IdleDelivery` with a thousand slots 388 to
  383). In v0.9.0 `resultsService.Submit` called `storeUploads` for every result, with
  or without files, and that function made a wait group, a channel, a mutex and an
  error for the goroutines that store files. Head takes no files with a result
  (`af346bd73`), and the function is gone: it is in the allocation profile of the
  benchmarks of base and not in that of head. The time for an operation did not
  change (99% to 101%).
- **`encoding/json` decodes a task 6% to 7% faster** (`StdJSON_UnmarshalTask_Medium`
  and `_Large`; `_Small` 3%, within its spread). This is no change of codeQ. The
  benchmark, `domain.Task` and its methods are the same in both builds, and so is Go.
  The CPU profiles put the difference into `encoding/json.checkValid`, which took 14.3
  µs for an operation in base and 11.4 µs in head on one runner, and 20.5 µs and 17.5
  µs on another. What differs is where that loop lies in the binary. The decoder that
  the server uses (`Sonic_UnmarshalTask_*`) is at 100%.

### Worse, beyond the spread

Nothing.

### Within the spread

These lean the same way on every runner without leaving the spread. Each was looked
at, because three runners that agree can be right.

- **A single node in a process of its own, over gRPC.** With one shard head did 97%,
  98% and 99% of the tasks per second of base on the three runners, and its server
  used 3%, 3% and 1% more processor time for a task; with four shards 95% to 99%. These
  are medians of three turns that were 2% to 5% apart. The full cycle measures the
  same path with five turns and exact counts, and says that nothing changed: 99.4%,
  100.1% and 100.1% of the processor time for a task, and 99.6% to 100.7% for the
  server alone. Function by function (`scripts/funcs.py`, which is `go tool pprof -top
  -diff_base` for a task and the median of five turns) no function costs more in head
  on two runners: the largest differences are 1.4 µs of 105 to 229 µs, and they are in
  other functions on each runner. For a task nothing changed on that path between the
  two refs but this: the requests of a create moved from `pkg/domain` to
  `internal/core/task` under other names, a result no longer passes the code for files,
  and a create no longer looks for its idempotency key in the form of v0.5.15, which a
  create without a key never did. The streams lost their names of before v0.9.0, which
  costs once for a stream.
- **The times of k6 at the 99th percentile** are 3% to 13% longer in head in the
  scenarios 01, 05 and 06 and 1% to 11% shorter in 02 and 03, with turns that are 10%
  to 41% apart. Pair by pair, the same turn of both builds on the same runner, head was
  slower in 79 of 144 at the 99th percentile, in 71 of 144 at the 95th and in 71 of
  144 at the median. That is a coin.
- **Blocks read for a task from the backlog.** Head read more than base on all six
  runners with the IDs of the server (1% to 6%), and on five of six with random IDs
  (-2% to +4%). It is beyond the spread on one runner (1.16 to 1.19 in the runs of
  base, 1.23 to 1.25 in those of head). The tasks per second and the time of a claim
  are the same. No cause was found. The code that creates, claims and completes a task
  in the store is the same in both builds: the nine files of the store that changed
  lost the lookup of idempotency keys of v0.5.15, a helper for the files of a result
  and some names, and gained what a topic needs; no line of a claim or of a result
  changed. The benchmark and its helpers are identical, and so is Pebble. The count is
  that of the cache of the whole store (`BlockCache.Misses`), so it also depends on
  what else read from the store during the turns, and the benchmark does not say how
  far the compactions were when the claims began.
- **Three nodes on the runner's own disk**: HTTP with the syncs 94% (89% to 98%), four
  shards 96% to 99%. The turns of one build are 11% to 40% apart there. On the disks in
  memory, where they are 3% and 4% apart, HTTP with the syncs is at 100% and 101%.

## What was not measured

- **The k6 scenarios at their own length.** Five minutes each for four of them is 23
  minutes for one turn of one build, and two builds need two turns at least. They ran
  for 25 seconds each, with the rates and the virtual users that they have.
- **The backlog under a memory limit**, which is how the table of the page was taken:
  600 MB for a process that only claimed, on stores that another process had filled.
  The benchmark of the repository fills its stores itself, and the kernel ended it
  while it did that, in both builds alike: with 600 MB in all four runs on each of
  three runners, within three minutes, and with 1 GB in all four runs on each of three
  more, within two (`Memory cgroup out of memory`, with 608 MB and 1,040 MB of memory
  of its own). So `TestBacklogBench` needs more than 1 GB while it plants two million
  tasks, and its figures here are from runners where most of both stores fit into the
  page cache.
- **The other rows of the table about the IDs**: creates per second, the whole cycle
  and its processor time, with four million tasks in the store and random IDs from
  the server. They came from a harness with a switch in the server that gives random
  IDs, and neither is in the repository. `TestBacklogBench` is the command of the page,
  and it compares the two kinds of ID inside one build.
- **"Several shards" without the additional thread, and with a CPU limit.** These two
  describe a setting of the operator (`GOMAXPROCS`, a limit of the container), not a
  build, and would have been 26 more clusters to start in every turn. The columns
  "with" are what a server does by itself.
- **"A sync per entry"**, the column of the page for v0.7.0 and before. Neither build
  does that.
- **The figures of a Mac** on the page (a create after 32 ms). The runners are Linux.
- **TLS with `fsyncOnCommit: true`.** The benchmark does not have it.
- **A sync under load on the runners of the other parts.** Every runner has the time
  of a sync alone; the three of `cluster` have it under load.
- **Benchmarks outside the six groups**: `TestRaftBench_VsSingleNode`,
  `TestRaftBench_AnswersWithoutACommit`, `TestRaftBench_MultiShardScale`, the two
  `TestRaftProfile_*`, `TestKeyWalkBench` and `TestRetentionWalkBench` of the store,
  `TestReproDelayedResultFailures` (which reproduces a defect and has no figure), and
  the `Benchmark*` functions of other packages.

## How to run it again

The branch `trial/perf-full` stays on the remote for this. It has the workflow, the
script `.github/perf/perf.sh`, and the two refs in `.github/perf/refs`:

```
base=v0.9.0
head=186901072303d051696dcbb7039a84d5a1b4df1e
```

A ref is a tag, a branch (`origin/main`) or a commit. For another pair, change a line
and push. A push to the branch starts the run, and a push while a run is going ends
that run:

```bash
git fetch origin
git worktree add ../perf-full trial/perf-full && cd ../perf-full
# edit .github/perf/refs: head=v1.0.0-rc.2
git commit -am "ci: measure v0.9.0 and v1.0.0-rc.2"
git push origin "HEAD:refs/heads/trial/perf-full"
```

The run takes about 80 minutes on 15 runners, twelve of them at a time. Then, in a
directory of your own with the scripts of `.github/perf/read/` as `scripts/`:

```bash
bash scripts/fetch.sh <run id>          # each artifact into raw/<run id>/<artifact>/
python3 -I scripts/collect.py raw/<run id> > work/values.jsonl
python3 -I scripts/split.py raw/<run id> > work/split.jsonl     # needs go, for "go tool pprof"
python3 -I scripts/report.py work/values.jsonl work/split.jsonl work/tables
python3 -I scripts/assemble.py RESULTS.in.md work/tables RESULTS.md
python3 -I scripts/funcs.py raw/<run id>/perf-node-a cycle-counted cpu   # function by function
```

`work/tables/all.md` has every figure of every runner, `flagged.md` what is beyond the
spread, and `leaning.md` what leans one way on every runner. The text between the
tables of this file is in `RESULTS.in.md`, and is about this pair. The scripts are on
the branch, in `.github/perf/read/`.

- **A commit message with `[smoke]`** runs one short turn of every part, in about
  fifteen minutes, to try the rig after a change. One with `[only node]` (or `k6`,
  `ids`, `cluster`, `procs`; several are fine) runs that part alone.
- **The workflow copies two files into the tree of each build** before it compiles the
  benchmarks: `zz_perf_test.go` (the full cycle with the counts of the process) and
  `zz_perf_processes_test.go` (the servers in processes of their own, which read
  `/readyz`, `/metrics` and `/v1/codeq/raft/status` and nothing else). They use helpers
  of the benchmarks of the repository: `profileFullCycle`, `runGRPCCycle`,
  `grpcWarmup`, `newSmartClient` and `smartPostRaw`. A ref that renames one of them
  fails in the step "Build", and the file has to follow.
- **Both builds are compiled with the Go of the branch**, which is `.go-version` of
  `trial/perf-full`, 1.26.12 today. For a ref that needs a newer one, change that file
  in the same commit.
- **The artifacts are kept for 30 days.**
