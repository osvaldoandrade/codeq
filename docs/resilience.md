# Resilience: fault injection

codeQ promises that an acknowledged task is delivered at least once and that
replicated state survives the loss of a node. `internal/chaos` tests those
promises against real server processes while nodes are killed, paused and
cut off from each other.

This is the first part of roadmap item R4 (#802): the harness and six
scenarios. Disk and clock faults, membership changes and the soak report
come later.

## What runs

Each scenario builds `./cmd/server` once and starts three nodes as operating
system processes, each with its own data directory, `fsyncOnCommit: true`,
Raft with the mux transport, static tokens and one worker identity per
worker. Clients talk HTTP to every node; a follower forwards to the leader.
A node counts as started when `GET /readyz` answers 200, and as the leader
when `GET /readyz/raft` does.

Every node reaches every other node only through a TCP proxy the harness
owns: one for the Raft listener and one for the HTTP listener of each peer,
set with `raft.peerDialAddrs` and `raft.peerHTTPAddrs`. The harness can
therefore:

| Fault | How |
|---|---|
| Kill a node | `SIGKILL`: no shutdown code runs |
| Restart a node | start it again; a running node gets `SIGTERM` first, as in a rolling restart |
| Pause and resume | `SIGSTOP`, `SIGCONT` |
| Partition | stall every byte between two sets of nodes, both ways |
| One-way partition | stall the bytes one node sends to another; the other direction still flows |
| Latency | delay the bytes one node sends to another |
| Heal | remove every cut and delay |

`raft.peerDialAddrs` (`RAFT_PEER_DIAL_ADDRS`, `id=host:port,...`) exists for
this. It makes a voter dial each peer at the given address instead of the
peer's address in `raft.peers`, which stays what the cluster replicates and
what each voter advertises. When set it has to name every peer except the
node itself; unset, nothing changes. Without it every node would dial a peer
at the same address, and nothing in between could tell the callers apart.

A cut stalls a connection; it never drops or reorders bytes inside one. A
stalled request is delivered when the link heals, as TCP would deliver it
after a real partition. Every link has 5 ms of delay in each direction when
nothing is wrong (`-chaos.latency`): a network with no latency hides the
windows that only exist while a message is on its way.

## Workload

- Two producers create tasks on any node. Half of the creates carry a
  client-chosen `taskId`, some an `idempotencyKey`; both kinds are sent again
  while the outcome is unknown, and one in four once more after it was
  acknowledged. Some creates come in pairs that share a `deduplicationKey`.
  A few tasks are "poison": workers always nack them, so they must end in the
  dead-letter queue.
- Eight worker loops under four worker identities claim with long-poll and
  then complete, fail, nack or abandon the task, or stop answering so the
  lease expires. Some of those come back after the lease is gone and submit
  a result anyway, and some finish just as their lease runs out.
- One schedule with `@every 1s` enqueues into a command of its own.

A client counts only a 2xx as an acknowledgement. A 5xx, a timeout, a broken
connection and a 400 are an **unknown outcome**: the operation may or may not
have happened, and may still happen. 403, 404 and 409 are refusals.

Every operation goes into a history: who, which node, start, end, outcome.

## Invariants

After the faults, the harness heals everything, restarts what is down,
drains the queues with workers that complete everything, reads every task
from every node's own store, and checks:

| | Invariant | Checked as |
|---|---|---|
| I1 | An acknowledged create is never lost | every task whose create got a 2xx is on every node, finished (`COMPLETED`, or `FAILED` by a worker's result or by running out of attempts), with a result some worker submitted; a task finished under a valid lease is not delivered or finished again |
| I2 | Only the lease holder finishes a task | no second delivery while an earlier lease certainly stands; no result, nack or abandon accepted from a worker while another certainly holds the lease; no two deliveries both finished unless the first lease had ended |
| I3 | Idempotent creates | every copy of a create with a `taskId` or `idempotencyKey` is answered with one and the same task; no task changes its creation time |
| I4 | Deduplication | no task is created with a `deduplicationKey` while another of that key still waits for its first claim; no create is answered with a task that was already claimed |
| I5 | One task per schedule slot | no two tasks of the schedule in one second; the schedule's record names one task per slot and accounts for every task; the schedule fires again after the heal |
| I6 | Progress | after every fault that leaves a majority running and connected, a create is acknowledged within 15 s (`-chaos.recovery`) |
| I7 | Convergence | every node returns the same tasks, results and queue counters |

"Certainly" matters for I2: delivery is at least once, so a second delivery
after a lease expired or was given back is correct. The checker flags a
second delivery only when the first lease cannot have ended: its claim was
acknowledged, its time has not run out (leases are kept in whole seconds, so
one second is allowed for that), and its worker sent nothing back.

The checker (`chaos.Check`) is a pure function of the history and the final
state. Its unit tests feed it one valid run and one run per rule, among them
an acknowledged task that no node can read afterwards: what a server that
acknowledges before it commits would leave behind. After every scenario that
passes, the harness also removes an acknowledged task from a copy of the real
final state and requires the checker to notice.

## Scenarios

| Test | Fault |
|---|---|
| `TestChaos_KillLeader` | kill the leader, restart it, repeat |
| `TestChaos_PartitionLeader` | cut the leader off from both followers, heal, repeat |
| `TestChaos_OneWayPartition` | between the leader and one follower: stall one direction, then the other, then slow the link |
| `TestChaos_PauseFollower` | pause a follower for five to ten election timeouts, resume |
| `TestChaos_RestartLoop` | shut down and start every node in turn |
| `TestChaos_FollowerCatchUp` | kill a follower, keep writing for seconds, restart it and wait until it holds everything finished meanwhile |

## Run it

```
make test-chaos         # every scenario with 20 s of faults: about 4 minutes
make test-chaos-long    # 5 minutes of faults per scenario
```

CI runs the short set on every pull request and on `main` (job `chaos`). The
workflow `Chaos (nightly)` runs the long set once a day with the run number
as seed.

Flags go in `CHAOS_ARGS`:

| Flag | Default | |
|---|---|---|
| `-chaos.duration` | `20s` | time each scenario injects faults |
| `-chaos.seed` | `1` | seed of the workload and of the fault schedule |
| `-chaos.recovery` | `15s` | bound of I6 |
| `-chaos.latency` | `5ms` | delay of every link, each direction |
| `-chaos.rate` | `300` | most requests per second the harness sends, all clients together |
| `-chaos.artifacts` | a temporary directory | where scenarios keep their files |
| `-chaos.keep` | `false` | keep the files of scenarios that pass |
| `-chaos.race` | `false` | build the server with the race detector |
| `-chaos.server` | | test this binary instead of building one |

## When a scenario fails

The test prints each violation and the directory it kept:

```
history.jsonl       every operation, one JSON object per line
final-state.json    what each node returned for each task
report.txt          violations, problems, notes and counts
n1/node.log ...     stdout and stderr of each node, with a line for every fault
```

To run it again, use the line the scenario prints at its start:

```
go test -tags chaos -count=1 ./internal/chaos -run '^TestChaos_KillLeader$' -chaos.seed=1 -chaos.duration=20s
```

The seed fixes what the clients and the nemesis choose. It does not fix
timing, so a failure may need several runs (`-count=5`) or a longer
duration to show again.

A scenario that breaks only invariants with an open issue is reported as
**skipped**, with the issue, and keeps its files; anything else fails it. The
list is `knownIssues` in `internal/chaos/scenario_test.go`; an entry goes
with the fix of its issue.

| Issue | What the harness sees |
|---|---|
| #814 | after a leader change, a create with a `taskId` writes the task again, a create with an `idempotencyKey` makes a second task, and a schedule slot fires twice (I3, I5). About half the runs of `TestChaos_KillLeader` hit it, and some of `TestChaos_RestartLoop` |
| #813 | a restarted node applies its whole log again: its store goes back in time (note `store-went-back`), and while such a node is the new leader no write is acknowledged. With 20 s of faults that takes 2 to 3 s; with minutes of faults it passes the 15 s of I6 |
| #818 | a result that arrives as its lease runs out is acknowledged and then overwritten by the requeue of the expired lease. Usually the task runs again (note `redelivered-after-result`, one to four tasks in most scenarios); once in 24 runs of `TestChaos_PartitionLeader` it was left `PENDING` in no queue (I1) |
| #815 | writes that fail in replication are answered 400 or 500 (note `client-error-for-replication-failure`). The harness counts them as unknown outcomes, so no invariant fails for it |

The report also carries **notes**: things worth a look that break no
invariant. Besides the three above there is `stale-counter`, a queue counter
that still counts tasks that are all finished.

`redelivered-after-result` is a note and not a violation on purpose. The
first lease had run out when the task was delivered again, and delivery at
least once permits a second delivery after an expired lease. What makes it
a bug is that the server had acknowledged the result.

## What the harness needs from the machine

A machine has a limited number of local ports for outgoing connections, and
a closed connection holds its port for up to a minute. The harness keeps its
connections open (one HTTP client per client goroutine, one upstream
connection per proxied connection), sends at most `-chaos.rate` requests per
second and logs how many connections each scenario opened: a few hundred.

If the operating system still refuses a port ("can't assign requested
address"), the attempt is void: nothing it observed is reported, and the
scenario runs again when ports are available. After three void attempts it
fails with `environment: out of ephemeral ports`, which says nothing about
the server.

## Not covered yet

- Full and slow disks, clock jumps.
- Membership changes during a fault (needs #784).
- Pausing or one-way isolating the leader, which the proxy and the cluster
  already support.
- More than one Pebble shard, the gRPC streams, absolute-expiry topics.
- A soak of hours and its report.
