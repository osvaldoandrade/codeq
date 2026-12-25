# ADR 0028: One change of a task at a time

- **Status**: Accepted
- **Date**: 2026-12-25
- **Deciders**: @osvaldoandrade (maintainer)
- **Tracks**: issue #818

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
   tasks share by the hash of their ID (`taskStripes` in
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

## Consequences

- An acknowledged result is final, and a task is always in the queue its status
  names. The windows that ADR 0007 and ADR 0009 describe are closed: a progress
  report against a nack, a late result, and retention against a requeue.
- New code that changes a stored task must take the stripe first. A test puts
  every change into the window of every other one and compares the outcome with
  the two serial orders
  (`TestTwoChangesOfATaskEndLikeOneAfterTheOther`); a new change belongs in it.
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
- ADR 0007 and ADR 0009 (the windows this closes).
- ADR 0015 (refilling a hint queue from the store).
