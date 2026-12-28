- From v1.0.0 the body of a result callback no longer has the fields `taskId`,
  `eventType`, `status` and `completedAt`. From v0.9.0 on it is an event, which has
  the same in `task.id`, `task.command`, `task.status` and `occurredAt`. v0.9.0 sends
  both, so change your receivers once the cluster runs v0.9.0. `result`, `error` and
  `artifacts` stay where they are
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
