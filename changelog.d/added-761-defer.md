- `POST /v1/codeq/tasks/{id}/defer` gives back a task the worker did not run,
  with `{"delaySeconds": n, "reason": "..."}`, and the delivery does not count
  against `maxAttempts`. It answers
  `{"status":"deferred","delaySeconds":n,"deferrals":k}`. Only the lease holder
  may call it, the scope `codeq:nack` is enough, and the delay and the errors
  are those of `nack`. A server older than v0.6.0 answers `404` without the
  code `task_not_found`, which lets a client fall back to `nack`. The worker
  stream has `Defer` and `DeferAck`, and the Go worker client a `Defer` result
  ([#761](https://github.com/osvaldoandrade/codeq/issues/761)).
- `abandon` does not count as a delivery either: it is a `defer` without a
  delay ([#761](https://github.com/osvaldoandrade/codeq/issues/761)).
- A task has the new fields `deferrals`, how often it was given back without
  counting, and `maxDeferrals`, how often it may be. Set `maxDeferrals` on a
  create, on the producer stream or in the Go producer client; without it the
  task follows the new server setting `maxDeferralsDefault`
  (`MAX_DEFERRALS_DEFAULT`), 1000 by default. Past the bound `defer` and
  `abandon` count like a nack, and a task dead-lettered this way has the error
  `MAX_DEFERRALS`. This also ends the loop of a task that was claimed and
  abandoned forever
  ([#761](https://github.com/osvaldoandrade/codeq/issues/761)).
- During a rolling upgrade of a Raft cluster, use `defer` and `maxDeferrals`
  once every node runs v0.6.0. While an older node leads, `defer` answers
  `404`, and a task that node writes loses both fields: its count starts again
  and its bound is the server's
  ([#761](https://github.com/osvaldoandrade/codeq/issues/761)).
- The metric `codeq_task_deferred_total{command}` counts the deliveries that
  were given back without counting
  ([#761](https://github.com/osvaldoandrade/codeq/issues/761)).
