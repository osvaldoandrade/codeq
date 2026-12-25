- `POST /v1/codeq/tasks/{id}/cancel`, with an optional `{"reason": "..."}`,
  withdraws a task. A task that waits ends at once with the new status
  `CANCELLED`, and its result callback is sent. A task that a worker holds stays
  with the worker, which is told to stop and decides how the task ends; if it
  gives the task back or lets the lease run out, the task ends `CANCELLED` and is
  not delivered again. Whoever may create a task may cancel it, and a token with
  the scope `codeq:tasks:cancel` may cancel every task of its tenant
  ([#775](https://github.com/osvaldoandrade/codeq/issues/775)).
- `CANCELLED` is a fifth status, and a final one. Clients have to expect it
  wherever they read the status of a task or of a result, in callbacks too: a
  client that waits only for `COMPLETED` or `FAILED` would wait forever
  ([#775](https://github.com/osvaldoandrade/codeq/issues/775)).
- A worker learns that its task was cancelled from `"cancelRequested": true` in
  the answer to a heartbeat or a progress report. On the worker stream the server
  pushes a `TaskCancel` and sets `cancel_requested` on `HeartbeatAck`. The worker
  then submits a result with the status `CANCELLED`, which the server accepts only
  after such a request and refuses with `409 cancel_not_requested` otherwise.
  `nack`, `defer` and `abandon` answer `"status": "cancelled"` for such a task
  ([#775](https://github.com/osvaldoandrade/codeq/issues/775)).
- The Go worker client ends the context of the handler when its task is
  cancelled, with `workerclient.ErrCancelRequested` as the cause, and has a
  `Cancelled` result. Each handler now has a context of its own, which also ends
  when the handler returns: work that a handler leaves behind needs another one
  ([#775](https://github.com/osvaldoandrade/codeq/issues/775)).
- In a Raft cluster a cancel is refused with `503 feature_unavailable` until every
  node runs v0.7.0 or later, because an older leader would drop the request
  ([#775](https://github.com/osvaldoandrade/codeq/issues/775)).
- The metric `codeq_task_cancelled_total{command,phase}` counts the tasks that
  ended `CANCELLED`, by where the cancel found them: `waiting` or `in_progress`.
  The label `status` of `codeq_task_completed_total` can be `CANCELLED` too
  ([#775](https://github.com/osvaldoandrade/codeq/issues/775)).
