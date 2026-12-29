- The server no longer calls a worker when a queue has a task:
  `POST /v1/codeq/workers/subscriptions` and
  `POST /v1/codeq/workers/subscriptions/{id}/heartbeat`, which v0.8.0 deprecated,
  answer `404`. Before you upgrade, let your workers claim with `waitSeconds` or
  open a worker stream: both get a task as soon as there is one.
  [docs/worker-subscriptions.md](https://github.com/osvaldoandrade/codeq/blob/main/docs/worker-subscriptions.md)
  shows how to change over, and how v0.8.0 tells whether a worker still subscribes.
  The `webhook` of a task, which gets the result, stays
  ([#792](https://github.com/osvaldoandrade/codeq/issues/792)).
- The server does not start with `subscriptionMinIntervalSeconds` or
  `subscriptionCleanupIntervalSeconds`, as a key or as a variable
  (`SUBSCRIPTION_MIN_INTERVAL_SECONDS`, `SUBSCRIPTION_CLEANUP_INTERVAL_SECONDS`),
  whatever the value. Delete them before you upgrade; `codeq-server --validate`
  names the ones you have. The Helm charts before v0.8.0 always write both, so
  upgrade the chart no later than the server. The new chart refuses values that
  have one of them
  ([#792](https://github.com/osvaldoandrade/codeq/issues/792)).
- The scope `codeq:subscribe` opens nothing any more. Tokens may keep it, but the
  token of a producer that has no other worker scope can no longer open a worker
  stream, where it could do nothing: its `Hello` gets `Unauthenticated`
  ([#792](https://github.com/osvaldoandrade/codeq/issues/792)).
- What the subscriptions have stored is deleted once every node runs this release
  and the cluster is at
  [version 4](https://github.com/osvaldoandrade/codeq/blob/main/docs/upgrading.md#the-cluster-version),
  also after the restore of an older backup. The log says so once
  (`codeq_worker_subscriptions_removed`)
  ([#792](https://github.com/osvaldoandrade/codeq/issues/792)).
- `kind="queue_ready"` of the metric `codeq_webhook_deliveries_total` and
  `operation="queue_ready"` of `codeq_rate_limit_hits_total` are gone. Delete the
  panels and alerts that select them
  ([#792](https://github.com/osvaldoandrade/codeq/issues/792)).
- `SubscriptionMinIntervalSeconds` and `SubscriptionCleanupIntervalSeconds` of
  `config.Config`, `domain.Subscription` and `auth.ScopeSubscribe` are gone. A Go
  program that names one of them does not compile: delete what uses them
  ([#792](https://github.com/osvaldoandrade/codeq/issues/792)).
