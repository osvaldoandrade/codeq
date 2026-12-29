# ADR 0028: One change of a task at a time

- **Status**: Accepted
- **Date**: 2026-12-25
- **Deciders**: @osvaldoandrade (maintainer)
- **Tracks**: issues #818 and #884

## Context

Every change of a stored task is a read, a decision and a commit on the leader.
Two of them could read the same state and commit one after the other, and the
second undid the first. A claim marks its task as in flight and the delayed move
has one flag per queue (ADR 0009), but results, nacks, heartbeats and the two
places that requeue an expired lease had nothing in common.

ADR 0007 and ADR 0009 list such windows and leave them to a later change. The
fault-injection harness (#802) showed what they cost (#818):

- A result was submitted as its lease ran out and was answered with `200`. The
  requeue of the lease, decided before the result, was committed after it. The
  task ran again and the second result replaced the first.
- Two requeues of one lease, a result and a delayed move left a task `PENDING`
  in no queue. Its create and its result were acknowledged, and it never
  finished.

A result also took two commits, one for the record and one for the end of the
task, and a lease ended up to a second early because its end was cut to whole
seconds.

## Decision

1. **A change of a task holds the stripe of the task from the read it was
   decided on to the commit.** A store has 65,536 locks, the stripes, which its
   tasks share by the hash of their ID (`lockTask` in
   `internal/storage/adapter/pebble/task_stripes.go`). This holds for a result,
   a nack, a defer, an abandon, a claim the server takes back, a heartbeat, a
   progress report, the requeue of an expired lease by the reaper and by a
   claim, the delayed move, a claim, the requeue and the deletion of a dead
   letter, and retention.
2. **The order is always the same**: the leader gate, the stripes, the read, the
   commit, the lease table. A change of several tasks takes all their stripes in
   one call, in ascending order. The in-flight mark and the delayed-move flag
   are taken before a stripe; `absoluteMu` and `dispatchMu` inside it.
3. **What was read before the stripe only says where to look.** The lease of a
   task ends only if the stored task is `IN_PROGRESS` and the lease in its body
   has run out. The lease table in memory is a copy of the bodies and decides
   nothing.
4. **Finishing a task is one commit**: the result, the task, its index entries
   and, for a failed task, its dead-letter entry.
5. **The holder of a lease that has run out may finish its task until the
   requeue is committed.** The work is done and nobody else has the task. After
   that the answer is `task_not_in_progress`.
6. **The end of a lease is rounded up** to the next whole second.

Two changes take no stripe. A create writes a task nobody else knows yet, or
holds the lock of the ID its caller chose (ADR 0008). The retirement of a task
past its absolute deadline has a lock of its own, which every commit of such a
task passes (ADR 0013).

Retention is the exception to the third rule (#946). What it removes was written
long ago and is mostly on the disk, and no claim and no result should wait for
that. So it reads the tasks of a step first, takes their stripes, and then only
looks whether each of them still has its entry in the finished index (ADR 0020).
The entry proves that the task is as it was read:

- Every commit that changes or removes a finished task deletes its entry.
- Only a task that finished in an earlier second is overdue. So one that takes
  the ID and finishes in the meantime has another entry.

When an entry is gone, the step reads its tasks again, under the stripes.

The entry says nothing about the callbacks of the task (ADR 0026). One can be
given up, or sent again, while the task and its entry stay. So the step reads
those that were given up under the stripes, and looks for them only when a task
has a webhook.

## Consequences

- An acknowledged result is final, and a task is always in the queue its status
  names. The windows that ADR 0007 and ADR 0009 describe are closed: a progress
  report against a nack, a late result, and retention against a requeue.
- New code that changes a stored task must take the stripe first. A test puts
  every change into the window of every other one and compares the outcome with
  the two serial orders
  (`TestTwoChangesOfATaskEndLikeOneAfterTheOther`); a new change belongs in it.
- New code that changes a finished task must also delete its entry in the
  finished index, in the same commit, or retention removes the changed task. What
  goes with a finished task and can change while the task stays has to be read
  under the stripes, as its callbacks are. The same test shows both, once the
  change is in its table.
- A claim takes the stripe too, although it is the hot path. Without it two
  races remain. The delayed move can reset a task under its new worker when an
  older release left two entries of it, and the nack that returned a task can
  drop the lease of a claim that found the task first, by refilling a deep
  queue. An uncontended stripe costs about 20 ns and no allocation; a claim
  takes about 30 µs.
- The full cycle gets faster, because a result is one commit instead of two. In
  `TestProfile_FullCycle` (one node, 128 workers, create, claim and complete),
  run six times side by side with the build before, it handled 6 to 23% more
  tasks per second with 5 to 10% less CPU per task, and in batches of 32 it
  handled 11 to 25% more with 9 to 15% less. One stripe in a thousand was held
  by somebody else.
- The in-flight mark of ADR 0009 stays, and keeps claims away from a task that
  an administrator requeues or deletes. A claim hint that is published or met
  while its task is in flight is kept with the mark. When the mark ends the hint
  is sent and a waiting claim is woken. It used to be dropped, and when the
  administrator then left the task alone, no claim found it until a restart or a
  change of leader.
- Tasks on the same stripe wait for each other's commit. A batch holds one
  stripe per task, so two batches of 64 tasks meet on one about one time in
  sixteen. The stripes of a store take 512 KiB.
- A lease can end up to a second late, in favor of its worker.
- During a rolling upgrade the rule holds while an upgraded node leads.

## Answers without a commit

Added for #884.

The leader gate lets a node pass that takes itself for the leader. A node
whose process got no CPU for longer than its lease (a container that is
throttled, a frozen virtual machine, `SIGSTOP`) does so for a moment after it
goes on, while the others have elected another leader that has changed the
store since. A commit of such a node fails, so the order of the gate, the read
and the commit protects every write. It does not protect an answer that needs
no commit: the task that a create joined by its `deduplicationKey`, the replay
of an `idempotencyKey` or a `taskId`, `task_not_found` for a task the new leader
has accepted, a second cancel, the pause of a queue that is paused, a topic or a
schedule that did not change, a bulk action that found nothing.

1. **An answer below 500 to a write leaves a leader only after its leadership
   was confirmed, after the request came in.** The two exceptions are a `429`,
   which tells the caller to come back whatever this node knows, and the answer
   of a claim: a task it returns was leased with a commit, and when it finds
   none in a store that is behind, the worker asks again. Reads stay local and a
   moment behind, as documented.
2. **A write that a majority took is a confirmation.** Every replicated commit of
   a store takes a number before it is handed to Raft, and a request remembers
   the last number given out when it came in, with the term. Its leadership is
   confirmed once a commit with a higher number has succeeded in that term:
   that commit began after the request came in. So a request that commits waits
   for nothing, and under load the others ride on the commits around them. What
   a majority agreed to in a term stays true when the term is over, and Raft
   says in which term it wrote. A request whose write was taken keeps its
   confirmation when the node hands the leadership over right after, and is not
   given to the new leader to be done again.
3. **Otherwise the node asks a majority**, once for all the requests that wait
   (`ConfirmLeadership` in `internal/raft`). A request that came in while a round
   was asking waits for the next one, because the answers of that round may be
   older than the request. The only voter of a group asks nobody, and neither
   does a node without Raft. A round ends with the leadership: when the node
   hands it over or hears of another leader, the answers that wait are refused
   at once. Only a node whose clock stands still and that reaches nobody waits
   for the bound of a round, two seconds.
4. **A round counts a voter only for a request that was sent after the round
   began.** `VerifyLeader` of hashicorp/raft sends a heartbeat to every member
   at once and ends the leadership when one refuses it, and the node uses it
   for that. Its count alone does not hold. It takes the next answer of each
   member, also the answer to a heartbeat that left before, and a node that
   wakes up finds exactly such answers waiting. It also takes the answer of a
   member without a vote, which has no say in who leads. So the transport
   numbers the requests of the node and keeps the last one each member
   accepted, and the round counts the voters among them. No clock is read: a
   clock that stood still with the process would not show the pause.
5. **A request that has written what it answers with needs nobody.** The store
   tells the request after the commit of a new task, a nack, a deferral, a
   heartbeat, a progress report, the requeue or the deletion of one task. A
   result is stored exactly when its task is finished, so of the results only a
   refusal waits. Such an answer says what is in the log of a majority, and it
   stands whatever becomes of the leadership afterwards.
6. **There is one place where it happens**: where the answer leaves. Over HTTP
   that is the gate every write route has for the forwarding
   (`internal/leaderforward`), which checks with the first byte of the answer
   and keeps nothing in memory. On the streams it is the ack. The leader gate of
   a store only notes, in the request, that the request was decided from its
   group; a request that named no group may still have read one, so every group
   the node leads is confirmed for it. A batch gives each item a part of the
   request to itself, so that an item which was written keeps its answer
   whatever happens to the one beside it.
7. **A node that is not confirmed is a node that does not lead.** The request is
   forwarded to the leader, or answered `503 leader_unavailable`, which is safe
   to repeat: nothing was written. It is never `outcome_unknown`.
8. **A commit proves the lead of its own shard and of no other** (added for
   #791). A publish reads the subscriptions in the first shard and writes tasks to
   others, and a held answer cannot take back what is stored by then. So it
   confirms the shards that it has read before its first write (`shardReads` in the
   store, ADR 0025 answer 20). The deletion of a subscription does the same.

A route that writes has a gate that holds its answer or is named with its reason
in `answersUnconfirmed` (`internal/bootstrap/server`), and a message of a stream
has a case in `formerStreamCases`. A test fails for one that has neither. The
routes that change the members of a group are not held: they fence with a write
of their own (ADR 0023), and a node that has just handed the leadership over has
to say so itself.

What it costs is in `TestRaftBench_AnswersWithoutACommit`: three nodes on the
loopback interface of one machine that was busy with other work, six runs
before and six after, in turns. The table has the median of the runs, and the
lowest and the highest in brackets.

| Request | At once | Before | After |
|---|---|---|---|
| A create that commits | 1 | p50 0.30 ms (0.25 to 0.87) | p50 0.31 ms (0.24 to 0.97), no round |
| | 64 | p50 1.67 ms (1.48 to 2.75), 13 100/s | p50 2.17 ms (1.37 to 2.53), 10 500/s, no round |
| A create that joins a waiting task | 1 | p50 0.12 ms (0.06 to 0.45) | p50 0.22 ms (0.12 to 1.07), a round for each |
| | 64 | p50 1.17 ms (0.94 to 1.31), 32 800/s | p50 1.69 ms (1.23 to 2.09), 19 900/s, 338 rounds for 6 400 answers |
| The replay of an `idempotencyKey` | 1 | p50 0.11 ms (0.08 to 0.20) | p50 0.26 ms (0.17 to 0.43), a round for each |
| | 64 | p50 1.06 ms (0.91 to 1.63), 31 400/s | p50 1.85 ms (1.24 to 2.69), 20 300/s, 341 rounds for 6 400 answers |

A request that commits asks nobody, in no run, and its figures lie within what
the runs differ by: of the six pairs of runs with 64 at once, it was faster
after in three and faster before in three. An answer without a commit takes one
round trip to the followers longer. On one machine that is about 0.1 ms, and
between machines what a heartbeat takes. With 64 requests at once about 18
answers share a round, and a third fewer of them are answered in a second.

`codeq_leadership_rounds_total{result}` counts the rounds and
`codeq_leadership_waits_total` the answers that waited for one.

Not chosen: a Raft barrier as the round, which needs no numbering and writes an
entry to the log of every node for each round; and a lease, by which a leader
answers alone for some time after a majority last agreed, which rests on the
clock of the node that stood still.

## Alternatives considered

- **Refuse a result once its lease has ended**: it throws away work that is
  done, and the check would still have to be one with the commit.
- **Compare and swap on the stored body**: concurrent batches are merged and
  replicated as one, so the comparison would have to run in the state machine of
  every voter, and one conflict would refuse the batches next to it.
- **A map with one lock per held task**: tasks would never wait for a stranger,
  but every claim would pay for two map operations under a shared lock.
- **Leave the claim outside**: the delayed move, the lease repair and the end of
  every delivery would each need a rule of its own for a claim that comes in
  between.

## References

- Issue #818 (both cases, with the requests that led to them).
- Issue #884 (the answers of a leader that stood still).
- Issue #946 (retention reads before it has the stripes).
- ADR 0007 and ADR 0009 (the windows this closes).
- ADR 0015 (refilling a hint queue from the store).
