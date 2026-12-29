# Resilience: fault injection

codeQ promises that an acknowledged task is delivered at least once and that
replicated state survives the loss of a node. `internal/chaos` tests those
promises against real server processes while nodes are killed, paused and
cut off from each other.

This is the first part of roadmap item R4 (#802): the harness and eight
scenarios. Disk and clock faults and the soak report come later.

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
| Restart a node | start it again; a running node gets `SIGTERM` first, as in a rolling restart, and [hands its shards over](cluster-operations.md#stop-a-node) before it ends |
| Pause and resume | `SIGSTOP`, `SIGCONT` |
| Partition | stall every byte between two sets of nodes, both ways |
| One-way partition | stall the bytes one node sends to another; the other direction still flows |
| Latency | delay the bytes one node sends to another |
| Heal | remove every cut and delay |
| Replace a node | remove it through the [routes an operator uses](cluster-operations.md), start it again with an empty data directory and `raft.join`, and add it |
| Lose a disk | kill a node and start it with an empty data directory and the settings it has always had |
| Lose the cluster | `SIGKILL` for every node at once, and their data directories are deleted |
| Restore it | `codeq-server restore` with a [backup](recovery.md), then the start of the one node it wrote |

`raft.peerDialAddrs` (`RAFT_PEER_DIAL_ADDRS`, `id=host:port,...`) exists for
this. It makes a voter dial each peer at the given address instead of the
peer's address in `raft.peers`, which stays what the cluster replicates and
what each voter advertises. When set it has to name every peer except the
node itself; unset, nothing changes. Without it every node would dial a peer
at the same address, and nothing in between could tell the callers apart.
A member record holds one HTTP address for everybody, so the requests that are
forwarded to a node that was replaced go to it directly. Its Raft traffic still
passes the proxies.

A cut stalls a connection; it never drops or reorders bytes inside one. A
stalled request is delivered when the link heals, as TCP would deliver it
after a real partition. Every link has 5 ms of delay in each direction when
nothing is wrong (`-chaos.latency`): a network with no latency hides the
windows that only exist while a message is on its way.

## Workload

- Two producers create tasks on any node. Half of the creates carry a
  client-chosen `taskId`, some an `idempotencyKey`; both kinds are sent again
  while the outcome is unknown, and one in four once more after it was
  acknowledged. Some creates come in pairs that share a `deduplicationKey`, and
  some in batches of two to eight, with creates of all these kinds. The checker holds
  each create of a batch to the same rules as one that comes alone.
  A few tasks are "poison": workers always nack them, so they must end in the
  dead-letter queue.
- Three more producers create tasks of the same kinds and cancel each of them
  within a second. A third of these tasks start with a delay, so that a cancel
  finds some of them waiting, some in the hands of a worker and some finished.
  A cancel is sent again while its outcome is unknown, and one in four once
  more, with another reason, after it was acknowledged.
- One producer creates four to six tasks at a time with a common
  [`concurrencyKey`](dispatch-limits.md#tasks-that-share-a-key), of which two may
  run at once. There are three such keys, and the producers who cancel use them
  too.
- Three producers fill an [ordered](dispatch-limits.md#tasks-in-order) queue, each
  with a key of its own. They wait for the answer to one create before they send
  the next, and send three in a row, so that a task that fails or comes back has
  others behind it. Half of the tasks that a worker nacks there wait four seconds
  for their next delivery, longer than an election takes: the new leader must not
  hand out the ones behind them.
- Twelve worker loops under four worker identities claim with long-poll and
  then complete, fail, nack or abandon the task, or stop answering so the
  lease expires. Some of those come back after the lease is gone and submit
  a result anyway, and some finish just as their lease runs out. Some send
  heartbeats while they work and mostly submit `CANCELLED` when the answer
  tells them of a cancel. A few submit `CANCELLED` without having heard of
  one, which the server must refuse unless there is one.
- Two schedules with `@every 1s` enqueue into a command of their own each: one
  with the defaults, and one with `catchUp` `all`, which has to make up for
  every slot that came while nobody led ([schedules](schedules.md)).
- Half of the creates name a `webhook`, a [receiver](callbacks.md) in the process of
  the test. One event in eight it refuses when it arrives for the first time, and for
  another one in eight it breaks the connection without an answer.
- An operator pauses one of four queues, all but the one of the second schedule and
  the one with the limited keys, sends the pause again after half a second to two
  seconds, resumes the queue and picks the next one. The producers do not know and
  go on.

A client counts only a 2xx as an acknowledgement. 403, 404, 409 and a
`503 feature_unavailable`, the answer of a cluster that does not offer the
request, are refusals. A `503 leader_unavailable` says that nothing was written: the
client sends the operation again, and the checker holds the server to its
word. A write waits for up to two seconds for a new leader before it gets that
answer, so a cluster without a quorum refuses every write only after that time. Any other 5xx, a timeout and a broken connection are an **unknown
outcome**: the operation may or may not have happened, and may still happen
([errors](errors.md#which-requests-to-send-again)).

Every operation goes into a history: who, which node, start, end, outcome.

## Invariants

After the faults, the harness heals everything, restarts what is down,
drains the queues with workers that complete everything, waits until no node
lists a pending callback, reads every task from every node's own store, and
checks:

| | Invariant | Checked as |
|---|---|---|
| I1 | An acknowledged create is never lost | every task whose create got a 2xx is on every node, finished (`COMPLETED`, `FAILED` by a worker's result or by running out of attempts, or `CANCELLED`), with a result some worker submitted; once a result is acknowledged it is how the task ends, and the task is not delivered or finished again, whether or not its lease still stood |
| I2 | Only the lease holder finishes a task | no second delivery while an earlier lease certainly stands; no result, nack, abandon or heartbeat accepted from a worker while another certainly holds the lease; no two deliveries both finished |
| I3 | Idempotent creates | every copy of a create with a `taskId` or `idempotencyKey` is answered with one and the same task; no task changes its creation time |
| I4 | Deduplication | no task is created with a `deduplicationKey` while another of that key still waits for its first claim; no create is answered with a task that was already claimed or cancelled |
| I5 | One task per schedule slot | a schedule's record names one task per slot and no task for two slots, and every task it names is still there; with the defaults no two tasks are created in one second, and the record accounts for every task; with `catchUp` `all` there are as many tasks as slots, however many of them share a second; each schedule fires again after the heal |
| I6 | Progress | after every fault that leaves a majority running and connected, a create is acknowledged within 15 s (`-chaos.recovery`) |
| I7 | Convergence | every node returns the same tasks, results and queue counters, and the same queues as paused |
| I8 | A store never goes back | a node that returned a schedule after one slot never returns it after an earlier one, not after a restart either |
| I9 | Failures are honest | no request is answered `400` or `500`: all of them are valid, so what a fault causes is a `502`, `503` or `504`; a create of which every copy was refused, `leader_unavailable` included, made no task |
| I10 | A paused queue hands out nothing | no task of a queue is delivered while the queue certainly is paused and, with several shards, one node leads them all; an acknowledged pause lasts until somebody resumes the queue |
| I11 | A cancel holds | after an acknowledged cancel no claim returns the task; when the answer says `CANCELLED`, the task was under no valid lease and ends that way; when it shows a request, the request stays on the task, every later heartbeat tells the worker of it, and without a result from the worker the task ends `CANCELLED`; nothing ends `CANCELLED` that nobody cancelled; a cancel finds every task whose create was acknowledged before |
| I12 | A concurrency key holds | no task is delivered while as many others of its key certainly are in progress as its limit allows, which is one in the ordered queue; the ordered queue delivers no task of a key before an earlier one has ended, where the create of the earlier one was answered before the other was sent |
| I13 | The producer hears how a task ended | for every task with a `webhook` the receiver accepts at least one callback; all callbacks for a task have the same event ID and the same body; the event has the type, the status and the result that the nodes show. It starts once every node has answered `GET /v1/codeq/admin/callbacks`, for the tasks that end after that |

"Certainly" matters for I2: delivery is at least once, so a second delivery
after a lease expired or was given back is correct. The checker flags a
second delivery only when the first lease cannot have ended: its claim was
acknowledged, its time has not run out (the server never ends a lease early),
and its worker sent nothing back.

It matters for I10 too: a request to resume whose answer was lost may arrive
much later. To pause a paused queue changes nothing and answers with the
instant its pause began. So when two answers name the same instant, the queue
was paused all the time between them, and only then does the checker look for a
delivery: one that was asked for and answered in that time, or whose lease the
server began in it. With several shards it looks only at the times in which one node
certainly led them all, because another leader hears of the pause
[a moment later](cluster-operations.md#one-leader-for-every-shard). Such a time ends
with the next fault or election.

And it matters for I12. A task counts as in progress from the answer to its claim
until its worker sends something that may end the lease, or until the lease may have
run out. A late result for an earlier delivery ends the lease too when the same
worker has the task again, because the server knows a worker by its name. That an
earlier task had not ended is certain when the server accepts something for it
later: a claim, a heartbeat, a nack, an abandon or a result.

A cluster that was lost and restored has forgotten what happened after the backup,
and so does the history before the checker sees it (`chaos.Loss`). What was
answered before the request for the backup stays, and so does everything after the
restore. What was sent after the backup and answered by the cluster that ended is
taken out. An operation that was under way while the backup was taken may or may not
be in it, so its outcome becomes unknown, and the restored cluster may or may not
repeat a callback that was accepted then. All invariants then hold across the
restore: a task that was finished before the backup is not delivered again, a lease
or a pause that stood then still stands, a callback that was owed then arrives, and
no slot of a schedule has a second task.

The checker (`chaos.Check`) is a pure function of the history and the final
state. Its unit tests feed it one valid run and one run per rule, among them
an acknowledged task that no node can read afterwards: what a server that
acknowledges before it commits would leave behind. After every scenario that
passes, the harness also damages a copy of what it recorded and requires the
checker to notice: it removes an acknowledged task from the final state, gives a
slot of the second schedule a second task, moves a delivery into one of the
pauses, lets a worker claim a task after its cancel, hands out one task of a
concurrency key too many, and one of the ordered queue too early, and removes the
callbacks that the receiver accepted for a task. A scenario in which the checker found
no pause to look at, no waiting task was cancelled, or no callback arrived, fails,
unless the cluster refuses such requests to the end. So does one that handed out no
task with a concurrency key, or no two of one key of the ordered queue.

## Scenarios

| Test | Fault |
|---|---|
| `TestChaos_KillLeader` | kill the leader, restart it, repeat |
| `TestChaos_PartitionLeader` | cut the leader off from both followers, heal, repeat |
| `TestChaos_OneWayPartition` | between the leader and one follower: stall one direction, then the other, then slow the link |
| `TestChaos_PauseFollower` | pause a follower for five to ten election timeouts, resume |
| `TestChaos_PauseLeader` | pause the leader for five to ten election timeouts, resume |
| `TestChaos_RestartLoop` | shut down and start every node in turn |
| `TestChaos_FollowerCatchUp` | kill a follower, keep writing for seconds, restart it and wait until it holds everything finished meanwhile |
| `TestChaos_ReplaceMember` | cut a node off, remove it meanwhile and connect it again; then start it empty and add it while the link to the leader, to the other follower, or between the leader and both is cut |
| `TestChaos_LoseDisk` | cut a follower off while tasks are written, kill both others, connect the follower again and start one of the two without its disk; then start the last one, and remove and add the empty one |
| `TestChaos_RestoreBackup` | take a backup while the leader is cut off, killed or shut down, and repeat; then lose every node, restore the last backup on one of them, add the others to it with empty disks and kill the restored one |
| `TestChaos_LeadersTogether` | in a cluster with four shards: kill, pause or shut down the node that leads them all, once the operator has paused a queue under it, bring it back, repeat. One node has to lead them all again within a minute, and no shard may be handed over without an election before |

In `TestChaos_RestoreBackup` a leader that was cut off is asked for a backup too, and
must not send what it has once the others have gone on without it. A leader that is
killed or shut down is sending one at that moment, to a slow client or to a follower
that passes it on. Such a backup is found to be incomplete, or it arrives whole. Every
whole one has all tasks that were acknowledged before the request for it. After the
restore the same clients go on, and send again what they had created since the backup.
The two nodes that are added have only what the restored one sends them. When it is
killed they go on with that, and no task may be missing.

### A leader that stood still

`TestChaos_PauseLeader` is there for one fault. A leader whose process gets no
CPU for longer than its lease does not notice that time has passed. A container
that is throttled is the common case, in Kubernetes by its CPU limit. A frozen
virtual machine and `SIGSTOP`, which the test uses, do the same. The others
elect another leader and go on. When the process runs again it takes itself for
the leader for a moment, a few milliseconds, and requests wait in its sockets.

A write of such a node fails, because no majority takes its entries. An
answer that needs no commit used to leave it all the same, from a store that
had missed what the new leader did since: a create with the deduplication key
of a task that had finished meanwhile was answered with that task (I4), and a
cancel of a task the new leader had acknowledged was answered
`task_not_found` (I11). The node now asks a majority first, and when it is
told that another leads, the request goes to that leader or is answered
`503 leader_unavailable`
([ADR 0028](adr/0028-one-change-of-a-task-at-a-time.md#answers-without-a-commit)).

The pause shows the fault in about one run of two without that. A test with
real Raft shows it every time: `TestAFormerLeaderAnswersNothingFromItsStore`
in `internal/bootstrap/server` gives one node a lease that does not end, cuts
it off, and asks it for everything its store would answer without a commit.

## Run it

```
make test-chaos         # every scenario with 20 s of faults: about 6 minutes
make test-chaos-long    # 5 minutes of faults per scenario
```

CI runs the short set on every pull request and on `main` (job `chaos`). The
workflow `Chaos (nightly)` runs the long set once a day with the run number
as seed.

`make test-upgrade` uses the same harness, workload and checker to run two
releases in one cluster; [upgrading a cluster](upgrading.md#what-is-tested)
describes it.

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
with the fix of its issue. It is empty now.

The report also carries **notes**: things worth a look that break no
invariant. There is one kind, `stale-counter`: a queue counter that still
counts tasks that are all finished.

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
- One-way isolating the leader, which the proxy and the cluster already
  support.
- More than one Pebble shard, the gRPC streams (and with them the `TaskCancel`
  event), absolute-expiry topics.
- A soak of hours and its report.
