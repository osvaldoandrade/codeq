- `GET /v1/codeq/tasks/{id}/result` says how a task ended that a `nack` or an
  expired lease dead-lettered: `FAILED`, the `error` and the time, as the
  `webhook` of the task gets them. It answered `404` for such a task, and with
  `waitSeconds` only after the whole wait
  ([#886](https://github.com/osvaldoandrade/codeq/issues/886)).
