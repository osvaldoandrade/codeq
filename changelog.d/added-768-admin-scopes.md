- A token can carry the one administrative scope it needs in place of
  `codeq:admin`: `codeq:schedules:manage` for the recurring schedules,
  `codeq:queues:read` for the counters and task listings of the queues, and
  `codeq:dlq:manage` to requeue, delete and clean up tasks. It may carry
  several. `codeq:admin` and the role `ADMIN` open all of these routes as
  before. `docs/security/scopes.md` lists every scope and the routes it opens
  ([#768](https://github.com/osvaldoandrade/codeq/issues/768)).
- `GET /v1/codeq/admin/queues?allTenants=true` lists the queues of every
  tenant. It needs the new scope `codeq:operator`, which no other scope and no
  role includes. Give it only to whoever runs the installation
  ([#768](https://github.com/osvaldoandrade/codeq/issues/768)).
- One token can create tasks and work on them. The worker routes and the worker
  stream accept a token of the producer validator when it carries worker scopes,
  such as `codeq:claim`, and a command grant in `eventTypes`. If your identity
  provider already puts both into the tokens of producers, those tokens can
  consume once you upgrade
  ([#768](https://github.com/osvaldoandrade/codeq/issues/768)).
- Upgrade every node of a cluster before you issue tokens that depend on any of
  this: an older node refuses them, and ignores `allTenants=true`
  ([#768](https://github.com/osvaldoandrade/codeq/issues/768)).
