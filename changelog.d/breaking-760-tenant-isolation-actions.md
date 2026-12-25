- This release closes gaps in tenant isolation, so four things that used to
  work now need a change. They are security fixes and were not announced one
  release ahead
  ([#760](https://github.com/osvaldoandrade/codeq/issues/760)).
  - The `X-Role` request header is ignored unless `devAllowRoleHeader: true`
    (`DEV_ALLOW_ROLE_HEADER=true`) is set. If a script or `codeq --admin`
    relies on it, give its token the `ADMIN` role or the `codeq:admin` scope.
    Turn the setting on in development only.
  - `GET /v1/codeq/admin/queues` lists only the queues of the token's tenant.
    A tool that watched every tenant with one token needs one token per
    tenant until v0.6.0 adds a scope for it.
  - `POST /v1/codeq/admin/tasks/cleanup` removes only finished tasks of the
    token's tenant and answers `400` to a `before` in the future.
  - Workers that registered a queue-ready callback
    (`POST /v1/codeq/workers/subscriptions`) have to register it again after
    the upgrade.
