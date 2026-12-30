- The server no longer knows the settings that earlier releases removed. A key such as
  `cluster`, `sharding`, `redisAddr`, `allowProducerAsWorker`, `localArtifactsDir` or
  `subscriptionMinIntervalSeconds` in the configuration file is an unknown key like any
  other: the server does not start, and `codeq-server --validate` names the key and its
  line. `allowProducerAsWorker: false` was a warning before and stops the start now. The
  variables of these settings, such as `CLUSTER_ENABLED` and `ALLOW_PRODUCER_AS_WORKER`, are
  not read any more, so the server starts with them and ignores them. Run
  `codeq-server --validate` with your configuration and delete what it names
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- `codeq-server --validate` and the log of a start have no line about a deprecated setting
  any more, and the event `codeq_deprecated_setting` is gone. In Go,
  `config.Config.Deprecations`, `config.Deprecation` and `config.RemovedKeyError` are gone:
  a program that names one of them does not compile. `errors.As` finds a
  `config.UnknownKeyError` where it found a `config.RemovedKeyError`
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
