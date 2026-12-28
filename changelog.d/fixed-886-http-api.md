- `GET /v1/codeq/tasks/{id}/result` says how a task ended that a `nack` or an
  expired lease dead-lettered: `FAILED`, the `error` and the time, as the
  `webhook` of the task gets them. It answered `404` for such a task, and with
  `waitSeconds` only after the whole wait
  ([#886](https://github.com/osvaldoandrade/codeq/issues/886)).
- A claim, a heartbeat, a `nack` and a `defer` over HTTP can leave out the body,
  since each of its fields has a default. They answered `400` to a request
  without one ([#886](https://github.com/osvaldoandrade/codeq/issues/886)).
- A paused schedule has no `nextRunAt` in the answers. It had
  `0001-01-01T00:00:00Z`
  ([#886](https://github.com/osvaldoandrade/codeq/issues/886)).
- A `nack` or a `defer` that ends a task after a request to cancel it keeps its
  `reason`: the last entry of the `attemptLog` has it as `error`. The entry had the
  reason of the cancel, as the task has
  ([#886](https://github.com/osvaldoandrade/codeq/issues/886)).
- A schedule for a topic with `absoluteExpiry` is refused with `422`, because it has
  no `expiresAt` for its tasks. The server stored it, and none of its slots fired
  ([#886](https://github.com/osvaldoandrade/codeq/issues/886)).
- A `401` has the header `WWW-Authenticate: Bearer realm="codeq"`, as RFC 6750 asks
  for, with `error="invalid_token"` if the request had a token
  ([#886](https://github.com/osvaldoandrade/codeq/issues/886)).
- An `X-Request-Id` of more than 128 bytes is replaced by an ID of the server, which
  the answer and the log have. The log could show another part of it than the answer
  ([#886](https://github.com/osvaldoandrade/codeq/issues/886)).
