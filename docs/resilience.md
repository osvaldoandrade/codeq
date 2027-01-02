# Resilience: fault injection

codeQ promises that an acknowledged task is delivered at least once and that
replicated state survives the loss of a node. `internal/chaos` tests those
promises against real server processes while nodes are killed, paused and
cut off from each other.

This is roadmap item R4 (#802).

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
| Kill a node while it starts | start it and `SIGKILL` it again after 10 ms to 1.5 s, several times in a row |
| Kill a node as its store opens | start it and `SIGKILL` it 0 to 20 ms after the line that says its store is open, eleven times in a row |
| Leave a node behind a snapshot | kill it and keep it down until the metrics of the two others show a snapshot that ends after its last entry, behind which they have cut their logs |
| Kill a node while a snapshot comes in | start it and `SIGKILL` it when its log says that it receives a snapshot of the leader, that it replaces the state of a shard with one, or that one shard has its snapshot |
| Fill a volume | each node has a small volume to itself; a file beside its data directory takes it to nine tenths, or takes all there is |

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
- Two publishers [publish](subscriptions.md#publishing) messages to two topics. One
  topic has three subscriptions that stay, of which one takes only the messages whose
  metadata calls them odd. The other has none of its own, so a message to it often
  reaches nobody. Four messages in five have a `messageId` of the publisher's, and the
  others take the one that the answer gives them, also when that is an error answer. A
  publish is sent again after `leader_unavailable`, after `publish_incomplete` and
  after no answer, and one in four once more after it was acknowledged. What still
  has no answer when the faults are over is sent again then, and has to be
  acknowledged. Some messages are poison for the subscriptions that stay.
- A client adds a subscription to one of the two topics every few seconds and deletes
  it some seconds later. Each has a name of its own, and one in three takes only the
  even messages. The deletion does not ask to purge the queue, so the server refuses
  it while tasks wait there, and it is sent again.
- Six more worker loops, under the same four worker identities, take the tasks of
  the subscriptions and do to them what the others do to theirs. Only a task of a
  subscription that comes and goes never ends as a dead letter: a dead letter waits
  in its queue for good, and the subscription could not be deleted.
- An operator pauses one of five queues, all but the one of the second schedule and
  the one with the limited keys, and among them the queue of a subscription. It sends
  the pause again after half a second to two seconds, resumes the queue and picks the
  next one. The producers do not know and go on.

A client counts only a 2xx as an acknowledgement. 403, 404, 409 and a
`503 feature_unavailable`, the answer of a cluster that does not offer the
request, are refusals. A `503 leader_unavailable` and a `429 storage_capacity` say
that nothing was written: the client sends the operation again, and the checker
holds the server to its word. A write waits for up to two seconds for a new leader before it gets that
answer, so a cluster without a quorum refuses every write only after that time. Any other 5xx, a timeout and a broken connection are an **unknown
outcome**: the operation may or may not have happened, and may still happen
([errors](errors.md#which-requests-to-send-again)). `503 publish_incomplete` is one of
them: some subscriptions have the message, and the publisher sends it again.

Every operation goes into a history: who, which node, start, end, outcome.

## Invariants

After the faults, the harness heals everything, restarts what is down,
drains the queues with workers that complete everything, waits until no node
lists a pending callback, reads every task from every node's own store, and
checks:

| | Invariant | Checked as |
|---|---|---|
| I1 | An acknowledged create is never lost | every task whose create got a 2xx is on every node, finished (`COMPLETED`, `FAILED` by a worker's result or by running out of attempts, or `CANCELLED`), with a result some worker submitted; once a result is acknowledged it is how the task ends, and the task is not delivered or finished again, whether or not its lease still stood |
| I2 | Only the lease holder finishes a task | no second delivery while an earlier lease certainly stands; no result, nack, abandon or heartbeat accepted from a worker while another certainly holds the lease; none refused as not its own (`not_lease_owner`, `task_not_in_progress`, `task_not_found`) from the worker that certainly holds it; no claim delivered twice on a stream; no two deliveries both finished |
| I3 | Idempotent creates | every copy of a create with a `taskId` or `idempotencyKey` is answered with one and the same task, and a create without either never with that of another; no task changes its creation time |
| I4 | Deduplication | no task is created with a `deduplicationKey` while another of that key still waits for its first claim; no create is answered with a task that was already claimed or cancelled |
| I5 | One task per schedule slot | a schedule's record names one task per slot and no task for two slots, and every task it names is still there; with the defaults no two tasks are created in one second, and the record accounts for every task; with `catchUp` `all` there are as many tasks as slots, however many of them share a second; each schedule fires again after the heal |
| I6 | Progress | after every fault that leaves a majority running and connected, a create is acknowledged within 15 s (`-chaos.recovery`). Before the next fault the harness also asks every node for creates of its own over HTTP, and the run fails if none of them is acknowledged in that time, whatever the other clients got |
| I7 | Convergence | every node returns the same tasks, results and queue counters, and the same queues as paused |
| I8 | A store never goes back | a node that returned a schedule after one slot never returns it after an earlier one, not after a restart either |
| I9 | Failures are honest | every request is valid, so what a fault causes is a `502`, `503` or `504`. None is answered `400`, `401`, `410`, `413`, `422` or `500`; no create, claim or result with `403`, `404`, `409` or `429`, except that a result, nack, abandon or heartbeat may be refused because of its task, and anything with `storage_capacity`. On a gRPC stream the code of the refusal counts in the same way, and a stream that the server ends because of the client counts too; a create of which every copy was refused, `leader_unavailable` included, made no task, and neither did a publish; no publish is refused with `403`, `404` or `409`, because its topic is there and no other message has its ID |
| I10 | A paused queue hands out nothing | no task of a queue is delivered while the queue certainly is paused and, with several shards, one node leads them all; an acknowledged pause lasts until somebody resumes the queue |
| I11 | A cancel holds | after an acknowledged cancel no claim returns the task; when the answer says `CANCELLED`, the task was under no valid lease and ends that way; when it shows a request, the request stays on the task, every later heartbeat tells the worker of it, and without a result from the worker the task ends `CANCELLED`; nothing ends `CANCELLED` that nobody cancelled; a cancel finds every task whose create was acknowledged before |
| I12 | A concurrency key holds | no task is delivered while as many others of its key certainly are in progress as its limit allows, which is one in the ordered queue; the ordered queue delivers no task of a key before an earlier one has ended, where the create of the earlier one was answered before the other was sent |
| I13 | The producer hears how a task ended | for every task with a `webhook` the receiver accepts at least one callback; all callbacks for a task have the same event ID and the same body; the event has the type, the status and the result that the nodes show. It starts once every node has answered `GET /v1/codeq/admin/callbacks`, for the tasks that end after that |
| I14 | A message reaches each of its subscriptions once | every task that an acknowledged publish names is on every node, under the ID `<messageId>:<subscription>`, and is finished there like any task (I1); the answer names every subscription that certainly was there and whose filter takes the message; a publish that is sent after the answer to another one of the same message gets that answer again; no subscription has a task of a message that had its recipients before anybody asked for the subscription, none whose filter does not take the message, and none that the first answer does not name; the tasks that were stored together are there together, which with one shard is the whole message, and one shard never answers `publish_incomplete`; all tasks of a message have one message ID |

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

And for I14. A subscription certainly was there for a message when its creation was
acknowledged before the first publish of the message was sent, and nobody had asked
to delete it when the answer came. The other way round the checker knows by when a
message had its recipients: with the first answer that names tasks, or at the instant
at which the server stamped the first of its tasks. A subscription that somebody
first asked for after that must not have the message, whatever became of the
publishes in between. Every subscription of a run has a name of its own, so that it
was not there before needs no guess. An answer without tasks binds nobody: such a
message has left nothing, and its ID is free. Two publishes of one message that were
under way at the same time have no order either, so their answers may differ. What a
repeat is answered once subscriptions that got the message have been deleted is
reported under a rule of its own, `repeat-forgot-the-message`: the tasks of the first
publish are still there, so the first answer is due, with the tasks of the
subscriptions that are gone, and no subscription that came later may get the
message. v0.9.0 broke it, because it looked for the tasks of a message under the
subscriptions that were left (#1005).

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
concurrency key too many, and one of the ordered queue too early, removes the
callbacks that the receiver accepted for a task, takes a task of an acknowledged
message from every node, and gives a message to a subscription that came after it. A
scenario in which the checker found no pause to look at, no waiting task was
cancelled, no callback arrived, no message was acknowledged with a task, or no
subscription came after a message of its topic, fails, unless the cluster refuses such
requests to the end. So does one that handed out no task with a concurrency key, or no
two of one key of the ordered queue.

## Scenarios

| Test | Fault |
|---|---|
| `TestChaos_KillLeader` | kill the leader, restart it, repeat |
| `TestChaos_PartitionLeader` | cut the leader off from both followers, heal, repeat |
| `TestChaos_OneWayPartition` | between the leader and one follower: stall one direction, then the other, then slow the link |
| `TestChaos_PauseFollower` | pause a follower for five to ten election timeouts, resume |
| `TestChaos_PauseLeader` | pause the leader for five to ten election timeouts, resume |
| `TestChaos_RestartLoop` | shut down and start every node in turn. No create that a client sends again may fail a second time |
| `TestChaos_KillBeforeReady` | kill a node, then start it and kill it again before it is ready, two to five times; then let it start |
| `TestChaos_KillInTheFirstMilliseconds` | kill a node, then start it and kill it within 20 ms of the moment its store is open, eleven times; then let it start, and ask it at once for the schedules and for tasks that it had returned before. It may refuse while it is not ready, and must not answer from a store that went back (I8) |
| `TestChaos_FollowerCatchUp` | kill a follower, keep writing for seconds, restart it and wait until it holds everything finished meanwhile |
| `TestChaos_ReplaceMember` | cut a node off, remove it meanwhile and connect it again; then start it empty and add it while the link to the leader, to the other follower, or between the leader and both is cut |
| `TestChaos_LoseDisk` | cut a follower off while tasks are written, kill both others, connect the follower again and start one of the two without its disk; then start the last one, and remove and add the empty one |
| `TestChaos_RestoreBackup` | take a backup while the leader is cut off, killed or shut down, and repeat; then lose every node, restore the last backup on one of them, add the others to it with empty disks and kill the restored one |
| `TestChaos_MembersAcrossACut` | cut a node off and ask the two others to remove one of them, which they have to refuse; replace the node behind the cut and end the cut while it is added; ask a leader that is cut off to remove a follower and end the cut meanwhile |
| `TestChaos_MembersAcrossACutShards` | the same with three shards, where every change of the members is three changes |
| `TestChaos_FullDisk` | fill the volume of the leader, of the leader and a follower, above the threshold of the [guard](storage-safety.md); fill the volume of the leader to the brim; make room again each time |
| `TestChaos_Shards` | in a cluster with three shards, at the node that leads most of them or at one that leads none: kill, cut off, pause, stall one direction, shut down. After each step every shard has to take writes again |
| `TestChaos_KillWhileASnapshotLoads` | in a cluster with three shards: kill a node and leave it down until the others can only send it snapshots; start it and kill it two to five times while they come in; then let it start. It has to become ready and to hold everything, in every shard (`-chaos.duration` of five minutes or more) |
| `TestChaos_ClockSteps` | set the clock of the machine forward by half an hour and back, back by two hours and forward again, and forward by two hours (Linux, `-chaos.clock`) |
| `TestChaos_Soak` | rounds of faults picked at random from all of the above, each on a new cluster (`-chaos.soak`) |
| `TestChaos_LeadersTogether` | in a cluster with four shards: kill, pause or shut down the node that leads them all, once the operator has paused a queue under it, bring it back, repeat. One node has to lead them all again within a minute, and no shard may be handed over without a reason: an election before, or the stop of its node, which [hands its shards over](cluster-operations.md#stop-a-node) |
| `TestChaos_FanOut` | while messages are published: cut the leader off, kill it, stop it with `SIGSTOP`, and shut it down. Each time the two others create a subscription, and then every node gets a message, also the one that is cut off or stands still, which is asked for a subscription of its own as well |
| `TestChaos_FanOutShards` | the same with three shards, and messages to every node while the shards have their leaders on different nodes |
| `TestChaos_StreamsKillLeader`, `TestChaos_StreamsPartitionLeader`, `TestChaos_StreamsStop`, `TestChaos_StreamsRestartAll` | with producers and workers on gRPC streams beside the HTTP clients: kill the leader, cut it off, shut a node down, and restart all nodes. Each time every client has to come back by itself within 15 s ([clients on streams](#clients-on-streams)) |

In `TestChaos_RestoreBackup` a leader that was cut off is asked for a backup too, and
must not send what it has once the others have gone on without it. A leader that is
killed or shut down is sending one at that moment, to a slow client or to a follower
that passes it on. Such a backup is found to be incomplete, or it arrives whole. Every
whole one has all tasks that were acknowledged before the request for it. After the
restore the same clients go on, and send again what they had created since the backup.
The two nodes that are added have only what the restored one sends them. When it is
killed they go on with that, and no task may be missing.

### A node that is stopped in order

`TestChaos_RestartLoop` sends every node a `SIGTERM` in turn. A node that is told
to stop [hands its shards over](cluster-operations.md#stop-a-node) without an
election and passes on what still reaches it, and a node that is down refuses the
connection, which sends a client to the next one. So the scenario requires that no
create fails twice in a row. Only an attempt at a node that was down does not count
as the second failure: that the client asked it says nothing about the cluster.

### A start that dies at once

`TestChaos_KillInTheFirstMilliseconds` is there for one defect (#992). A start
that was killed after it had opened its store, and before its Raft group ran,
left a store that the next start did not trust. That start built its state again
from the log, and meanwhile the node answered reads from what was rebuilt so far:
with a schedule as it had been fifteen seconds before. The soak found it in one
round of nine, with a start that had lived for 28 ms.

The scenario kills a node, starts it eleven times and kills it 0 to 20 ms after
the line that says its store is open. The kills count from that line and not
from the start, because a machine decides how long a store takes to open: 16 ms
on a runner of CI, 280 ms on a laptop that is busy. Then it starts the node on
links that are slower by 200 ms, so that what the leader has committed reaches
it that much later, and asks it without a pause, until it is ready, for the
schedules and for tasks that the node had returned before the kill. A node that
is not ready may refuse a read with `503 leader_unavailable`. What it answers
has to be at least as new as its last answer before the kill: no schedule after
an earlier slot, which the checker finds (I8), and no schedule or task that is
missing, which the scenario finds. It logs in how many of its starts the node
built its state again.

### A full volume

`TestChaos_FullDisk` needs a small volume for each node (`-chaos.volumes`) and is
skipped without them. The nodes run with the guard as it is shipped, except that it
looks at the volume every second.

- **Above the threshold.** A file takes the volume of the leader to nine tenths.
  Within ten seconds the leader has to refuse a create with `429 storage_capacity`.
  Tasks that became ready after that have to be claimed and finished all the same.
  Then the file goes, and a create has to be acknowledged again without anybody's
  help (I6). The same with the leader and one follower together.
- **To the brim.** The file takes everything. A node that notices in time gives up
  its reserve and goes on with that. One that writes first is refused the write
  and ends, as the [storage guide](storage-safety.md#when-a-sync-fails) says it
  does; its log has to say why. If its reserve is still there, it has to start
  again on the volume as it is, because a start gives the reserve up before it
  opens the store. Then the file goes.

The answer `storage_capacity` says that nothing was written, so the clients send
the create again and the checker holds the server to its word (I9). Everything
that was acknowledged before, during and after has to be there at the end (I1),
on the node whose volume was full as on the others (I7).

A Raft snapshot is written every two minutes at the earliest, so only the long
runs fill a volume while one is under way.

### Several shards

Every shard is a Raft group of its own on the one port of a node. After a fault
each elects a leader, often on different nodes, and a write goes to the leader of
its shard. `TestChaos_Shards` therefore asks more of a recovery than the scenarios
with one shard: after every step, creates with names of their own, eight for each
shard on average, are sent to all nodes and all of them have to be acknowledged
within the bound of I6. The harness does not know which name goes to which shard;
with that many, a shard that is asked by none is one case in tens of thousands.
`TestChaos_MembersAcrossACutShards`, `TestChaos_FanOutShards` and every second round
of the soak run with three shards too.

### Clients on streams

The workers and producers of `TestChaos_Streams…` are those that users have,
`pkg/workerclient` and `pkg/producerclient`. They hide most of what goes wrong: they
try again, and tell their user only the end. So the harness also notes what goes over
the wire, and the checker judges every answer that a client can get:

| Answer | What may be wrong with it |
|---|---|
| a task, or a batch of them | it is under a valid lease (I2), it is finished (I1), its ID has two creations (I3), or it came before under the same claim (I2) |
| the end of a delivery is accepted | the worker did not hold the lease (I2), or the task was finished (I1) |
| it is refused | the worker certainly held the lease (I2), or the refusal says that the request was wrong (I9) |
| a lease is renewed | it ends before the time that the worker asked for, which the next delivery shows (I2) |
| a cancel | nobody has asked for it (I11) |
| a create is accepted or refused | as over HTTP (I1, I3, I9) |
| a claim is refused, or the stream ends with an error | the refusal blames the client (I9) |

A `Drain` is not judged by itself, and neither is the address of a leader: a client that
they lead astray does not come back in time. A worker is back when the server has
acknowledged the end of a task that it claimed after the fault, a producer when a create
that it began after the fault is acknowledged.

### Messages to topics

Every scenario publishes, so each fault of this page meets messages on their way.
Two scenarios aim at what a publish depends on: the node that leads, and the
subscriptions as that node knows them.

`TestChaos_FanOut` takes the leader away in four ways, one after the other: it is
cut off from the two others, killed, stopped with `SIGSTOP`, and shut down. The first
round is always the cut, and the order of the others depends on the seed. In each
round:

- The two nodes that are left create a subscription, which they have to do within
  the bound of I6.
- When that is acknowledged, every node that listens gets a message. A node that is
  cut off or stands still listens too: it does not know of the subscription, and it
  took itself for the leader a moment ago. Whatever it answers, the subscription has
  to get every one of these messages that is acknowledged (I14), which a leader
  that answered from what it knew would not give it.
- A node that is cut off or stands still is asked for a subscription of its own as
  well. It can refuse, or pass the request on once it is back, and the checker takes
  either.
- The leader comes back. Once it or another node leads everything, every message of
  the round is sent once more, also those that were acknowledged: the answer has to
  be the first one again.
- Then the subscriptions of the round are deleted, and the messages are sent a third
  time. Their tasks are still there, so the answer is the first one once more, with
  the task of a subscription that is gone, and no subscription that has come since
  gets the message. This is the round that showed #1005.

`TestChaos_FanOutShards` does the same with three shards. There the tasks of a
message go to the shards that own their IDs, in one write for each. A message with
an ID of the publisher's needs one node that leads every shard, because a task of an
earlier publish can be on any of them, and one that the server names needs the first
shard and every shard that gets a task
([several shards](subscriptions.md#several-shards)). After a fault the shards elect
their leaders one by one, on different nodes more often than not. The scenario looks
for that moment and sends four messages into it, two of either kind. Each is refused
as a whole, or acknowledged because one node led what it needed by then, or answered
`publish_incomplete` and completed by a repeat. The scenario logs how many arrived so
and how they were answered. A run in which no fault left the leaders apart goes on
for up to six more rounds, and fails as [no fair run](#when-a-nightly-run-is-red) if
it still saw none.

With 20 s of faults the scenario with one shard has time for all four ways, and the
one with three shards for about three of them, because it waits until one node leads
every shard before the next round.

### A node behind a snapshot

A node that was down for seconds gets the entries it lacks. One that was down
for long cannot: the leader has written a snapshot since and cut its log behind
it, so it sends the snapshot, and the node replaces the state of the shard with
it. Until that is done its store holds nothing of the shard, or a part. The other
scenarios never get there, because a node looks only every two to four minutes
whether its log has grown by 8192 entries, and keeps 2048 entries behind the
snapshot it writes then.

`TestChaos_KillWhileASnapshotLoads` runs three shards with `RAFT_TRAILING_LOGS=128`.
How long the node has to stay down it reads from the metrics of the others, not
from the clock:

- It kills a node and waits until every shard has acknowledged a write. What
  the two others call committed then is at least what the node has.
- It reads the metrics of the two others until each has, for every shard, a
  snapshot that was begun after the node had applied 256 entries more than that.
  Such a node has cut its log behind the last entry of the one that is down, so
  whichever of the two leads a shard can only send its snapshot. With the
  workload of the harness that took between 5 min 42 s and 7 min 30 s in the
  first forty runs on runners of CI, and three times as long on a busy machine;
  after twenty-five minutes the scenario gives up and says that it did not get
  its fault.
- It starts the node and stops its process with `SIGSTOP` as soon as one, two or
  all three of its Raft groups run, for a little more than ten seconds, as on a
  machine that has no CPU for it. A leader asks a node that it did not reach only
  every 10.24 seconds, so without that its snapshot would come seconds after the
  start. With it the requests of the leaders wait at the port of the node, and
  when the process goes on the snapshots arrive while it opens the other groups
  and reads the queues from its store. The links of the node are slower by up to
  60 ms, another delay each time, so that a snapshot meets another moment of the
  start.
- It kills the node at a line of its log: when it receives a snapshot, when it
  has it on its disk and replaces the state of the shard, or when one shard is
  done and the others are not. Two to five times, each after a start as above. A
  leader sends its snapshot again until it has the answer to it, and none after
  that. So the node is killed behind an installed snapshot at most once, and the
  last kill comes while a snapshot is received: the next start then has one to
  get, in all but a few runs.
- It starts the node once more, held in the same way, and does not kill it. As
  soon as the node has installed a snapshot, what it sends to the others is
  stalled for a little more than ten seconds, which is how long a leader waits
  for an answer. The leader has the answer to the snapshot by then and sends the
  entries behind it; the node takes them, and its answer to them never arrives.
  The leader sends them again, to a node whose log no longer ends at the
  snapshot. A broken connection does that too, or a disk that takes ten seconds
  for the write. The scenario logs how many entries the node had taken behind
  the snapshot when its answers were let through again, or that no snapshot came
  in this start and nothing was held back.
- Then it leaves the node alone. The node has to become ready, every shard has
  to take writes, and the node has to return every task that was finished
  before, from its own store. At the end it is compared with the others like any
  node (I7).

A process that ends by itself during any of the starts fails the scenario. So
does a run in which the node got the entries of a shard instead of a snapshot:
it did not have its fault, and must not pass for one that had. The scenario logs
each start in which a snapshot was being loaded while the node read its queues,
which is the moment the stop aims at.

The groups of the shards open one after the other, so with three shards the
snapshot of the first can arrive while the others still open. That is why the
scenario has three, and why the rounds of the soak with three shards do the same
once, when a third of the round is over.

It runs when `-chaos.duration` is five minutes or more, which the long set and
the soak give it, and takes eleven to thirteen minutes: six or seven until the
others have their snapshots, and nearly half a minute for each start.

Before v0.8.0 the scenario found two defects, in four seeds of six each. A node
that got a snapshot while it started ended with "this node is loading a snapshot
of the shard" (#950). And a node whose answer to the first entries behind a
snapshot was lost refused them when they came again, was sent the same snapshot,
and went on like that until the leader wrote a newer one (#958): several hundred
installs and tens of thousands of refusals in a run of a quarter of an hour,
where a run that passes has one install for each shard and no refusal behind a
snapshot. The two columns of the report exist for that.

### The clock

codeQ keeps the end of a lease, the moment a delayed task becomes ready and the
slots of a schedule as instants of the wall clock. Raft measures its heartbeats
and its lease on the clock that no step moves.

A step cannot be given to one node. A Go program reads the clock without the C
library, so a preloaded library such as libfaketime sees none of it, and Linux
gives a process no wall clock of its own. `TestChaos_ClockSteps` sets the clock of
the whole machine with `sudo date`, which all three nodes share: a step for the
cluster as a whole, as a time service that was away makes it, and **not a
difference between the nodes**. That is not covered.

The scenario runs without the workload of the others, because their checker
compares the times of the server with one another and takes a lease to last as
long as it was granted for. It asks one thing after the other, around each step:

- The node that led still leads, in the same term: no step causes an election.
- A create is acknowledged, and a create with the idempotency key of a finished
  task is answered with that task.
- A task in the hands of a worker for five minutes is finished by exactly one
  worker: by the one that had it, or, when the step ended the lease, by the one
  that got it then. Never by both and never by nobody. A step forward of half an
  hour or more does end the lease, and the result of the first worker is refused;
  after a step back the lease lasts longer by the step.
- A task that was to wait for an hour is handed out after a step forward of two
  hours, and not after a smaller one or a step back.
- A schedule that fires every five seconds: where the clock has not been before,
  the one with the defaults makes a task or two for the time that was skipped,
  and the one with `catchUp` `all` makes up for as many slots as it is allowed.
  Where the clock has been, every slot has its task and no other is made, so
  after a step back a schedule is silent until the clock is where it was. No slot
  ever has two tasks.

It needs `-chaos.clock` and a machine of its own, and runs in the nightly workflow
in a job of its own.

### The soak

`make test-chaos-soak` runs `TestChaos_Soak` for two hours (`SOAK=`): rounds of
ten minutes of faults (`SOAK_ROUND=`), each on a new cluster with a seed of its
own, with one shard and with three in turn. A round picks one fault after the
other at random from all the harness has, the full volumes among them when it is
given volumes, and is checked like any scenario. Ten minutes are long enough for
Raft snapshots, for the log to be cut behind them and for the store to be
compacted while faults go on, which the short scenarios never see. A round with
three shards also leaves [a node behind a snapshot](#a-node-behind-a-snapshot)
once, which no fault picked at random does: the nodes are restarted too often to
write one.

A node with three shards has written about 100 MiB after such a round, so the
volumes of the soak hold 384 MiB each. On volumes that are too small the leader
refuses new tasks by the end of a round, as the guard is meant to, and the round
fails; the harness then says that the volumes are full of what the nodes
themselves have written.

A round ends with its cluster. **Nothing here keeps one cluster for hours**, so
what only shows after days of one store, such as the retirement of old tasks, is
not covered by it.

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

The entry of such a write could also stay in the log of that node (#1007). hashicorp/raft
handles a heartbeat beside its main loop, and gives an entry the term that the
node knows when the entry is written. When the heartbeat of the new leader came
first, the write went into the log under the term of the new leader, whose own
entry with that index and term then passed for a copy of it. The node kept its
entry, applied it, and had a state that no other node has: in `TestChaos_Shards`
one ready task too many in the counters of one queue (I7), because the task had
been created by the others as well. The first heartbeat of a term now goes through
the main loop, where a leader ends its loop before it writes another entry.
`TestAFormerLeaderWritesNothingUnderTheNextTerm` in `internal/raft` lets nothing
but that heartbeat reach a former leader and hands it a write.

## Run it

```
make test-chaos         # every scenario with 20 s of faults: about 15 minutes
make test-chaos-long    # 5 minutes of faults per scenario
make test-chaos-soak    # rounds of random faults for two hours
```

CI runs the short set on every pull request and on `main` (job `chaos`). The
workflow `Chaos (nightly)` runs the long set, the soak, the steps of the clock and
[every fuzz target](#fuzzing) once a day, with the run number as seed. Each job
puts a table of its scenarios into the summary of the run: seed, operations,
tasks, faults, how long the cluster took to acknowledge a write again, and the
result. `-chaos.report` names the file for it.

Two columns of the table are counted in the logs of the nodes, because a scenario
that passes keeps none: how often a node installed a snapshot of a leader, and how
often one refused entries because it lacked the entry before them. When a cluster
starts, each follower refuses once for each shard, and a leader that looks for the
place where a node goes on adds a few. Thousands mean that the two do not find
it. Each scenario also logs both figures for every node.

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
| `-chaos.volumes` | | three directories, each a small volume of its own, for the scenarios that fill a disk; they are skipped without |
| `-chaos.soak` | `0` | time the soak runs; it is skipped without |
| `-chaos.clock` | `false` | let `TestChaos_ClockSteps` set the clock of the machine |
| `-chaos.report` | | file that gets a row of a Markdown table for every scenario |

`scripts/chaos-volumes.sh up <directory> [MiB]` makes three volumes and prints
the value for `-chaos.volumes`: tmpfs on Linux, which asks for `sudo`, and disk
images on macOS. `down` removes them. A volume holds 96 MiB unless a size is
given. That is enough for the short set; the nightly run asks for 384 MiB, because
a node writes more than 96 MiB in a round of the soak. The harness refuses a
directory that is no volume of its own or holds more than 1 GiB, because it fills
what it is given.

```
make test-chaos CHAOS_ARGS="-chaos.volumes=$(scripts/chaos-volumes.sh up /tmp/codeq-volumes)"
```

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

## Fuzzing

`make fuzz` fuzzes every fuzz target of the module, one after the other, for ten
seconds each (`FUZZ_TIME=`). `scripts/fuzz.sh` finds the targets in the test files,
so a new one needs no entry anywhere. The nightly workflow gives each a minute.
An input that fails is written to `testdata/fuzz/<target>/` beside the test, and
the job uploads it: commit it with the fix, and `go test` runs it from then on.
The tests of every pull request run the targets on their seed inputs only.

## When a nightly run is red

A job of `Chaos (nightly)` is red for a defect, or because a scenario had no fair
run. The rule for the second: **the scenario failed with `environment:`**. Such a
run is repeated with its seed; a scheduled run takes the seed from its number, and
every scenario prints it. Anything else is explained before it is repeated.

```
gh workflow run chaos-nightly.yml -f seed=<seed>
```

| The log says | Then |
|---|---|
| `environment: out of ephemeral ports` | The runner had no local port left, three times in a row. Run again |
| `environment: … the volumes are too small for this run` | The nodes filled their volumes with their own data. Give `scripts/chaos-volumes.sh` a larger size in the workflow, and run again |
| `environment: … logs were not cut behind a new snapshot within 25m0s` | The nodes that stayed wrote no snapshot in time. Run again; twice in a row means the workload writes too little for one |
| `environment: … the clock of the machine …` | Something else set the clock of the runner, or the runner does not allow it. Run again; twice in a row means the image of the runner has changed |
| `environment: … no publish arrived while the shards had their leaders on different nodes` | Every fault of `TestChaos_FanOutShards` left all shards with one node, round after round. Run again; twice in a row means that the shards no longer elect their leaders apart, and the scenario has to look for its fault in another way |
| `VIOLATION: I…`, or `PROBLEM:` with a node that `exited on its own`, `was not ready`, `still lacks … finished tasks`, or creates that `failed twice in a row` | Look for a defect of the server. The artifact of the job has the history and the logs of the nodes |
| the same, and `load of the machine` far above the number of CPUs | The runner was too busy for the bounds. Run again with the seed: a defect shows again |
| `got a snapshot of … shards … did not get its fault` | The scenario was wrong about what the leaders keep: a defect of the harness, not of the server |
| `panic: test timed out after 3h0m0s` | The long set took longer than it may. A scenario that waited for a server is a defect; a runner at half its speed is not |
| `Failing input written to testdata/fuzz/…` (job `fuzz`) | A defect of the code behind the target. The job uploads the input: commit it with the fix |
| a fuzz target fails without that line | The fuzzing engine or the runner. Run again |
| the job ends without a result: a lost runner, a download that failed in a setup step | Run again |

A scenario that failed with `environment:` may have reported violations too. They
count only if they show again. A scenario that is reported as **skipped** broke
only invariants with an open issue, and does not make its job red.

## Not covered

- A slow disk. Nothing that needs no root makes one, and the harness does not
  ask for more than `sudo mount` and `sudo date`.
- Clocks that differ between the nodes ([the clock](#the-clock)).
- A volume that fills while a Raft snapshot is written, in a running cluster.
  `TestASnapshotThatFindsTheVolumeFull` in `internal/raft` fails the write of a
  snapshot, at the state and at the metadata, on one voter.
- One cluster that runs for hours or days ([the soak](#the-soak)).
- A cancel of a task that a worker on a stream holds, a publish on the producer stream,
  and absolute-expiry topics. The scenarios with gRPC streams (`TestChaos_Streams…`)
  create, claim, renew and finish tasks, and have neither a paused leader, nor several
  shards, nor a full disk. A `TaskCancel` that nobody asked for is found.
- Of the [topics with subscriptions](subscriptions.md): a message with a
  `concurrencyKey` and a subscription that is `ordered`, a subscription that is
  deleted with `purge=true` or whose filter or policy changes, a message whose tasks
  are too large for one write, and everything that begins when the tasks of a message
  have been removed after their retention, which takes a day.

## Report of a run

The workflow `Chaos (nightly)`, started on 2026-12-29 with seed 6
([run 52438704379](https://github.com/osvaldoandrade/codeq/actions/runs/52438704379)),
on runners `ubuntu-latest` of GitHub with four CPUs. It ran on commit `fbd4f0f1d`:
this change as it was before the report and before
`TestChaos_KillInTheFirstMilliseconds`, on `06c8a3de8` of `main`, which is v0.8.0
and the first changes of v0.9.0. The tables and figures below are copied from
that run. A later run has its own in its summary.

| Job | Result | Minutes |
|---|---|---|
| `chaos (long)` | success | 126 |
| `chaos (soak)` | failure | 129 |
| `chaos (clock)` | success | 3 |
| `fuzz` | success | 12 |

**The soak is red, and that is a finding.** Round 7 has one violation, I8: a node
answered a read of a schedule with the state of fifteen seconds before. The node
had been killed 28 ms after one of its starts. The start after that took its
store for one that had been opened without Raft, built the state again from the
log, and answered reads from what was rebuilt so far (#992). It is a defect of
the server, repaired in the same release as this report, and
`TestChaos_KillInTheFirstMilliseconds` repeats those early kills in every run
of the short set since. The report shows the run as it was. A release needs a
green run of this workflow on its own commit (#803).

### The long set

18 scenarios, 737,474 operations, 160,938 tasks and 1,927 faults; the nodes installed 6 snapshots of a leader and refused entries 203 times. Each row was checked against every invariant of [the list above](#invariants), and a scenario that passed then damaged a copy of its own record and required the checker to notice.

| Scenario | Seed | Faults for | Operations | Tasks | Faults | A write was acknowledged again after (median, longest) | Snapshots installed | Entries refused | Result |
|---|---|---|---|---|---|---|---|---|---|
| `TestChaos_FullDisk` | 6 | 5m0s | 47605 | 6895 | 150 | 557ms, 1.065s | 0 | 2 | passed |
| `TestChaos_LeadersTogether` | 6 | 5m0s | 58852 | 13152 | 55 | 25ms, 4.016s | 0 | 23 | passed |
| `TestChaos_MembersAcrossACut` | 6 | 5m0s | 42366 | 9902 | 124 | 26ms, 43ms | 0 | 18 | passed |
| `TestChaos_MembersAcrossACutShards` | 6 | 5m0s | 44024 | 10123 | 91 | 21ms, 50ms | 1 | 49 | passed |
| `TestChaos_KillLeader` | 6 | 5m0s | 51481 | 9457 | 181 | 39ms, 1.36s | 0 | 3 | passed |
| `TestChaos_PartitionLeader` | 6 | 5m0s | 24073 | 5204 | 175 | 21ms, 39ms | 0 | 2 | passed |
| `TestChaos_OneWayPartition` | 6 | 5m0s | 33533 | 7728 | 187 | 26ms, 59ms | 0 | 2 | passed |
| `TestChaos_PauseFollower` | 6 | 5m0s | 30286 | 7173 | 187 | 26ms, 45ms | 0 | 2 | passed |
| `TestChaos_PauseLeader` | 6 | 5m0s | 14727 | 3223 | 129 | 35ms, 2.143s | 0 | 2 | passed |
| `TestChaos_RestartLoop` | 6 | 5m0s | 48036 | 11311 | 49 | 27ms, 39ms | 0 | 2 | passed |
| `TestChaos_KillBeforeReady` | 6 | 5m0s | 45993 | 10692 | 108 | 28ms, 830ms | 0 | 2 | passed |
| `TestChaos_FollowerCatchUp` | 6 | 5m0s | 45732 | 10827 | 31 | 30ms, 41ms | 0 | 2 | passed |
| `TestChaos_RestoreBackup` | 6 | 5m0s | 40098 | 8372 | 123 | 29ms, 2.14s | 2 | 4 | passed |
| `TestChaos_ReplaceMember` | 6 | 5m0s | 41848 | 9826 | 121 | 25ms, 92ms | 0 | 21 | passed |
| `TestChaos_LoseDisk` | 6 | 5m0s | 44568 | 8735 | 137 | 26ms, 61ms | 0 | 51 | passed |
| `TestChaos_AttemptWithoutPortsIsVoid` | 6 | 5m0s | 425 | 77 | 1 | 40ms, 40ms | 0 | 2 | passed |
| `TestChaos_Shards` | 6 | 5m0s | 42467 | 9795 | 72 | 28ms, 2.131s | 0 | 10 | passed |
| `TestChaos_KillWhileASnapshotLoads` | 6 | 5m0s | 81360 | 18446 | 6 | 24ms, 38ms | 3 | 6 | passed |

### The soak

9 rounds, 803,331 operations, 181,923 tasks and 1,045 faults; the nodes installed 21 snapshots of a leader and refused entries 83 times.

| Scenario | Seed | Faults for | Operations | Tasks | Faults | A write was acknowledged again after (median, longest) | Snapshots installed | Entries refused | Result |
|---|---|---|---|---|---|---|---|---|---|
| `TestChaos_Soak/round-1` | 7 | 10m0s | 87302 | 20057 | 118 | 26ms, 2.131s | 0 | 6 | passed |
| `TestChaos_Soak/round-2` | 8 | 10m0s | 90857 | 20555 | 69 | 27ms, 2.127s | 3 | 11 | passed |
| `TestChaos_Soak/round-3` | 9 | 10m0s | 83715 | 18821 | 184 | 23ms, 2.136s | 1 | 11 | passed |
| `TestChaos_Soak/round-4` | 10 | 10m0s | 90881 | 20817 | 80 | 21ms, 2.141s | 3 | 11 | passed |
| `TestChaos_Soak/round-5` | 11 | 10m0s | 81656 | 18329 | 171 | 25ms, 2.141s | 1 | 7 | passed |
| `TestChaos_Soak/round-6` | 12 | 10m0s | 91042 | 20617 | 68 | 23ms, 2.131s | 3 | 13 | passed |
| `TestChaos_Soak/round-7` | 13 | 10m0s | 89411 | 20581 | 125 | 24ms, 2.133s | 2 | 7 | **failed**: 1 violations, 0 problems |
| `TestChaos_Soak/round-8` | 14 | 10m0s | 101913 | 23237 | 78 | 24ms, 2.129s | 6 | 11 | passed |
| `TestChaos_Soak/round-9` | 15 | 10m0s | 86554 | 18909 | 152 | 26ms, 2.134s | 2 | 6 | passed |

### The clock

```
03:41:03.503  the clock of the machine is moved by 30m0s, 30m0s in all
after step 1, by 30m0s: the lease of 300 s was ended by the step: true
after step 1, by 30m0s: the schedule with the defaults made 3 tasks, the one that catches up 104
03:11:26.138  the clock of the machine is moved by -30m0s, 0s in all
after step 2, by -30m0s: the lease of 300 s was ended by the step: false
after step 2, by -30m0s: the schedule with the defaults made 0 tasks, the one that catches up 0
01:11:57.080  the clock of the machine is moved by -2h0m0s, -2h0m0s in all
after step 3, by -2h0m0s: the lease of 300 s was ended by the step: false
after step 3, by -2h0m0s: the schedule with the defaults made 0 tasks, the one that catches up 0
03:12:27.919  the clock of the machine is moved by 2h0m0s, 0s in all
after step 4, by 2h0m0s: the lease of 300 s was ended by the step: true
after step 4, by 2h0m0s: the schedule with the defaults made 0 tasks, the one that catches up 0
05:12:39.277  the clock of the machine is moved by 2h0m0s, 2h0m0s in all
after step 5, by 2h0m0s: the lease of 300 s was ended by the step: true
after step 5, by 2h0m0s: the schedule with the defaults made 1 tasks, the one that catches up 102
03:12:47.203  the clock of the machine is moved by -2h0m0s, 0s in all
--- PASS: TestChaos_ClockSteps (131.77s)
```

### Fuzzing

| Target | Package | Inputs run | Result |
|---|---|---|---|
| `FuzzParseCron` | `internal/application/schedules` | 401,501 | passed |
| `FuzzResolveTenantID` | `internal/authclaims` | 3,341,565 | passed |
| `FuzzIdempotencyKeyForms` | `internal/core/task` | 86,239 | passed |
| `FuzzClaimWaitSeconds` | `internal/leaderforward` | 280,740 | passed |
| `FuzzForwardTarget` | `internal/leaderforward` | 307,112 | passed |
| `FuzzCanonicalPayload` | `internal/server/http/tasks` | 135,129 | passed |
| `FuzzCreateExpiryContext` | `internal/server/http/tasks` | 137,537 | passed |
| `FuzzStorageIdempotencyKey` | `internal/server/http/tasks` | 51,676 | passed |
| `FuzzRead` | `internal/storage/queuekey` | 699,884 | passed |

### What ran where

- Everything above ran on runners of GitHub, the four jobs side by side and each
  on a machine of its own: three server processes, the workload, the proxies
  between the nodes and the checker together. The volumes of the scenarios that
  fill one were tmpfs of 384 MiB.
- These are the figures of one run with one seed. The workflow repeats it with
  another seed every night, and puts its tables into the summary of each run.
- Nothing here ran on machines of their own, on real disks or over a real
  network. What that leaves out is under [Not covered](#not-covered).

