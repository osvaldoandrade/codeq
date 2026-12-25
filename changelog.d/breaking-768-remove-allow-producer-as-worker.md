- `allowProducerAsWorker` (`ALLOW_PRODUCER_AS_WORKER`) is removed. It let every
  token that may create tasks work on them too. The server refuses to start while
  the configuration has it on, and names the setting. Give the tokens of your
  workers the worker scopes they use and `eventTypes`, as
  `docs/security/scopes.md` describes, and delete the line; `false` is ignored
  with a warning. v0.6.0 works with such tokens too, so turn the setting off
  there first and see that your workers still get their tasks
  ([#768](https://github.com/osvaldoandrade/codeq/issues/768)).
- The Helm chart and the bundles of `codeq install` no longer write
  `allowProducerAsWorker`. The chart does not render while
  `config.allowProducerAsWorker` is `true` in your values, and ignores `false`.
  `true` was its default in v0.5.x, and `helm upgrade --reuse-values` keeps the
  defaults of the old chart: add `--set config.allowProducerAsWorker=false` there
  ([#768](https://github.com/osvaldoandrade/codeq/issues/768)).
- For programs that import `pkg/config`: `Config` has no field
  `AllowProducerAsWorker`, and the `Message` of a `Deprecation` is a whole
  sentence that names the setting
  ([#768](https://github.com/osvaldoandrade/codeq/issues/768)).
