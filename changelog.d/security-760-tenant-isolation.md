- `GET /v1/codeq/admin/queues` lists the queues of the caller's tenant
  ([#760](https://github.com/osvaldoandrade/codeq/issues/760)).
- `POST /v1/codeq/admin/tasks/cleanup` removes finished tasks of the caller's
  tenant whose retention has ended, and answers `400` when `before` is later
  than the server's clock. A script that sends a future `before` has to
  leave the field out, which means now, or send an earlier time. The
  background cleanup is unchanged
  ([#760](https://github.com/osvaldoandrade/codeq/issues/760)).
- Heartbeat, progress, abandon, nack and result submission, on HTTP and on
  the worker stream, require that the task belongs to the tenant of the
  token. The worker ID a stream client sends in `Hello` is a label inside
  that tenant. A task of another tenant answers as an unknown task does
  ([#760](https://github.com/osvaldoandrade/codeq/issues/760)).
- A worker subscription belongs to the tenant of the token that created it:
  only tasks of that tenant notify it and only that tenant renews it.
  Creating one for an event type the token may not claim answers `403`.
  Subscriptions stored before the upgrade carry no tenant: they are no longer
  notified, and a heartbeat for one answers `404`. Workers have to subscribe
  again after the upgrade. A client that already subscribes again when a
  heartbeat answers `404` needs no change
  ([#760](https://github.com/osvaldoandrade/codeq/issues/760)).
- Idempotency keys are scoped by tenant. Two tenants can use the same
  `idempotencyKey`: the second one gets a task of its own instead of
  `409 idempotency_conflict`. Keys written before the upgrade keep working
  for the tenant that wrote them. v0.5.15 does not find keys written by
  v0.5.16, so after a rollback a create that is retried may run twice
  ([#760](https://github.com/osvaldoandrade/codeq/issues/760)).
- The `X-Role` request header is honored only when the new setting
  `devAllowRoleHeader` (`DEV_ALLOW_ROLE_HEADER`) is `true`. It is off by
  default, whatever `env` is, and the server logs a warning at startup while
  it is on. A setup that sends `X-Role: ADMIN`, as `codeq --admin` does, has
  to turn the setting on or use a token that carries the `ADMIN` role or the
  `codeq:admin` scope
  ([#760](https://github.com/osvaldoandrade/codeq/issues/760)).
- New outbound policy for the URLs clients ask the server to call, which are
  the `webhook` of a task or a schedule and the `callbackUrl` of a
  subscription: `webhooks.allowedSchemes`, `webhooks.allowedHosts` and
  `webhooks.denyPrivateNetworks`. A destination the policy refuses answers
  `400` when it is registered and is not called. The defaults accept what
  earlier releases accepted; `deploy/config/README.md` describes the settings
  ([#760](https://github.com/osvaldoandrade/codeq/issues/760)).
- Tenant isolation is now checked as a whole. A conformance suite calls every
  HTTP route and sends every stream message with tokens of a second tenant,
  and requires the answer an object that does not exist would get. A route or
  a stream message added without its case fails the tests
  ([ADR 0018](docs/adr/0018-tenant-isolation-and-scopes.md),
  [#760](https://github.com/osvaldoandrade/codeq/issues/760)).
