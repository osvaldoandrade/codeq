- From v0.9.0 the server no longer calls a worker when a queue has a task:
  `POST /v1/codeq/workers/subscriptions` and
  `POST /v1/codeq/workers/subscriptions/{id}/heartbeat` answer `404`. Before you
  upgrade to it, let your workers claim with `waitSeconds` or open a worker
  stream, as
  [docs/worker-subscriptions.md](https://github.com/osvaldoandrade/codeq/blob/main/docs/worker-subscriptions.md)
  shows. The metric `codeq_webhook_deliveries_total{kind="queue_ready"}` and the
  warning `codeq_deprecated_route` tell whether a worker still subscribes. Tokens
  may keep the scope `codeq:subscribe`, which then opens nothing. The `webhook` of
  a task, which gets the result, stays
  ([#792](https://github.com/osvaldoandrade/codeq/issues/792)).
- v0.9.0 does not start with `subscriptionMinIntervalSeconds` or
  `subscriptionCleanupIntervalSeconds`, as a key or as a variable, whatever the
  value. Delete them before you upgrade to it; `codeq-server --validate` names the
  ones you have. The Helm charts before v0.8.0 always write both, so upgrade the
  chart no later than the server
  ([#792](https://github.com/osvaldoandrade/codeq/issues/792)).
- v0.9.0 removes `SubscriptionMinIntervalSeconds` and
  `SubscriptionCleanupIntervalSeconds` of `config.Config`, `domain.Subscription`
  and `auth.ScopeSubscribe`. A Go program that names one of them does not compile
  with it: delete what uses them
  ([#792](https://github.com/osvaldoandrade/codeq/issues/792)).
