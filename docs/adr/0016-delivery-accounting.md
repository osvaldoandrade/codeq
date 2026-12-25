# ADR 0016: Delivery accounting: attempts count deliveries, defer, dead-lettered failures

- **Status**: Accepted
- **Date**: 2026-12-25
- **Deciders**: @osvaldoandrade (maintainer)
- **Tracks**: [roadmap to 1.0](../roadmap-1.0.md) items D1–D4 and D6; issue #740

Code references are to `main` at `095589c`.

## Context

`attempts` is incremented when a task is claimed
(`internal/storage/adapter/pebble/task_claim.go:217` and `:509`), again when
it is nacked (`task_lease.go:200`) and again when its lease expires
(`reaper.go:467`). A task that fails on every run therefore reaches
`maxAttempts` after about half as many runs as configured: the server
default of 5 gives 3 runs, and `maxAttempts: 2` gives no retry at all (#740).

`abandon` adds nothing but keeps the increment of the claim, and neither
call checks the maximum, so a task that is claimed and abandoned in a loop
never reaches the dead-letter queue (`task_lease.go:115-168`).

A worker that could not start a task has no way to say so. A consumer that
bounds its own concurrency claims a task, finds no room and can only `nack`
it, which costs two attempts per round trip. Sous, the main consumer of
codeQ, raised the attempts of its platform tasks to compensate and, where
it cannot afford the attempts, keeps the lease and waits. It proposed a
`defer` operation that gives a task back without counting.

Failures end in two different places. Exhausted attempts and expired leases
write a dead-letter entry. A result submitted with `status: FAILED` ends the
task without one, so it cannot be listed with `state=dlq` nor requeued: the
admin requeue requires both `FAILED` and a dead-letter entry
(`internal/storage/adapter/pebble/dlq_operations.go:135-137`, ADR
0009).

Retry timing has two gaps. Only lease expiry uses the configured backoff
(`reaper.go:442`, `task_delayed.go:250`); a nack carries whatever delay the
worker chose. And the jitter is not random: both callers pass a nil source
and `backoff.Compute` then seeds a new one with 1 on every call
(`internal/backoff/backoff.go:20-23`), so equal inputs give equal delays.

Last, a claim leases the task before the answer is written. When the HTTP
caller has gone, the task stays leased and invisible until the lease runs
out, and that expiry counts against it. Sous shortened its long-poll from
20 s to 2 s to make the window smaller.

## Decision

**`attempts` is the number of deliveries.** It is incremented once, when a
claim commits. `maxAttempts: N` means at most N deliveries. `nack` and lease
expiry do not increment; they dead-letter the task when
`attempts >= maxAttempts` and requeue it otherwise.

**A delivery the worker did not use does not count.** Three operations
return a task with the increment of the current claim undone and a new
counter, `deferrals`, incremented:

- `defer` (new), by the lease holder, with a delay.
- `abandon`, which becomes "defer now".
- A release by the server of a claim it could not deliver: the HTTP request
  context ended before the response was written, or the send on the worker
  stream failed.

`POST /v1/codeq/tasks/{id}/defer` takes `{"delaySeconds": n, "reason":
"..."}` and answers `200 {"status":"deferred","delaySeconds":n,"deferrals":
k}`. Errors and ownership are those of `nack`. The existing scope
`codeq:nack` is enough, so no key is reissued. The delay follows the nack
rule: 0 requeues at once, more goes to the delayed set, capped at
`backoffMaxSeconds`. The worker stream gains `Defer` and `DeferAck`. An
older server answers `404`, which lets a client detect the operation and
fall back to `nack`.

**Uncounted returns are bounded per task.** A task carries `maxDeferrals`,
set at create or taken from `maxDeferralsDefault` (proposed: 1000). Past
it, an uncounted return behaves as a `nack`: the delivery counts, and a
task dead-lettered this way records `MAX_DEFERRALS`. A deferred task still
expires: deferral never moves `expiresAt` (ADR 0010).

**Every failed task is dead-lettered.** Whatever makes a task `FAILED`
writes its dead-letter entry: exhausted attempts, an expired lease on the
last attempt, a `nack` marked `"retryable": false`, or a result submitted
with `status: FAILED`. `state=dlq` then lists every failed task and the
admin requeue works on all of them. `retryable` defaults to `true`.

**The server can choose the retry delay.** `nack` accepts `"backoff":
true`: the delay is computed from the backoff policy and `attempts`, and
`delaySeconds` must be absent or 0. Without it nothing changes, so
`delaySeconds: 0` still means "claimable now" (the `workerpb` contract).
Jitter draws from one process-wide random source.

Wire changes: `Task` gains `deferrals` and `maxDeferrals` in JSON and in
`workerpb.Task`; create accepts `maxDeferrals`; `Nack` gains `retryable`
and `backoff` in both transports. The new route is forwarded to the leader
like any single-task write (`fwd.Single`).

## Consequences

- `maxAttempts` means what it says, and `attempts` on a claimed task is the
  number of the delivery in hand.
- **Incompatible.** A client that doubled `maxAttempts` to compensate gets
  twice the deliveries after the upgrade. Sous carries the constant
  `attemptsPerDelivery = 2` and a test that fails when the count changes;
  both change in the same window. The change is announced in the release
  before it lands (ADR 0017).
- Tasks in progress at the upgrade keep the attempts already counted. They
  are dead-lettered no later than before, and at most one retry cycle
  earlier than a task created after the upgrade.
- In a Raft cluster only the leader changes tasks, so during a rolling
  upgrade the count follows whichever build leads.
- A failed result now raises the dead-letter count of its queue. Alerts on
  dead-letter depth must expect business failures, not only poison tasks.
- `abandon` can no longer loop forever: it is bounded by `maxDeferrals`.
- New metric `codeq_task_deferred_total{command}`; the dead-letter reason
  becomes a label of the completion counter.

## Alternatives considered

- **Keep the count and document it**: `maxAttempts: 2` would keep meaning
  "no retry", and every client would keep its own correction factor.
- **A flag on nack (`countAttempt: false`) instead of a route**: Sous would
  accept either. A route is told apart in logs and metrics and is detected
  by a `404` on older servers; a flag is silently ignored by them.
- **Increment when the task is settled instead of when it is claimed**: it
  needs no undo, but a claimed task would show `attempts` one behind the
  delivery the worker holds.
- **Count `abandon` as a delivery**: a clean worker shutdown would use up
  the retries of the tasks it held.
- **Keep failed results outside the dead-letter queue and make them
  listable and requeueable on their own**: two places to look for failed
  work, and two requeue rules.

## Open questions, settled

Settled on 2026-12-25, when the roadmap was started. They hold unless a later
ADR changes them.

1. Should `abandon` stay uncounted, or count as a delivery like `nack`?

   *Answer*: `abandon` stays uncounted. It is a deferral with no delay.

2. Is 1000 the right `maxDeferralsDefault`, and should 0 mean "no bound"?
   Should a queue policy (ADR 0020) be able to set its own default?

   *Answer*: `maxDeferralsDefault` is 1000. A task's own `maxDeferrals`
   greater than zero overrides it; zero or absent means the default. There
   is no unbounded setting, and a queue policy does not set its own default
   in 1.0.

3. Should a failed result enter the dead-letter queue, or stay in a
   separate `failed` state that can also be listed and requeued? The first
   is simpler; the second keeps the dead-letter count for tasks that need
   an operator.

   *Answer*: A failed result enters the dead-letter queue. There is one
   place to look for failed work and one rule to requeue it.

4. Should a claim released by the server count as a deferral, or return
   the task with no trace at all?

   *Answer*: A claim released by the server counts as a deferral, so the
   task shows that it happened and the bound applies to it.

## References

- Issue #740 (the count and its reproduction).
- ADR 0009 (dead-letter requeue and its precondition).
- ADR 0010 (absolute expiry).
- The `defer` proposal written by Sous against v0.5.14.
