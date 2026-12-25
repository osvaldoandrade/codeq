- `POST /v1/codeq/workers/subscriptions` and
  `POST /v1/codeq/workers/subscriptions/{id}/heartbeat`, with which a worker asks
  the server to call it when a queue has a task, are deprecated, and so is their
  scope `codeq:subscribe`. In this release they work as before. Each of their
  answers, a refusal included, has a `Deprecation` and a `Link` header, and the
  first use after a start logs one warning (`codeq_deprecated_route`). Let your
  workers claim with `waitSeconds` or open a worker stream: both get a task as
  soon as there is one. How to change over is in
  [docs/worker-subscriptions.md](https://github.com/osvaldoandrade/codeq/blob/main/docs/worker-subscriptions.md)
  ([#792](https://github.com/osvaldoandrade/codeq/issues/792)).
- `subscriptionMinIntervalSeconds` and `subscriptionCleanupIntervalSeconds`
  (`SUBSCRIPTION_MIN_INTERVAL_SECONDS`, `SUBSCRIPTION_CLEANUP_INTERVAL_SECONDS`)
  are deprecated. The server logs a warning (`codeq_deprecated_setting`) for each
  one that is set, whatever its value, and `codeq-server --validate` names it.
  Delete them: the first has no effect, and without the second the server removes
  expired subscriptions every 60 seconds
  ([#792](https://github.com/osvaldoandrade/codeq/issues/792)).
- The Helm chart has no value for either of these settings any more and writes one
  only if you set it. The charts before v0.8.0 always write both, so the server
  warns at each start until you upgrade the chart too. If your values began as a
  copy of theirs, delete both there
  ([#792](https://github.com/osvaldoandrade/codeq/issues/792)).
