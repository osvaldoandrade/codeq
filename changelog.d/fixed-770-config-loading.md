- `persistenceConfig`, `producerAuthConfig` and `workerAuthConfig` can be
  written in the configuration file, as a mapping or as a string that holds
  JSON. A file with one of them did not load, which left only their
  environment variables. The variables work as before and win over the file.
  The examples under `deploy/config` load, and the worker of each sees the
  tasks of its producer
  ([#770](https://github.com/osvaldoandrade/codeq/issues/770)).
- `logLevel` and `logFormat` take effect; the log was always JSON at `info`.
  They can also be set with `LOG_LEVEL` and `LOG_FORMAT`, which the compose
  files and `codeq install` already did. If your deployment sets one of them,
  its log changes with this release: `warn`, for example, drops the `info`
  lines ([#770](https://github.com/osvaldoandrade/codeq/issues/770)).
- `DEFAULT_LEASE_SECONDS` and `REQUEUE_INSPECT_LIMIT`, which the compose files
  and `codeq install` set, are read
  ([#770](https://github.com/osvaldoandrade/codeq/issues/770)).
- The Helm chart configures the server. The chart mounted its ConfigMap and
  did not tell the server where, so every value under `config` was without
  effect. It sets `CODEQ_CONFIG_PATH` now, and a change of these values
  restarts the pods. Read your values before you upgrade, because all of them
  take effect, `persistence.pebble.path` included, and use a server image of
  this release or later. `config.allowProducerAsWorker` is `false` by default,
  which is how the server has been running
  ([#770](https://github.com/osvaldoandrade/codeq/issues/770)).
- In `prod`, `workerJwksUrl`, `workerIssuer` and `identityJwksUrl` are required
  only of a role whose auth provider is `jwks` and has no configuration block
  of its own. `workerAuthProvider: jwks` and `producerAuthProvider: jwks` use
  these settings; without a block they used to fail with `unexpected end of
  JSON input` ([#770](https://github.com/osvaldoandrade/codeq/issues/770)).
- The production compose file, the Helm chart and the bundles of `codeq
  install` set the audience of the producer tokens, `codeq-producer`. Without
  one the server stopped with `audience is required`. Set
  `IDENTITY_AUDIENCE`, `config.identityAudience` or `--identity-audience` if
  your issuer uses another
  ([#770](https://github.com/osvaldoandrade/codeq/issues/770)).
- The development stacks, `codeq install` in the size `dev` and
  `deploy/docker-compose/local-dev`, give the producer and the worker token
  the same tenant, `dev-tenant`. Each token had a tenant of its own, so the
  worker never got a task and the quick start of the README ended in a `204`.
  In a stack you generated before, add `"raw":{"tenantId":"dev-tenant"}` to
  both tokens or generate it again
  ([#770](https://github.com/osvaldoandrade/codeq/issues/770)).
