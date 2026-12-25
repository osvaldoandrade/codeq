- Every failed task is dead-lettered. A result submitted with
  `status: FAILED`, alone, in a batch or on the worker stream, now puts the
  task in the dead-letter queue, as exhausted attempts and an expired last
  lease already did: `state=dlq` lists it, the `dlq` count includes it, and
  the single and the bulk requeue return it to ready without attempts, error
  or result. Expect the count, and an alert on it, to show business failures
  as well. A task that failed by its result before the upgrade has no
  dead-letter entry and gets none: it stays readable by its ID until its
  retention ends, and a requeue answers `409 task_not_in_dlq`. The same holds
  for one that an older node completes while it leads during a rolling upgrade
  ([#762](https://github.com/osvaldoandrade/codeq/issues/762)).
- `nack` accepts `"retryable": false`, which dead-letters the task at once with
  the reason given, whatever its attempts. Without the field nothing changes.
  The worker stream has `Nack.retryable`, which is `true` when absent. An older
  node ignores the field, so use it once every node runs v0.6.0
  ([#762](https://github.com/osvaldoandrade/codeq/issues/762)).
- The retention sweep and `POST /admin/tasks/cleanup` remove the dead-letter
  entry of a task together with the task. They left it behind, so the `dlq`
  count kept tasks that no longer existed until a bulk requeue dropped them
  ([#762](https://github.com/osvaldoandrade/codeq/issues/762)).
- The webhook of a task is called whenever its last lease runs out. It was
  called when the background sweep found the expired lease, and not when a claim
  on the same queue found it first, so a queue with waiting workers often failed
  a task without telling its producer
  ([#762](https://github.com/osvaldoandrade/codeq/issues/762)).
- `codeq_task_completed_total` has the new label `reason`. It is empty for a
  completed task and says why a failed one was dead-lettered: `MAX_ATTEMPTS`,
  `LEASE_EXPIRED`, `MAX_DEFERRALS`, `NOT_RETRYABLE` or `FAILED_RESULT`. A query
  that needs one series per command and status has to sum over it
  ([#762](https://github.com/osvaldoandrade/codeq/issues/762)).
