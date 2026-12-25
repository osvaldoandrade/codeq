- The server tells you which requests v0.6.0 will refuse because of its new
  limits: a create or result body over 1 MiB, a delay over 30 days, a lease
  over 12 hours, a command name outside the new rule and, on the gRPC
  streams, a batch of more than 100 creates or results or a claim of more
  than 10 tasks. It serves them as before. Each one is counted in the metric
  `codeq_upcoming_refusal_total{kind}`, where `kind` is `body`, `delay`,
  `lease`, `command` or `batch`. The warning
  `v0.6.0 will refuse this request` in the log gives the route, the tenant
  and the value, at most once a minute for each kind and tenant. Before you
  upgrade to v0.6.0, run your usual load on this release and look at the
  counter of every node: while it stays at zero, no request has gone over a
  limit. A schedule is checked when it is written and not when it fires, so
  look at the commands of the stored ones too
  (`GET /v1/codeq/admin/schedules`)
  ([#767](https://github.com/osvaldoandrade/codeq/issues/767)).
