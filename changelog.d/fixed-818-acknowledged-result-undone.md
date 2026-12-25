- A result the server acknowledged is final. When a worker submitted its result
  just as its lease ran out, the requeue of that lease could still be written
  after it: the task ran again and the second result replaced the first. In a
  rarer case the task stayed `PENDING` in no queue, and no claim ever found it.
  All changes of one task now happen one after the other on the leader
  ([ADR 0028](docs/adr/0028-one-change-of-a-task-at-a-time.md),
  [#818](https://github.com/osvaldoandrade/codeq/issues/818)).
- A task that became ready at the moment an administrator asked to requeue or
  delete it, because its worker gave it back or its delay ended, could stay out
  of reach of every claim until a restart or a change of leader. The request was
  refused or did nothing, and the task was `PENDING` in its queue
  ([#818](https://github.com/osvaldoandrade/codeq/issues/818)).
- A result and the end of its task are written together. A failure between the
  two used to leave a stored result on a task that was not finished
  ([#818](https://github.com/osvaldoandrade/codeq/issues/818)).
- The holder of a lease that has run out can still submit its result, as long as
  the task has not been requeued. After that the answer is
  `task_not_in_progress`
  ([#818](https://github.com/osvaldoandrade/codeq/issues/818)).
- A lease never ends early. `leaseUntil` has whole seconds and is now rounded
  up; it used to be cut, so a lease could end up to a second before its time
  ([#818](https://github.com/osvaldoandrade/codeq/issues/818)).
- In a batch of results that names a task twice, the first result counts and the
  second answers `task_not_in_progress`. Both used to be acknowledged, and the
  second replaced the first
  ([#818](https://github.com/osvaldoandrade/codeq/issues/818)).
- `pkg/domain` no longer has `TaskCompleteUpdate` and `TaskDeleteInfo`. Only the
  storage of the server used them
  ([#818](https://github.com/osvaldoandrade/codeq/issues/818)).
