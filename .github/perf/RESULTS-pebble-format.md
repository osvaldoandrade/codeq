# The format of the stores: main and pull request 1026, side by side

Whether the newer Pebble format of the stores makes anything slower or faster,
measured on GitHub-hosted runners on 2026-12-30:

| | Ref | Commit |
| --- | --- | --- |
| base | `origin/main` | `a4e094824c8edb888fc0678e8f9c523408903a14` |
| head | pull request #1026, `refactor/pebble-format` | `53b22a08f924ed72ada1fcb07dae3686df13c213` |

Head is base and one commit. It changes one constant, `datadir.PebbleFormat`, from
`FormatMostCompatible` to `FormatVirtualSSTables`, and the test of it. Every store of
codeQ is opened with that format: the store of the tasks of each shard, and the store
of the Raft log.

With Pebble 1.1.5, which both builds have, the format decides how a table is written.
Base writes tables in the format `RocksDBv2`. Head writes them in `Pebblev4`, which
marks in every table the keys that a newer key of the same table has made obsolete,
and keeps a property for each block that says whether all of its keys are. The other
things that the newer formats allow are switched on by the caller, and codeQ switches
none of them on: no value blocks, no collectors of its own, no `SingleDelete`, no
`DeleteSized`, no ingestion of tables.

## In short

**Nothing gets faster. Reads that go to the tables get a little slower, and
everything else is the same.**

- **One figure of throughput is worse beyond the spread: claims from a long backlog
  with random IDs, 97% of base** (94% to 99% on six runners). With the IDs of the
  server the same claims are at 97% too (93% to 98%), lower on all six runners and
  beyond the spread on one of them.
- **The cause is in Pebble, and it is small.** For a table of the newer format, a read
  that opens the table first sets up a filter for the keys that the table marks as
  obsolete. A table of the older format has no such keys, and the step is not taken.
  In the CPU profiles of the backlog, opening tables for a read costs 0.5 to 1.0 µs
  more for a task that is claimed and completed, and that is the 1.4% to 2.1% of
  processor time that such a task costs more.
- **The same cost is in every read of a table**, and elsewhere it stays inside the
  spread: creates at saturation are at 96% to 99% for every number of producers, and
  the benchmark of creates alone needs 3% more time for one.
- **The store writes what it wrote before.** The bytes that a process has written to
  the disk for a task are the same in the full cycle (100%, and 99% in batches) and in
  all twelve cases of servers in processes of their own (100%). A backlog is planted
  with as many flushes and compactions, and a table is within 0.3% of its size. While
  a backlog with the IDs of the server is claimed, the compactions of head wrote 5%
  less, which [section 1](#1-the-store-by-itself) does not take for a gain.
- **A whole task is no slower**: one node 100%, three nodes with the syncs 98% to 101%
  on the disks that take a set time, servers in processes of their own 98% to 101%.

| Figure | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| A single node over gRPC, tasks/s | 25,761 | 25,741 | 100% | 99% to 101% | 5% |  |
| Its processor time for a task, µs | 144 | 144 | 100% | 100% to 100% | 1% |  |
| Its allocations for a task | 269 | 269 | 100% | 100% to 100% | 0% |  |
| What it has written to the disk for a task, bytes | 2,827 | 2,825 | 100% | 100% to 100% | 0% |  |
| The same in batches, tasks/s | 36,385 | 36,623 | 101% | 100% to 102% | 0% |  |
| Three nodes over gRPC with the syncs, a disk of 0.3 ms, tasks/s | 8,316 | 8,171 | 98% | 96% to 100% | 4% |  |
| Three nodes over HTTP with the syncs, a disk of 0.3 ms, tasks/s | 1,180 | 1,185 | 100% | 100% to 101% | 3% |  |
| Three nodes in processes, four shards, gRPC, tasks/s | 8,250 | 8,161 | 99% | 97% to 100% | 2% |  |
| A node that was away, HTTP and one shard: caught up after, s | 1.84 | 1.85 | 101% | 99% to 102% | 8% |  |
| Claims from a backlog, IDs of the server, tasks/s | 24,657 | 23,914 | 97% | 93% to 98% | 3% |  |
| Claims from a backlog, random IDs, tasks/s | 19,669 | 19,104 | 97% | 94% to 99% | 8% | worse |
| Creates over REST, creates/s | 14,341 | 14,197 | 99% | 97% to 100% | 0% |  |
| Creates over the stream, 64 at once, creates/s | 81,789 | 79,697 | 97% | 96% to 98% | 4% |  |

## How it was measured

The rig is that of [RESULTS.md](RESULTS.md), which describes it in full: the workflow
`.github/workflows/zz-perf-full.yml` of the branch `trial/perf-full` builds both
refs on a runner and runs them in turns, base first in the odd rounds and head first
in the even ones. The run is
[52728985990](https://github.com/osvaldoandrade/codeq/actions/runs/52728985990) (79
minutes), with the four parts that touch the disk and the store on three runners
each: `node` (one node in the process of the benchmark), `cluster` (three nodes in one
process), `procs` (servers in processes of their own) and `ids` (the backlog). `k6`
was left out. A second run,
[52738157789](https://github.com/osvaldoandrade/codeq/actions/runs/52738157789), took
the backlog again on three more runners (`ids-a2`, `ids-b2`, `ids-c2`), with one more
turn of each build under a CPU profile.

- **The tables.** The figure of a runner is the median of its turns. *base* and *head*
  are the geometric means of the three runners' medians, so *head / base* is the
  geometric mean of the runners' percentages, and *on the runners* has the lowest and
  the highest of them. *Spread* says how far the turns of one build were apart on one
  runner: the highest minus the lowest, as a share of the median, for the build where
  that is larger; the table has the median of the three runners.
- **Worse, better, more or less.** A figure is marked when head differs from base by
  more than that runner's spread on at least two runners, in the same direction. A
  count that is neither good nor bad, of compactions for example, is marked *more* or
  *less*.
- **What the store did** is measured in three ways. `TestPerfBacklogStore` of the rig
  is `TestBacklogBench` with ten turns, and prints the metrics of Pebble: flushes,
  compactions, the bytes that they and the log wrote, the blocks that the cache had
  and had not, the tables and the size of the store. The full cycle counts the bytes
  that its process had written to the disk in its window (`/proc/self/io`). The
  servers in processes of their own have the same count for each of them, and the
  size of their stores from `/metrics` (`codeq_pebble_disk_usage_bytes`).
- **The disk.** `/` was remounted with `barrier=1`. The two slower disks are `null_blk`
  devices in memory with ext4, which take 0.3 ms and 1 ms for every read and write.

### The runners

All have 4 virtual processors and 16 GB.

| Runner | Processor | Processors | Memory | Kernel | A sync alone: a file that grows | one that has its size |
| --- | --- | ---: | ---: | --- | ---: | ---: |
| cluster-a | AMD EPYC 9V74 80-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.33 ms (0.30 to 0.37) | 0.12 ms (0.12 to 0.14) |
| cluster-b | AMD EPYC 9V74 80-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.38 ms (0.34 to 0.44) | 0.14 ms (0.12 to 0.15) |
| cluster-c | AMD EPYC 7763 64-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.34 ms (0.31 to 0.38) | 0.07 ms (0.07 to 0.08) |
| ids-a | AMD EPYC 7763 64-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.33 ms (0.29 to 0.36) | 0.07 ms (0.07 to 0.07) |
| ids-a2 | AMD EPYC 7763 64-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.37 ms (0.33 to 0.42) | 0.08 ms (0.07 to 0.09) |
| ids-b | AMD EPYC 9V74 80-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.32 ms (0.30 to 0.36) | 0.13 ms (0.12 to 0.14) |
| ids-b2 | AMD EPYC 9V74 80-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.33 ms (0.31 to 0.36) | 0.13 ms (0.12 to 0.14) |
| ids-c | INTEL(R) XEON(R) PLATINUM 8573C | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.47 ms (0.42 to 0.51) | 0.12 ms (0.12 to 0.13) |
| ids-c2 | Intel(R) Xeon(R) 6975P-C | 4 | 16 GB | Linux 7.0.0-1021-aws | 0.19 ms (0.18 to 0.20) | 0.03 ms (0.03 to 0.03) |
| node-a | AMD EPYC 9V74 80-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.32 ms (0.29 to 0.36) | 0.13 ms (0.12 to 0.14) |
| node-b | Intel(R) Xeon(R) 6975P-C | 4 | 16 GB | Linux 7.0.0-1021-aws | 0.21 ms (0.20 to 0.22) | 0.04 ms (0.03 to 0.04) |
| node-c | Intel(R) Xeon(R) 6975P-C | 4 | 16 GB | Linux 7.0.0-1021-aws | 0.20 ms (0.19 to 0.20) | 0.03 ms (0.03 to 0.03) |
| procs-a | AMD EPYC 9V74 80-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.36 ms (0.33 to 0.41) | 0.13 ms (0.12 to 0.14) |
| procs-b | AMD EPYC 9V74 80-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.30 ms (0.28 to 0.33) | 0.11 ms (0.11 to 0.12) |
| procs-c | AMD EPYC 9V74 80-Core Processor | 4 | 16 GB | Linux 7.0.0-1024-azure | 0.32 ms (0.29 to 0.36) | 0.11 ms (0.11 to 0.12) |

*A sync alone* is the median of a thousand `fdatasync` calls, each after a write of
4 KiB, with nothing else going on; the middle half of them is in brackets.

## 1. The store by itself

`TestBacklogBench`: two stores with a backlog of two million tasks, one with the IDs
of the server and one with random IDs, and 64 workers that claim and complete for
twenty turns of two seconds, with `fsyncOnCommit: true` on the runner's own disk. No
server and no network. Three runs of each build on each of six runners.

| Figure | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| IDs that begin with the time: tasks/s | 24,657 | 23,914 | 97% | 93% to 98% | 3% |  |
| IDs that begin with the time: blocks read for a task | 1.05 | 1.04 | 99% | 95% to 104% | 8% |  |
| IDs that begin with the time: a claim, median, ms | 1.06 | 1.08 | 101% | 99% to 102% | 3% |  |
| IDs that begin with the time: a claim, 99th percentile, ms | 6.75 | 6.81 | 101% | 94% to 108% | 12% |  |
| Random IDs: tasks/s | 19,669 | 19,104 | 97% | 94% to 99% | 8% | worse |
| Random IDs: blocks read for a task | 2.70 | 2.71 | 100% | 98% to 102% | 5% |  |
| Random IDs: a claim, median, ms | 1.30 | 1.33 | 102% | 101% to 103% | 3% |  |
| Random IDs: a claim, 99th percentile, ms | 7.59 | 8.02 | 106% | 102% to 115% | 12% |  |

What Pebble did meanwhile, from `TestPerfBacklogStore`: the same two stores and ten
turns, two runs of each build on each of the six runners. While the backlog was
claimed and completed:

| While the backlog is claimed | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| IDs that begin with the time: tasks/s | 25,435 | 24,974 | 98% | 94% to 101% | 5% |  |
| IDs that begin with the time: blocks read for a task | 3.64 | 3.69 | 101% | 98% to 105% | 4% |  |
| IDs that begin with the time: blocks from the cache for a task | 14.1 | 14.2 | 100.6% | 100% to 101% | 1% | more |
| IDs that begin with the time: bytes that the store wrote for a task | 5,330 | 5,189 | 97% | 95% to 100% | 3% | better |
| IDs that begin with the time: – into its log | 1,910 | 1,910 | 100.0% | 100% to 100% | 0% | worse |
| IDs that begin with the time: – by flushes | 449 | 451 | 100% | 98% to 103% | 3% |  |
| IDs that begin with the time: – by compactions | 2,965 | 2,824 | 95% | 92% to 99% | 6% | better |
| IDs that begin with the time: flushes | 57.4 | 57.1 | 99% | 96% to 107% | 9% |  |
| IDs that begin with the time: compactions | 127 | 120 | 94% | 87% to 103% | 8% | less |
| IDs that begin with the time: – that only move a table | 18.4 | 17.8 | 97% | 74% to 121% | 17% | less |
| IDs that begin with the time: – that only delete | 0 | 0 | – | – | 0% |  |
| IDs that begin with the time: – that only drop tombstones | 0 | 0 | – | – | 0% |  |
| IDs that begin with the time: tables at the end | 307 | 309 | 100% | 100% to 101% | 2% |  |
| IDs that begin with the time: – in level 0 | 246 | 247 | 100% | 99% to 102% | 3% |  |
| IDs that begin with the time: tombstones at the end | 347,630 | 411,708 | 118% | 72% to 201% | 45% |  |
| IDs that begin with the time: the store at the end, MB | 782 | 782 | 100% | 98% to 103% | 3% |  |
| Random IDs: tasks/s | 20,227 | 20,004 | 99% | 96% to 103% | 3% |  |
| Random IDs: blocks read for a task | 6.22 | 6.28 | 101.0% | 98% to 104% | 3% | worse |
| Random IDs: blocks from the cache for a task | 17.7 | 17.6 | 99% | 98% to 101% | 3% |  |
| Random IDs: bytes that the store wrote for a task | 7,881 | 7,881 | 100% | 98% to 105% | 3% |  |
| Random IDs: – into its log | 1,910 | 1,910 | 100% | 100% to 100% | 0% |  |
| Random IDs: – by flushes | 529 | 519 | 98% | 95% to 101% | 4% |  |
| Random IDs: – by compactions | 5,439 | 5,450 | 100% | 98% to 107% | 5% |  |
| Random IDs: flushes | 47.4 | 45.5 | 96% | 92% to 100% | 6% | less |
| Random IDs: compactions | 110 | 108 | 99% | 95% to 102% | 8% |  |
| Random IDs: – that only move a table | 1.25 | 0.5 | 25% | 0% to 100% | 200% |  |
| Random IDs: – that only delete | 0 | 0 | – | – | 0% |  |
| Random IDs: – that only drop tombstones | 0 | 0 | – | – | 0% |  |
| Random IDs: tables at the end | 163 | 163 | 100% | 97% to 104% | 5% |  |
| Random IDs: – in level 0 | 7.23 | 7.69 | 106% | 65% to 146% | 29% | more |
| Random IDs: tombstones at the end | 415,496 | 430,074 | 104% | 91% to 114% | 9% |  |
| Random IDs: the store at the end, MB | 950 | 943 | 99.3% | 99% to 100% | 1% | less |

While it was planted, two million tasks in batches of 250:

| While the backlog is planted | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| IDs that begin with the time: bytes that the store wrote for a task | 1,343 | 1,344 | 100% | 99% to 101% | 1% |  |
| IDs that begin with the time: – into its log | 590 | 590 | 100.0% | 100% to 100% | 0% | better |
| IDs that begin with the time: – by flushes | 312 | 313 | 100.1% | 100% to 100% | 0% | worse |
| IDs that begin with the time: – by compactions | 441 | 441 | 100% | 96% to 102% | 2% |  |
| IDs that begin with the time: flushes | 79.0 | 79.0 | 100% | 100% to 100% | 0% |  |
| IDs that begin with the time: compactions | 65.5 | 65.9 | 100.6% | 99% to 102% | 1% | more |
| IDs that begin with the time: – that only move a table | 10.0 | 10.0 | 100% | 100% to 100% | 0% |  |
| IDs that begin with the time: tables at the end | 313 | 313 | 100% | 100% to 100% | 0% |  |
| IDs that begin with the time: the store at the end, MB | 683 | 685 | 100.4% | 100% to 101% | 1% | more |
| Random IDs: bytes that the store wrote for a task | 3,198 | 3,212 | 100% | 100% to 102% | 1% |  |
| Random IDs: – into its log | 590 | 590 | 100% | 100% to 100% | 0% |  |
| Random IDs: – by flushes | 341 | 340 | 99.7% | 100% to 100% | 0% | better |
| Random IDs: – by compactions | 2,268 | 2,282 | 101% | 100% to 103% | 1% |  |
| Random IDs: flushes | 79.0 | 79.0 | 100% | 100% to 100% | 0% |  |
| Random IDs: compactions | 336 | 337 | 100% | 99% to 102% | 3% |  |
| Random IDs: – that only move a table | 0 | 0 | 0% | 0% to 0% | 0% |  |
| Random IDs: tables at the end | 120 | 120 | 100% | 99% to 103% | 4% |  |
| Random IDs: the store at the end, MB | 727 | 727 | 100% | 99% to 101% | 0% |  |

The two formats give the same store. After the planting both builds have the same
tables in the same levels: with the IDs of the server 313 tables, about 277 of them
in level 0, after 79 flushes and 66 compactions; with random IDs 120 tables after 79
flushes and 336 compactions. No table has value blocks and none is virtual. A flush
writes 0.1% more for a task with the IDs of the server and 0.3% less with random IDs,
which is what a table of the newer format differs by in size.

While the backlog with the IDs of the server is claimed, the compactions of head wrote
5% less for a task (92% to 99% on the six runners), in 6% fewer compactions. With
random IDs they wrote the same. No reason for it shows in the store: its levels and
its size are the same at the end of the turns, and so are its flushes. The benchmark
closes a store after every turn of two seconds, and what a compaction does while the
store closes is not counted, so a compaction that starts a moment later is missing
from the count without being missing from the work.

## 2. One node

`TestProfile_FullCycle`: 32 producers and 128 worker slots over gRPC, one task per
request, `fsyncOnCommit: false`, 20 seconds. Seven turns.

| Figure | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| Single node over gRPC, tasks/s | 25,761 | 25,741 | 100% | 99% to 101% | 5% |  |

The same with the processor time, the allocations and the bytes written to the disk of
the process, counted over its window and divided by the tasks that the window
completed. The CPU and allocation profiles divide the first two between the server
and the Go clients. Five turns.

| Figure | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| Tasks/s | 25,687 | 25,759 | 100% | 99% to 102% | 1% |  |
| Processor time per task, µs | 144 | 144 | 100% | 100% to 100% | 1% |  |
| – the server, µs | 103 | 104 | 101% | 100% to 102% | 2% |  |
| – the Go clients, µs | 28.5 | 28.2 | 99% | 96% to 101% | 8% |  |
| – collector and scheduler, µs | 11.8 | 12.2 | 103% | 103% to 104% | 10% |  |
| Allocations per task | 269 | 269 | 100% | 100% to 100% | 0% |  |
| – the server | 202 | 202 | 100% | 99% to 101% | 2% |  |
| – the Go clients | 67.0 | 67.1 | 100% | 99% to 102% | 6% |  |
| Allocated per task, kB | 22.0 | 22.0 | 100% | 100% to 100% | 0% |  |
| – the server, kB | 17.0 | 16.9 | 100% | 100% to 100% | 1% |  |
| – the Go clients, kB | 5.05 | 5.08 | 101% | 100% to 101% | 3% |  |
| Written to the disk per task, bytes | 2,827 | 2,825 | 100% | 100% to 100% | 0% |  |

In batches (`PHASE8_SHARDS=4 PHASE6_BATCH=32 PHASE6_PROD_BATCH=8`):

| Figure | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| Tasks/s | 36,385 | 36,623 | 101% | 100% to 102% | 0% |  |
| Processor time per task, µs | 98.1 | 97.7 | 100% | 99% to 100% | 1% |  |
| – the server, µs | 76.7 | 76.7 | 100% | 99% to 101% | 2% |  |
| – the Go clients, µs | 11.3 | 11.3 | 100% | 98% to 102% | 8% |  |
| – collector and scheduler, µs | 10.0 | 9.87 | 98% | 95% to 103% | 6% |  |
| Allocations per task | 201 | 202 | 100% | 100% to 100% | 0% |  |
| – the server | 165 | 165 | 100% | 100% to 100% | 1% |  |
| – the Go clients | 36.4 | 36.7 | 101% | 100% to 102% | 4% |  |
| Allocated per task, kB | 25.8 | 25.8 | 100% | 100% to 100% | 1% |  |
| – the server, kB | 21.8 | 21.8 | 100% | 100% to 100% | 1% |  |
| – the Go clients, kB | 3.98 | 3.99 | 100% | 100% to 101% | 3% |  |
| Written to the disk per task, bytes | 2,699 | 2,665 | 99% | 98% to 100% | 2% |  |

`TestProfile_FullCycleKeyed`, three turns:

| Figure | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| With a concurrency key on every task, tasks/s | 23,617 | 23,535 | 100% | 99% to 100% | 1% |  |

The streams at saturation (`TestSaturation_ProducerStreamPath`,
`TestSaturation_StreamPath`), six seconds for each number of callers or slots, five
turns:

| Producer stream, creates/s | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| 1 at once | 13,380 | 13,278 | 99% | 99% to 100% | 3% |  |
| 4 at once | 38,143 | 37,742 | 99% | 99% to 99% | 2% |  |
| 16 at once | 66,955 | 66,033 | 99% | 97% to 100% | 2% |  |
| 32 at once | 77,243 | 75,891 | 98% | 97% to 99% | 6% |  |
| 64 at once | 81,789 | 79,697 | 97% | 96% to 98% | 4% |  |
| 128 at once | 86,240 | 85,491 | 99% | 99% to 100% | 3% |  |
| 256 at once | 88,652 | 87,397 | 99% | 98% to 99% | 5% |  |
| 512 at once | 90,365 | 86,844 | 96% | 94% to 99% | 7% |  |

| Worker stream, tasks/s | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| 1 slot | 749 | 751 | 100% | 100% to 101% | 4% |  |
| 4 slots | 2,435 | 2,455 | 101% | 100% to 102% | 3% |  |
| 16 slots | 6,827 | 6,815 | 100% | 99% to 101% | 3% |  |
| 32 slots | 10,368 | 10,399 | 100% | 99% to 101% | 4% |  |
| 64 slots | 14,988 | 14,868 | 99% | 98% to 100% | 4% |  |
| 128 slots | 19,571 | 19,378 | 99% | 97% to 101% | 5% |  |
| 256 slots | 24,707 | 24,450 | 99% | 96% to 101% | 5% |  |
| 512 slots | 16,571 | 16,668 | 101% | 97% to 106% | 5% |  |

Stream against REST (`TestProducerThroughput_*`, `TestThroughput_*`), 32 at once for
six seconds, five turns:

| Figure | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| Creates over REST, creates/s | 14,341 | 14,197 | 99% | 97% to 100% | 0% |  |
| Creates over the stream, creates/s | 81,599 | 81,744 | 100% | 99% to 102% | 3% |  |
| Creates over the stream in batches of 16, creates/s | 151,629 | 150,749 | 99% | 98% to 102% | 4% |  |
| Claims and results over REST, tasks/s | 5,351 | 5,376 | 100% | 100% to 101% | 2% |  |
| Claims and results over the stream, tasks/s | 10,471 | 10,483 | 100% | 99% to 101% | 3% |  |

The Go benchmarks of `internal/bench` (`-bench=. -benchmem -benchtime=3s`, five turns):

| Benchmark | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| `GCPressure_ClaimSubmitCycle`, ns/op | 39,031 | 38,726 | 99% | 98% to 100% | 2% |  |
| `GCPressure_ClaimSubmitCycle`, B/op | 13,584 | 13,621 | 100% | 100% to 101% | 1% |  |
| `GCPressure_ClaimSubmitCycle`, allocs/op | 136 | 136 | 100% | 100% to 100% | 0% |  |
| `GCPressure_SustainedEnqueue`, ns/op | 8,440 | 8,694 | 103% | 101% to 107% | 3% |  |
| `GCPressure_SustainedEnqueue`, B/op | 2,546 | 2,543 | 100% | 100% to 100% | 0% |  |
| `GCPressure_SustainedEnqueue`, allocs/op | 33.0 | 33.0 | 100% | 100% to 100% | 0% |  |
| `HTTP_CreateClaimComplete`, ns/op | 82,011 | 81,944 | 100% | 100% to 100% | 1% |  |
| `HTTP_CreateClaimComplete`, B/op | 46,340 | 46,269 | 100% | 100% to 100% | 1% |  |
| `HTTP_CreateClaimComplete`, allocs/op | 330 | 330 | 100% | 100% to 100% | 0% |  |
| `IdleDelivery/long-poll`, p50-ms | 0.4 | 0.396 | 99% | 93% to 102% | 47% |  |
| `IdleDelivery/long-poll`, p99-ms | 0.542 | 0.536 | 99% | 84% to 114% | 71% |  |
| `IdleDelivery/long-poll`, create-p99-ms | 0.423 | 0.418 | 99% | 95% to 103% | 78% |  |
| `IdleDelivery/long-poll`, B/op | 47,849 | 47,736 | 100% | 94% to 104% | 15% |  |
| `IdleDelivery/long-poll`, allocs/op | 530 | 529 | 100% | 99% to 101% | 4% |  |
| `IdleDelivery/worker-stream/slots=1`, p50-ms | 0.329 | 0.329 | 100% | 99% to 102% | 22% |  |
| `IdleDelivery/worker-stream/slots=1`, p99-ms | 0.616 | 0.635 | 103% | 89% to 119% | 63% |  |
| `IdleDelivery/worker-stream/slots=1`, create-p99-ms | 0.44 | 0.474 | 108% | 91% to 120% | 88% |  |
| `IdleDelivery/worker-stream/slots=1`, B/op | 41,554 | 42,582 | 102% | 91% to 113% | 17% |  |
| `IdleDelivery/worker-stream/slots=1`, allocs/op | 385 | 387 | 100% | 99% to 102% | 3% |  |
| `IdleDelivery/worker-stream/slots=1000`, p50-ms | 0.349 | 0.361 | 104% | 101% to 107% | 27% |  |
| `IdleDelivery/worker-stream/slots=1000`, p99-ms | 0.808 | 0.623 | 77% | 49% to 108% | 120% |  |
| `IdleDelivery/worker-stream/slots=1000`, create-p99-ms | 0.428 | 0.424 | 99% | 95% to 103% | 51% |  |
| `IdleDelivery/worker-stream/slots=1000`, B/op | 42,458 | 42,337 | 100% | 96% to 103% | 23% |  |
| `IdleDelivery/worker-stream/slots=1000`, allocs/op | 382 | 382 | 100% | 100% to 100% | 1% |  |
| `Scheduler_CreateClaimComplete`, ns/op | 38,716 | 39,331 | 102% | 100% to 104% | 3% |  |
| `Scheduler_CreateClaimComplete`, B/op | 13,548 | 13,559 | 100% | 100% to 100% | 1% |  |
| `Scheduler_CreateClaimComplete`, allocs/op | 136 | 136 | 100% | 100% to 100% | 0% |  |
| `Scheduler_CreateOnly`, ns/op | 8,536 | 8,617 | 101% | 100% to 101% | 4% |  |
| `Scheduler_CreateOnly`, B/op | 2,540 | 2,542 | 100% | 100% to 100% | 1% |  |
| `Scheduler_CreateOnly`, allocs/op | 33.0 | 33.0 | 100% | 100% to 100% | 0% |  |
| `Sonic_MarshalTask_Large`, ns/op | 2,334 | 2,355 | 101% | 100% to 102% | 19% |  |
| `Sonic_MarshalTask_Large`, B/op | 10,333 | 10,342 | 100% | 100% to 100% | 1% |  |
| `Sonic_MarshalTask_Large`, allocs/op | 7.00 | 7.00 | 100% | 100% to 100% | 0% |  |
| `Sonic_MarshalTask_Medium`, ns/op | 957 | 965 | 101% | 99% to 103% | 5% |  |
| `Sonic_MarshalTask_Medium`, B/op | 2,107 | 2,108 | 100% | 100% to 100% | 1% |  |
| `Sonic_MarshalTask_Medium`, allocs/op | 7.00 | 7.00 | 100% | 100% to 100% | 0% |  |
| `Sonic_MarshalTask_Small`, ns/op | 730 | 737 | 101% | 99% to 104% | 6% |  |
| `Sonic_MarshalTask_Small`, B/op | 1,093 | 1,094 | 100% | 100% to 100% | 0% |  |
| `Sonic_MarshalTask_Small`, allocs/op | 7.00 | 7.00 | 100% | 100% to 100% | 0% |  |
| `Sonic_UnmarshalTask_Large`, ns/op | 3,782 | 3,796 | 100% | 100% to 101% | 10% |  |
| `Sonic_UnmarshalTask_Large`, B/op | 19,698 | 19,697 | 100% | 100% to 100% | 0% |  |
| `Sonic_UnmarshalTask_Large`, allocs/op | 4.00 | 4.00 | 100% | 100% to 100% | 0% |  |
| `Sonic_UnmarshalTask_Medium`, ns/op | 1,085 | 1,072 | 99% | 95% to 102% | 9% |  |
| `Sonic_UnmarshalTask_Medium`, B/op | 3,134 | 3,134 | 100% | 100% to 100% | 0% |  |
| `Sonic_UnmarshalTask_Medium`, allocs/op | 4.00 | 4.00 | 100% | 100% to 100% | 0% |  |
| `Sonic_UnmarshalTask_Small`, ns/op | 723 | 704 | 97% | 91% to 101% | 4% |  |
| `Sonic_UnmarshalTask_Small`, B/op | 1,053 | 1,053 | 100% | 100% to 100% | 0% |  |
| `Sonic_UnmarshalTask_Small`, allocs/op | 4.00 | 4.00 | 100% | 100% to 100% | 0% |  |
| `StdJSON_MarshalTask_Large`, ns/op | 9,076 | 9,101 | 100% | 100% to 101% | 6% |  |
| `StdJSON_MarshalTask_Large`, B/op | 10,110 | 10,111 | 100% | 100% to 100% | 0% |  |
| `StdJSON_MarshalTask_Large`, allocs/op | 6.00 | 6.00 | 100% | 100% to 100% | 0% |  |
| `StdJSON_MarshalTask_Medium`, ns/op | 2,415 | 2,407 | 100% | 99% to 100% | 5% |  |
| `StdJSON_MarshalTask_Medium`, B/op | 2,041 | 2,041 | 100% | 100% to 100% | 0% |  |
| `StdJSON_MarshalTask_Medium`, allocs/op | 6.00 | 6.00 | 100% | 100% to 100% | 0% |  |
| `StdJSON_MarshalTask_Small`, ns/op | 1,495 | 1,499 | 100% | 100% to 101% | 5% |  |
| `StdJSON_MarshalTask_Small`, B/op | 1,048 | 1,048 | 100% | 100% to 100% | 0% |  |
| `StdJSON_MarshalTask_Small`, allocs/op | 6.00 | 6.00 | 100% | 100% to 100% | 0% |  |
| `StdJSON_UnmarshalTask_Large`, ns/op | 38,808 | 38,673 | 100% | 99% to 100% | 4% |  |
| `StdJSON_UnmarshalTask_Large`, B/op | 19,792 | 19,792 | 100% | 100% to 100% | 0% |  |
| `StdJSON_UnmarshalTask_Large`, allocs/op | 13.0 | 13.0 | 100% | 100% to 100% | 0% |  |
| `StdJSON_UnmarshalTask_Medium`, ns/op | 7,635 | 7,624 | 100% | 99% to 100% | 4% |  |
| `StdJSON_UnmarshalTask_Medium`, B/op | 3,152 | 3,152 | 100% | 100% to 100% | 0% |  |
| `StdJSON_UnmarshalTask_Medium`, allocs/op | 13.0 | 13.0 | 100% | 100% to 100% | 0% |  |
| `StdJSON_UnmarshalTask_Small`, ns/op | 3,355 | 3,344 | 100% | 99% to 100% | 3% |  |
| `StdJSON_UnmarshalTask_Small`, B/op | 1,024 | 1,024 | 100% | 100% to 100% | 0% |  |
| `StdJSON_UnmarshalTask_Small`, allocs/op | 13.0 | 13.0 | 100% | 100% to 100% | 0% |  |

## 3. Three nodes in one process

`TestRaftBench_GRPC` and `TestRaftBench_SmartRouting` with one shard; `false` and
`true` are `fsyncOnCommit`. Seven turns on the runner's own disk, five on each of the
slower ones.

| Disk and load, tasks/s | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| The runner's own: gRPC, `false` | 9,469 | 9,192 | 97% | 96% to 98% | 21% |  |
| The runner's own: gRPC, `true` | 6,471 | 6,516 | 101% | 93% to 111% | 46% |  |
| The runner's own: HTTP, `false` | 4,086 | 3,922 | 96% | 89% to 100% | 8% |  |
| The runner's own: HTTP, `true` | 1,269 | 1,447 | 114% | 101% to 140% | 85% |  |
| 0.3 ms for every write: gRPC, `false` | 11,904 | 11,725 | 99% | 98% to 99% | 5% |  |
| 0.3 ms for every write: gRPC, `true` | 8,316 | 8,171 | 98% | 96% to 100% | 4% |  |
| 0.3 ms for every write: HTTP, `false` | 4,113 | 4,149 | 101% | 100% to 102% | 3% |  |
| 0.3 ms for every write: HTTP, `true` | 1,180 | 1,185 | 100% | 100% to 101% | 3% |  |
| 1 ms for every write: gRPC, `false` | 11,714 | 11,503 | 98% | 97% to 100% | 4% |  |
| 1 ms for every write: gRPC, `true` | 4,189 | 4,146 | 99% | 98% to 100% | 2% |  |
| 1 ms for every write: HTTP, `false` | 4,061 | 4,063 | 100% | 99% to 102% | 6% |  |
| 1 ms for every write: HTTP, `true` | 447 | 449 | 100% | 100% to 101% | 3% |  |

With four shards, on the runner's own disk and with `GOMAXPROCS=16`, five turns:

| Four shards, the runner's own disk, tasks/s | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| gRPC, `false` | 8,608 | 8,452 | 98% | 96% to 100% | 13% |  |
| gRPC, `true` | 6,147 | 5,142 | 84% | 75% to 100% | 66% |  |
| HTTP, `false` | 3,124 | 3,110 | 100% | 97% to 103% | 15% |  |
| HTTP, `true` | 1,488 | 1,320 | 89% | 73% to 101% | 70% |  |

How long a sync took under the two loads that sync every write (`bpftrace` on the
`fdatasync` calls during one more turn of each build; the middle half of the syncs):

| Runner | Disk | Load | Syncs, base | Syncs, head | A sync takes, base | A sync takes, head |
| --- | --- | --- | ---: | ---: | ---: | ---: |
| cluster-a | its own | gRPC | 8,850 | 5,996 | 0.35 to 0.95 ms | 0.37 to 1.25 ms |
| cluster-a | its own | HTTP | 8,913 | 14,554 | 0.29 to 0.51 ms | 0.28 to 0.42 ms |
| cluster-a | 0.3 ms for every write | gRPC | 9,660 | 9,301 | 1.03 to 1.56 ms | 1.03 to 1.58 ms |
| cluster-a | 0.3 ms for every write | HTTP | 8,401 | 8,498 | 0.99 to 1.41 ms | 0.99 to 1.27 ms |
| cluster-a | 1 ms for every write | gRPC | 4,718 | 4,689 | 3.14 to 4.42 ms | 3.14 to 4.64 ms |
| cluster-a | 1 ms for every write | HTTP | 3,275 | 3,234 | 3.09 to 3.22 ms | 3.09 to 3.37 ms |
| cluster-b | its own | gRPC | 3,840 | 5,702 | 0.40 to 1.41 ms | 0.45 to 1.50 ms |
| cluster-b | its own | HTTP | 3,539 | 7,157 | 0.33 to 0.99 ms | 0.33 to 0.66 ms |
| cluster-b | 0.3 ms for every write | gRPC | 9,530 | 9,487 | 1.03 to 1.58 ms | 1.03 to 1.58 ms |
| cluster-b | 0.3 ms for every write | HTTP | 8,425 | 8,421 | 0.99 to 1.33 ms | 1.00 to 1.22 ms |
| cluster-b | 1 ms for every write | gRPC | 4,628 | 4,523 | 3.15 to 4.43 ms | 3.15 to 4.30 ms |
| cluster-b | 1 ms for every write | HTTP | 3,184 | 3,142 | 3.09 to 3.21 ms | 3.10 to 3.92 ms |
| cluster-c | its own | gRPC | 10,107 | 9,540 | 0.32 to 0.68 ms | 0.33 to 0.79 ms |
| cluster-c | its own | HTTP | 13,330 | 13,062 | 0.28 to 0.47 ms | 0.28 to 0.46 ms |
| cluster-c | 0.3 ms for every write | gRPC | 7,669 | 7,435 | 1.09 to 1.69 ms | 1.10 to 1.70 ms |
| cluster-c | 0.3 ms for every write | HTTP | 7,609 | 7,515 | 1.04 to 1.37 ms | 1.04 to 1.39 ms |
| cluster-c | 1 ms for every write | gRPC | 4,410 | 4,388 | 3.18 to 4.51 ms | 3.18 to 4.47 ms |
| cluster-c | 1 ms for every write | HTTP | 3,084 | 3,089 | 3.12 to 3.87 ms | 3.12 to 3.93 ms |

`TestRaftBench_GRPCWithTLS`, which has three clusters without syncs, three runs:

| Figure | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| Plaintext, tasks/s | 10,062 | 10,064 | 100% | 98% to 103% | 8% |  |
| Plaintext, processor time per task, µs | 286 | 294 | 103% | 98% to 106% | 5% |  |
| TLS between the nodes, tasks/s | 9,958 | 9,902 | 99% | 96% to 103% | 8% |  |
| TLS between the nodes, processor time per task, µs | 293 | 301 | 103% | 100% to 106% | 9% |  |
| TLS between the nodes and on the streams, tasks/s | 9,916 | 9,899 | 100% | 98% to 102% | 7% |  |
| TLS between the nodes and on the streams, processor time per task, µs | 298 | 302 | 101% | 98% to 104% | 8% |  |

## 4. Servers in processes of their own

Each server is a process with a disk of its own that takes 0.3 ms for every write, and
`fsyncOnCommit: true`. A node that was away for 30 seconds under the load of 64
clients, three turns:

| Figure | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| HTTP, one shard: entries missed | 7,042 | 7,054 | 100% | 98% to 103% | 2% |  |
| HTTP, one shard: caught up after, s | 1.84 | 1.85 | 101% | 99% to 102% | 8% |  |
| HTTP, one shard: first entry after, s | 0.857 | 0.87 | 102% | 101% to 102% | 5% |  |
| HTTP, one shard: ready after, s | 2.53 | 2.54 | 100% | 98% to 103% | 5% |  |
| HTTP, one shard: tasks/s with three nodes | 2,259 | 2,244 | 99% | 98% to 101% | 3% |  |
| HTTP, one shard: tasks/s with two | 2,489 | 2,491 | 100% | 98% to 103% | 2% |  |
| HTTP, one shard: tasks/s while it catches up | 2,230 | 2,189 | 98% | 96% to 100% | 7% |  |
| HTTP, three shards: entries missed | 17,889 | 18,047 | 101% | 100% to 102% | 2% |  |
| HTTP, three shards: caught up after, s | 1.50 | 1.58 | 105% | 94% to 124% | 34% |  |
| HTTP, three shards: first entry after, s | 0.843 | 0.881 | 105% | 100% to 111% | 10% |  |
| HTTP, three shards: ready after, s | 2.19 | 3.85 | 176% | 95% to 489% | 26% |  |
| HTTP, three shards: tasks/s with three nodes | 2,230 | 2,264 | 102% | 100% to 103% | 2% |  |
| HTTP, three shards: tasks/s with two | 2,284 | 2,304 | 101% | 101% to 101% | 2% |  |
| HTTP, three shards: tasks/s while it catches up | 1,284 | 1,475 | 115% | 88% to 171% | 25% |  |
| gRPC, three shards: entries missed | 16,440 | 16,196 | 99% | 98% to 100% | 5% |  |
| gRPC, three shards: caught up after, s | 5.95 | 5.73 | 96% | 91% to 100% | 20% |  |
| gRPC, three shards: first entry after, s | 11.1 | 4.91 | 44% | 9% to 100% | 1% |  |
| gRPC, three shards: ready after, s | 16.8 | 15.4 | 91% | 78% to 100% | 6% |  |
| gRPC, three shards: tasks/s with three nodes | 6,306 | 6,302 | 100% | 99% to 101% | 3% |  |
| gRPC, three shards: tasks/s with two | 6,613 | 6,520 | 99% | 98% to 100% | 5% |  |
| gRPC, three shards: tasks/s while it catches up | 6,652 | 6,505 | 98% | 92% to 101% | 8% |  |

Tasks per second under the loads of the two cluster benchmarks, for eight seconds
each, three turns:

| Nodes, processors, shards and load, tasks/s | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| 1 node, 4 processors, 1 shard: gRPC | 17,268 | 17,345 | 100% | 99% to 101% | 2% |  |
| 1 node, 4 processors, 1 shard: HTTP | 4,194 | 4,193 | 100% | 100% to 100% | 1% |  |
| 1 node, 4 processors, 4 shards: gRPC | 17,340 | 17,247 | 99% | 98% to 101% | 4% |  |
| 1 node, 4 processors, 4 shards: HTTP | 3,652 | 3,625 | 99% | 99% to 101% | 2% |  |
| 1 node, 4 processors, 6 shards: gRPC | 15,593 | 15,711 | 101% | 100% to 101% | 4% |  |
| 1 node, 4 processors, 6 shards: HTTP | 3,635 | 3,568 | 98% | 97% to 100% | 3% |  |
| 1 node, 4 processors, 8 shards: gRPC | 14,944 | 15,049 | 101% | 101% to 101% | 2% |  |
| 1 node, 4 processors, 8 shards: HTTP | 3,636 | 3,642 | 100% | 100% to 101% | 1% |  |
| 1 node, 2 processors, 2 shards: gRPC | 13,451 | 13,462 | 100% | 99% to 101% | 2% |  |
| 1 node, 2 processors, 2 shards: HTTP | 3,746 | 3,756 | 100% | 100% to 101% | 1% |  |
| 1 node, 2 processors, 3 shards: gRPC | 12,950 | 12,969 | 100% | 99% to 101% | 2% |  |
| 1 node, 2 processors, 3 shards: HTTP | 3,539 | 3,523 | 100% | 99% to 100% | 1% |  |
| 1 node, 2 processors, 4 shards: gRPC | 12,015 | 12,036 | 100% | 100% to 101% | 3% |  |
| 1 node, 2 processors, 4 shards: HTTP | 3,554 | 3,543 | 100% | 99% to 100% | 1% |  |
| 1 node, 2 processors, 8 shards: gRPC | 10,309 | 10,376 | 101% | 99% to 103% | 2% |  |
| 1 node, 2 processors, 8 shards: HTTP | 3,617 | 3,626 | 100% | 100% to 101% | 1% |  |
| 3 nodes, 4 processors, 1 shard: gRPC | 9,557 | 9,545 | 100% | 100% to 100% | 3% |  |
| 3 nodes, 4 processors, 1 shard: HTTP | 1,338 | 1,342 | 100% | 100% to 101% | 2% |  |
| 3 nodes, 4 processors, 4 shards: gRPC | 8,250 | 8,161 | 99% | 97% to 100% | 2% |  |
| 3 nodes, 4 processors, 4 shards: HTTP | 1,292 | 1,278 | 99% | 98% to 100% | 2% |  |
| 3 nodes, 4 processors, 6 shards: gRPC | 7,533 | 7,548 | 100% | 100% to 101% | 2% |  |
| 3 nodes, 4 processors, 6 shards: HTTP | 1,284 | 1,280 | 100% | 98% to 100% | 1% |  |
| 3 nodes, 4 processors, 8 shards: gRPC | 7,247 | 7,315 | 101% | 99% to 103% | 6% |  |
| 3 nodes, 4 processors, 8 shards: HTTP | 1,281 | 1,291 | 101% | 99% to 103% | 2% |  |
| 3 nodes, 4 processors, 12 shards: gRPC | 5,971 | 5,979 | 100% | 99% to 101% | 6% |  |
| 3 nodes, 4 processors, 12 shards: HTTP | 1,273 | 1,269 | 100% | 99% to 101% | 2% |  |
| 3 nodes, 2 processors, 2 shards: gRPC | 7,211 | 7,276 | 101% | 99% to 103% | 5% |  |
| 3 nodes, 2 processors, 2 shards: HTTP | 1,300 | 1,306 | 100% | 100% to 101% | 2% |  |
| 3 nodes, 2 processors, 4 shards: gRPC | 6,635 | 6,538 | 99% | 96% to 101% | 4% |  |
| 3 nodes, 2 processors, 4 shards: HTTP | 1,251 | 1,239 | 99% | 99% to 100% | 2% |  |
| 3 nodes, 2 processors, 8 shards: gRPC | 5,751 | 5,726 | 100% | 99% to 101% | 5% |  |
| 3 nodes, 2 processors, 8 shards: HTTP | 1,241 | 1,242 | 100% | 100% to 101% | 2% |  |

What the servers wrote and kept meanwhile:

| Servers in processes of their own | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| 1 node, 1 shard, gRPC: bytes written to the disk for a task | 3,239 | 3,255 | 100% | 100% to 101% | 1% |  |
| 1 node, 1 shard, gRPC: processor time of the servers for a task, µs | 142 | 142 | 100% | 99% to 102% | 2% |  |
| 1 node, 1 shard, gRPC: the stores at the end, MB | 273 | 273 | 100% | 100% to 100% | 0% |  |
| 1 node, 1 shard, HTTP: bytes written to the disk for a task | 3,121 | 3,121 | 100% | 100% to 100% | 0% |  |
| 1 node, 1 shard, HTTP: processor time of the servers for a task, µs | 299 | 299 | 100% | 100% to 101% | 1% |  |
| 1 node, 1 shard, HTTP: the stores at the end, MB | 40.0 | 40.0 | 100% | 100% to 100% | 1% |  |
| 1 node, 4 shards, gRPC: bytes written to the disk for a task | 2,669 | 2,672 | 100% | 100% to 100% | 1% |  |
| 1 node, 4 shards, gRPC: processor time of the servers for a task, µs | 154 | 154 | 100% | 99% to 101% | 3% |  |
| 1 node, 4 shards, gRPC: the stores at the end, MB | 237 | 235 | 99% | 98% to 101% | 6% |  |
| 1 node, 4 shards, HTTP: bytes written to the disk for a task | 5,101 | 5,091 | 100% | 100% to 100% | 1% |  |
| 1 node, 4 shards, HTTP: processor time of the servers for a task, µs | 379 | 380 | 100% | 100% to 101% | 1% |  |
| 1 node, 4 shards, HTTP: the stores at the end, MB | 77.0 | 76.4 | 99% | 99% to 100% | 2% |  |
| 1 node, 8 shards, gRPC: bytes written to the disk for a task | 2,807 | 2,805 | 100% | 100% to 100% | 1% |  |
| 1 node, 8 shards, gRPC: processor time of the servers for a task, µs | 190 | 190 | 100% | 99% to 101% | 2% |  |
| 1 node, 8 shards, gRPC: the stores at the end, MB | 382 | 385 | 101% | 100% to 101% | 2% |  |
| 1 node, 8 shards, HTTP: bytes written to the disk for a task | 7,799 | 7,794 | 100% | 100% to 100% | 1% |  |
| 1 node, 8 shards, HTTP: processor time of the servers for a task, µs | 424 | 424 | 100% | 100% to 101% | 1% |  |
| 1 node, 8 shards, HTTP: the stores at the end, MB | 77.3 | 77.4 | 100% | 99% to 101% | 1% |  |
| 3 nodes, 1 shard, gRPC: bytes written to the disk for a task | 17,625 | 17,663 | 100% | 100% to 100% | 1% |  |
| 3 nodes, 1 shard, gRPC: processor time of the servers for a task, µs | 269 | 270 | 101% | 100% to 101% | 4% |  |
| 3 nodes, 1 shard, gRPC: the stores at the end, MB | 875 | 865 | 99% | 97% to 100% | 6% |  |
| 3 nodes, 1 shard, HTTP: bytes written to the disk for a task | 17,319 | 17,320 | 100% | 100% to 100% | 0% |  |
| 3 nodes, 1 shard, HTTP: processor time of the servers for a task, µs | 1,011 | 1,015 | 100% | 98% to 103% | 6% |  |
| 3 nodes, 1 shard, HTTP: the stores at the end, MB | 143 | 143 | 100% | 97% to 103% | 8% |  |
| 3 nodes, 4 shards, gRPC: bytes written to the disk for a task | 15,713 | 15,712 | 100% | 100% to 100% | 0% |  |
| 3 nodes, 4 shards, gRPC: processor time of the servers for a task, µs | 337 | 346 | 103% | 99% to 106% | 5% |  |
| 3 nodes, 4 shards, gRPC: the stores at the end, MB | 378 | 350 | 93% | 88% to 102% | 55% |  |
| 3 nodes, 4 shards, HTTP: bytes written to the disk for a task | 30,426 | 30,510 | 100% | 100% to 101% | 1% |  |
| 3 nodes, 4 shards, HTTP: processor time of the servers for a task, µs | 1,384 | 1,403 | 101% | 99% to 104% | 4% |  |
| 3 nodes, 4 shards, HTTP: the stores at the end, MB | 136 | 133 | 98% | 94% to 101% | 22% |  |
| 3 nodes, 12 shards, gRPC: bytes written to the disk for a task | 16,996 | 17,015 | 100% | 100% to 100% | 0% |  |
| 3 nodes, 12 shards, gRPC: processor time of the servers for a task, µs | 488 | 486 | 100% | 99% to 100% | 4% |  |
| 3 nodes, 12 shards, gRPC: the stores at the end, MB | 798 | 762 | 96% | 87% to 101% | 14% |  |
| 3 nodes, 12 shards, HTTP: bytes written to the disk for a task | 58,117 | 58,189 | 100% | 100% to 100% | 1% |  |
| 3 nodes, 12 shards, HTTP: processor time of the servers for a task, µs | 2,099 | 2,119 | 101% | 100% to 102% | 3% |  |
| 3 nodes, 12 shards, HTTP: the stores at the end, MB | 146 | 136 | 93% | 83% to 101% | 20% |  |

## What got better or worse, and why

Sixteen figures are marked. One of them is a figure of throughput.

| Figure | base | head | head / base | on the runners | spread | |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| The backlog: random IDs: tasks/s | 19,669 | 19,104 | 97% | 94% to 99% | 8% | worse |
| The backlog while it is claimed: IDs that begin with the time: blocks from the cache for a task | 14.1 | 14.2 | 100.6% | 100% to 101% | 1% | more |
| The backlog while it is claimed: IDs that begin with the time: bytes that the store wrote for a task | 5,330 | 5,189 | 97% | 95% to 100% | 3% | better |
| The backlog while it is claimed: IDs that begin with the time: – into its log | 1,910 | 1,910 | 100.0% | 100% to 100% | 0% | worse |
| The backlog while it is claimed: IDs that begin with the time: – by compactions | 2,965 | 2,824 | 95% | 92% to 99% | 6% | better |
| The backlog while it is claimed: IDs that begin with the time: compactions | 127 | 120 | 94% | 87% to 103% | 8% | less |
| The backlog while it is claimed: IDs that begin with the time: – that only move a table | 18.4 | 17.8 | 97% | 74% to 121% | 17% | less |
| The backlog while it is claimed: random IDs: blocks read for a task | 6.22 | 6.28 | 101.0% | 98% to 104% | 3% | worse |
| The backlog while it is claimed: random IDs: flushes | 47.4 | 45.5 | 96% | 92% to 100% | 6% | less |
| The backlog while it is claimed: random IDs: – in level 0 | 7.23 | 7.69 | 106% | 65% to 146% | 29% | more |
| The backlog while it is claimed: random IDs: the store at the end, MB | 950 | 943 | 99.3% | 99% to 100% | 1% | less |
| The backlog while it is planted: IDs that begin with the time: – into its log | 590 | 590 | 100.0% | 100% to 100% | 0% | better |
| The backlog while it is planted: IDs that begin with the time: – by flushes | 312 | 313 | 100.1% | 100% to 100% | 0% | worse |
| The backlog while it is planted: IDs that begin with the time: compactions | 65.5 | 65.9 | 100.6% | 99% to 102% | 1% | more |
| The backlog while it is planted: IDs that begin with the time: the store at the end, MB | 683 | 685 | 100.4% | 100% to 101% | 1% | more |
| The backlog while it is planted: random IDs: – by flushes | 341 | 340 | 99.7% | 100% to 100% | 0% | better |

### Worse: claims from a long backlog, 3%

`TestBacklogBench` with random IDs is at 97% of base (94% to 99%), beyond the spread
on two of six runners. With the IDs of the server it is at 97% as well (93% to 98%):
lower on every runner, and beyond the spread on one. The median time of a claim is 1%
longer with the IDs of the server (99% to 102%) and 2% longer with random IDs (101% to
103%). The blocks that a task reads are the same (99% and 100%), so the store does not
read more; a read costs more.

**The cause.** Pebble opens the tables that may have a key through
`tableCacheShard.newIters`. For a table in the format `Pebblev4`, which head writes,
that function asks `Reader.TryAddBlockPropertyFilterForHideObsoletePoints`, and when
every key of the table is older than the read, it adds a filter for obsolete keys:
`checkAndIntersectFilters` then makes a `BlockPropertiesFilterer` and compares it
with the properties of the table (`sstable.IntersectsTable`,
`intersectsUserPropsAndFinishInit`). For a table in the format `RocksDBv2`, which base
writes, the first function says no, and `checkAndIntersectFilters` returns at once: it
has 0.02 to 0.08 s of processor time in a whole run of base and 1.4 to 2.4 s in one of
head, and the three functions under it have no sample in base.

The second run took `TestPerfBacklogStore` once for each build under a CPU profile.
Processor time for a task that was claimed and completed, in µs:

| Runner | The claim and its result, base | head | of it `DB.Get`, base | head | of it `tableCacheShard.newIters`, base | head |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| ids-a2, EPYC 7763 | 74.6 | 75.7 | 32.4 | 33.1 | 6.07 | 6.61 |
| ids-b2, EPYC 9V74 | 47.3 | 48.3 | 20.8 | 21.9 | 3.38 | 4.13 |
| ids-c2, Xeon 6975P-C | 44.4 | 45.3 | 21.1 | 22.4 | 4.28 | 5.31 |

A claimed task costs 1.0 µs more on every runner, which is 1.4% to 2.1%, and `DB.Get`
has all of it. The work of the store in the background, flushes and compactions, costs
the same for a task (100% to 102%).

### The same cost elsewhere, within the spread

- **Creates at saturation** (`TestSaturation_ProducerStreamPath`) are at 99%, 99%,
  99%, 98%, 97%, 99%, 99% and 96% for 1 to 512 producers: below base at every number,
  and never beyond the spread. A create reads before it writes, to see whether its
  task exists. In the profiles of that test `DB.Get` takes 0.3 to 0.9 µs more for a
  create on the three runners (8.7 to 9.2 µs in base), and `tableCacheShard.newIters`
  0.3 to 0.5 µs more (1.7 to 2.3 µs in base).
- **`GCPressure_SustainedEnqueue`**, creates alone without a network, needs 3% more
  time for one (101% to 107%, with turns 3% apart), and `Scheduler_CreateOnly` 1% more.
- **The full cycle** has these reads too, and they do not show: 100% of the tasks per
  second and of the processor time for a task. Its stores are small and young, and a
  read finds most keys before it gets to a table.

### Marked, and of no weight

- **What a flush writes for a planted task**: 0.1% more with the IDs of the server,
  0.3% less with random IDs. The runs of one build agree to four digits, so the
  smallest difference is beyond the spread. It is the size of a table in the two
  formats.
- **What the log takes for a task** is marked both ways (100.0%), for the same reason.
- **Blocks from the cache for a task** (100.6%) and **blocks read for a task with
  random IDs** in the shorter benchmark (101.0%): the same in `TestBacklogBench`, which
  has twice the turns (99% and 100%).
- **Compactions while the backlog with the IDs of the server is claimed**: 6% fewer,
  3% fewer of those that only move a table, and 5% fewer bytes for a task.
  [Section 1](#1-the-store-by-itself) says why this is not taken for a gain.
- **Flushes, tables in level 0 and the size of the store with random IDs, and the
  compactions and the size of the store after planting**: differences of 0.4% to 6%
  in counts of a few dozen, or in what the store has at one moment.

### Not different

- **One node**: 100% of the tasks per second in the full cycle (99% to 101%), 101% in
  batches, 100% with a concurrency key; the same processor time and the same
  allocations for a task; the worker stream 99% to 101% at every number of slots;
  stream against REST 99% to 100%.
- **Three nodes in one process**: 98% to 101% on the two disks that take a set time,
  where the turns are 2% to 6% apart. On the runners' own disks the turns of one build
  are up to 52% apart, and nothing can be said there.
- **Servers in processes of their own**: 98% to 101% in all 32 cases, with the same
  bytes written to the disk for a task (100%) and the same processor time of the
  servers (100% to 103%).
- **A node that was away** caught up in the same time from its first entry on. When
  that first entry comes has two values, in both builds: about 0.9 s after the start
  of the node, or about 11.1 s, because a leader asks a node that does not answer less
  and less often, and every 10 s in the end. Which of the two a turn gets is a matter
  of the moment. Base had the long one in all nine turns over gRPC and the short one
  in all nine over HTTP with three shards; head had the short one in two of nine over
  gRPC and the long one in one of nine over HTTP, all three on one runner. That is
  what moves the rows *first entry after* and *ready after*. The node comes back 30 s
  after the leader lost it, which is when the leader asks again, so a few milliseconds
  decide, and three turns on three runners cannot say whether head is those
  milliseconds sooner. *Caught up after* does not depend on it, and is the same.

## What was not measured

- **`k6`**, as asked: it touches the store through the same paths as the benchmarks
  of one node.
- **A store that an older build wrote and this one opens.** Every store here was new.
  An open for writing raises a store to the newer format, and what that costs once
  was not measured.
- **Reads under a snapshot**, which is where marking obsolete keys can pay: a backup
  or a Raft snapshot that holds old versions of keys while tasks go on. No benchmark
  of the repository does that.
- **A backlog under a memory limit.** The kernel ends `TestBacklogBench` under 600 MB
  and under 1 GB while it plants ([RESULTS.md](RESULTS.md#what-was-not-measured)).
- **The time of a sync under load** on the runners of the parts other than `cluster`.

## What changed in the rig

Nothing had to be repaired. The two files that the workflow copies into each build
(`zz_perf_test.go`, `zz_perf_processes_test.go`) compile against `a4e094824` and
`53b22a08f` as they were, and the processes rig found what it reads where it was:
`/readyz`, `/metrics`, `/v1/codeq/raft/status` and every setting that it gives a
server. It never read `GET /version` or the cluster version, and a node that needs a
second more before it is ready only waits a second longer in `/readyz`.

What was added, in the commits `a0e44604d` to `ec3ad2951` of the branch:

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
