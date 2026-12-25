# Upgrading

One section per release, in the order of the releases. Before an upgrade, read
every section after the version you run, up to and including the one you
install.

A section says what breaks in its release and what the next release will
change: before 1.0, an incompatible change is announced one release before it
lands. Everything else a release changes is in [CHANGELOG.md](CHANGELOG.md).

## 0.5.16

### What breaks in this release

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

### What the next release will change

- From v0.6.0 `attempts` counts deliveries. It is incremented once, when a
  task is claimed; a nack and an expired lease no longer add to it, so
  `maxAttempts: N` gives a task N deliveries. Today a task that fails on
  every run is dead-lettered after about half of that: the default of 5
  gives 3 runs, and `maxAttempts: 2` gives no retry. If you doubled
  `maxAttempts` to compensate, halve it when you upgrade, not before. A
  client that reads `attempts` as two per delivery needs the same change
  ([#740](https://github.com/osvaldoandrade/codeq/issues/740)).
- From v0.6.0, `webhooks.denyPrivateNetworks` defaults to `true`. A task or
  schedule `webhook` and a subscription `callbackUrl` whose host is, or
  resolves to, a loopback, private (RFC 1918), link-local, unique-local,
  carrier-grade NAT or unspecified address is then refused with `400` when it
  is registered, and is not called. In v0.5.16 the setting exists and
  defaults to `false`. If your callbacks go to receivers inside your network,
  do one of these before you upgrade to v0.6.0: list the receivers in
  `webhooks.allowedHosts` (`WEBHOOKS_ALLOWED_HOSTS`; exact hosts, IP addresses
  or `*.suffix`, for example `*.svc.cluster.local`), or set
  `webhooks.denyPrivateNetworks: false`
  (`WEBHOOKS_DENY_PRIVATE_NETWORKS=false`). A host named in `allowedHosts` is
  allowed whatever address it has; once the list is not empty, only listed
  hosts are accepted. A value you set now is kept across the upgrade
  ([#760](https://github.com/osvaldoandrade/codeq/issues/760)).
- From v0.6.0 every non-2xx HTTP response has the body
  `{"error": "<code>", "message": "<text>"}`. `error` stays a string. Today
  it is sometimes a code and sometimes a sentence; it becomes a stable
  `snake_case` code, one per failure and with one status each, and the text
  for people moves to `message`. Some statuses are corrected: heartbeat and
  abandon on an unknown task answer `404`, where they answer `500` today.
  A client that matches the text of `error` should match the code, and one
  that reads that `500` as "the task is gone" should accept `404`. The codes
  are listed in
  [ADR 0017](https://github.com/osvaldoandrade/codeq/blob/main/docs/adr/0017-v1-contract.md)
  ([#766](https://github.com/osvaldoandrade/codeq/issues/766)).
- From v0.6.0 the server enforces limits it does not have today and refuses
  a request over one. The body of a create or of a result is limited to
  1 MiB, `delaySeconds` and `runAt` to 30 days ahead, and `leaseSeconds` of
  a claim or of a heartbeat to 12 hours. The batch limits of the HTTP API
  (100 creates, 100 results, 10 claims) also apply on the gRPC streams.
  Each limit is a configuration key with that default. Check your largest
  payloads, longest delays and longest leases now, and raise the limit when
  you upgrade if you need more
  ([#767](https://github.com/osvaldoandrade/codeq/issues/767)).
- From v0.6.0 a command name follows the rule task IDs already follow: 1 to
  200 characters of `[A-Za-z0-9._:@+-]`, starting with a letter or a digit.
  Creating a task, a schedule or a topic under any other name is refused.
  Tasks already stored under such a name stay readable and claimable, so
  move producers to a conforming name before you upgrade and let workers
  drain the old one
  ([#767](https://github.com/osvaldoandrade/codeq/issues/767)).
- This release warns about the requests that these limits and this rule will
  refuse. It counts each one in the metric
  `codeq_upcoming_refusal_total{kind}` and logs its route, tenant and value
  with the message `v0.6.0 will refuse this request`. Check the counter of
  every node before you upgrade
  ([#767](https://github.com/osvaldoandrade/codeq/issues/767)).
- From v0.6.0 the server refuses a configuration it does not fully understand,
  where it silently keeps a default today: a key it does not know, an
  environment variable that is not the number or boolean its setting takes, an
  entry of `RAFT_PEERS` that is not `id=address`, a `CODEQ_CONFIG_PATH` that
  names a missing file, or an `env` other than `dev` and `prod`. Look for
  typos in your configuration now. v0.6.0 adds `codeq-server --validate`,
  which checks a configuration without starting: run it with your file and
  environment before you upgrade
  ([#770](https://github.com/osvaldoandrade/codeq/issues/770)).
- From v0.6.0 `logLevel` and `logFormat` take effect, also as `LOG_LEVEL` and
  `LOG_FORMAT`. Today they are read and ignored, so a value that never
  mattered starts to
  ([#770](https://github.com/osvaldoandrade/codeq/issues/770)).
- v0.6.0 removes the static-ring cluster mode, which `cluster.*` in the
  configuration file or the `CLUSTER_*` environment variables turn on. A
  server still configured for it will refuse to start. Move to Raft
  (`raft.*`) or to a single node before you upgrade. There is no conversion
  in place: start the new deployment and drain the old one. This release
  logs a warning at startup while `cluster.*` is set
  ([#771](https://github.com/osvaldoandrade/codeq/issues/771)).
- v0.6.0 removes the configuration keys `sharding.*`, `redisAddr` and
  `redisPassword`, which nothing reads. A server whose configuration still
  has one of them will refuse to start, so delete them now; this release
  logs a warning at startup for each one that is set. Pebble shards
  (`numShards` in `persistenceConfig`) are not affected
  ([#771](https://github.com/osvaldoandrade/codeq/issues/771)).
- v0.6.0 removes `codeq migrate-shards`, which only returns an error, and
  the `--redis-addr` flag of `codeq install`, which is ignored. Take them
  out of your scripts
  ([#771](https://github.com/osvaldoandrade/codeq/issues/771)).
- v0.6.0 removes the deprecated Go packages `pkg/app` and `pkg/persistence`.
  A program that builds a server with its own auth provider through
  `pkg/app` moves to the public entry point that replaces it in v0.6.0.
  Nothing replaces `pkg/persistence`: the server does not use it
  ([#771](https://github.com/osvaldoandrade/codeq/issues/771)).

## 0.5.17

No incompatible changes.
