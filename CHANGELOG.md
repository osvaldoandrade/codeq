# Changelog

What changed in each release of codeQ, newest first, in the layout of
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/). A release that comes
before an incompatible change announces it under "Announced for the next
release"; [UPGRADING.md](UPGRADING.md) says what to do about it.

The sections are built at release time from the fragments that pull requests
add to [`changelog.d/`](changelog.d/README.md). A pull request adds a fragment
and leaves this file alone.

## [0.5.17] - 2026-12-25

### Security

- A stored task could keep the server from starting. While a ready task of a
  command named `pending`, or a delayed task of a command named `delayed`, was
  in the store, the server stopped with a panic at its next start, and a Raft
  node when it became the leader. Both are valid names, and any producer can
  create such a task. Releases up to v0.5.16 are affected, so upgrade. A server
  that was stopped by this starts again with this release, and its tasks are
  intact
  ([#828](https://github.com/osvaldoandrade/codeq/issues/828)).

### Fixed

- Ready tasks of a tenant named `pending`, `delayed` or `inprog` are found
  again after a restart. Before, they stayed in the store and no worker could
  claim them until they were written the next time. The stored format does not
  change
  ([#828](https://github.com/osvaldoandrade/codeq/issues/828)).

## [0.5.16] - 2026-12-25

### Security

- `GET /v1/codeq/admin/queues` lists the queues of the caller's tenant
  ([#760](https://github.com/osvaldoandrade/codeq/issues/760)).
- `POST /v1/codeq/admin/tasks/cleanup` removes finished tasks of the caller's
  tenant whose retention has ended, and answers `400` when `before` is later
  than the server's clock. A script that sends a future `before` has to
  leave the field out, which means now, or send an earlier time. The
  background cleanup is unchanged
  ([#760](https://github.com/osvaldoandrade/codeq/issues/760)).
- Heartbeat, progress, abandon, nack and result submission, on HTTP and on
  the worker stream, require that the task belongs to the tenant of the
  token. The worker ID a stream client sends in `Hello` is a label inside
  that tenant. A task of another tenant answers as an unknown task does
  ([#760](https://github.com/osvaldoandrade/codeq/issues/760)).
- A worker subscription belongs to the tenant of the token that created it:
  only tasks of that tenant notify it and only that tenant renews it.
  Creating one for an event type the token may not claim answers `403`.
  Subscriptions stored before the upgrade carry no tenant: they are no longer
  notified, and a heartbeat for one answers `404`. Workers have to subscribe
  again after the upgrade. A client that already subscribes again when a
  heartbeat answers `404` needs no change
  ([#760](https://github.com/osvaldoandrade/codeq/issues/760)).
- Idempotency keys are scoped by tenant. Two tenants can use the same
  `idempotencyKey`: the second one gets a task of its own instead of
  `409 idempotency_conflict`. Keys written before the upgrade keep working
  for the tenant that wrote them. v0.5.15 does not find keys written by
  v0.5.16, so after a rollback a create that is retried may run twice
  ([#760](https://github.com/osvaldoandrade/codeq/issues/760)).
- The `X-Role` request header is honored only when the new setting
  `devAllowRoleHeader` (`DEV_ALLOW_ROLE_HEADER`) is `true`. It is off by
  default, whatever `env` is, and the server logs a warning at startup while
  it is on. A setup that sends `X-Role: ADMIN`, as `codeq --admin` does, has
  to turn the setting on or use a token that carries the `ADMIN` role or the
  `codeq:admin` scope
  ([#760](https://github.com/osvaldoandrade/codeq/issues/760)).
- New outbound policy for the URLs clients ask the server to call, which are
  the `webhook` of a task or a schedule and the `callbackUrl` of a
  subscription: `webhooks.allowedSchemes`, `webhooks.allowedHosts` and
  `webhooks.denyPrivateNetworks`. A destination the policy refuses answers
  `400` when it is registered and is not called. The defaults accept what
  earlier releases accepted; `deploy/config/README.md` describes the settings
  ([#760](https://github.com/osvaldoandrade/codeq/issues/760)).
- Tenant isolation is now checked as a whole. A conformance suite calls every
  HTTP route and sends every stream message with tokens of a second tenant,
  and requires the answer an object that does not exist would get. A route or
  a stream message added without its case fails the tests
  ([ADR 0018](docs/adr/0018-tenant-isolation-and-scopes.md),
  [#760](https://github.com/osvaldoandrade/codeq/issues/760)).

### Breaking changes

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

### Added

- `CHANGELOG.md` and `UPGRADING.md`. Each release lists what changed, what
  breaks and what the next release will change: before 1.0 an incompatible
  change is announced one release ahead
  ([#759](https://github.com/osvaldoandrade/codeq/issues/759)).
- The server logs a warning at startup for each group of configuration keys
  that the next release removes: `cluster.*`, `sharding.*`, `redisAddr` and
  `redisPassword`. It still starts with them.
- The GitHub release of a version shows its section of `CHANGELOG.md`. A
  release candidate (`vX.Y.Z-rc.N`) is published as a prerelease and does
  not become `latest`, neither as the tag of the server image nor as the
  version `npm install` resolves.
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
- The server answers three probes without a token: `GET /livez` (`200`
  whenever the process serves HTTP), `GET /readyz` (`200` when the node can
  serve its role, `503` otherwise) and `GET /healthz` (the same answer as
  `/readyz`). A node is ready when every local Pebble shard answers a read
  and, in Raft mode, every local shard group knows a leader, so followers are
  ready too. The body names each check and its result. `GET /readyz/raft` is
  unchanged
  ([#769](https://github.com/osvaldoandrade/codeq/issues/769)).
- `GET /version` returns `{"version","commit","builtAt","goVersion"}` of the
  running server, and the metric
  `codeq_build_info{version,commit,go_version}` reports the same build.
  `codeq version` and `codeq --version` print the build of the CLI
  ([#769](https://github.com/osvaldoandrade/codeq/issues/769)).
- The Helm chart probes `/livez` for liveness and `/readyz` for readiness;
  before, it probed `/healthz`, which the server did not serve. If you write
  your own probes, use `/livez` for liveness: `/readyz` and `/healthz` answer
  `503` while a Raft node has no leader, and a restart does not give it one
  ([#769](https://github.com/osvaldoandrade/codeq/issues/769)).
- A program that embeds the server through the deprecated `pkg/app` and
  registers `/livez`, `/readyz`, `/healthz` or `/version` on its engine must
  remove its own route: the server now registers these paths, and
  registering a path twice panics at startup
  ([#769](https://github.com/osvaldoandrade/codeq/issues/769)).
- `raft.peerDialAddrs` (`RAFT_PEER_DIAL_ADDRS`) makes a Raft voter dial its
  peers at other addresses than those in `raft.peers`. It is meant for
  fault-injection proxies between voters and is off by default
  ([#802](https://github.com/osvaldoandrade/codeq/issues/802)).

### Fixed

- `POST /v1/codeq/admin/tasks/cleanup` sent to a Raft follower is forwarded to
  the leader, like every other write. Before, a follower answered `500` with
  one shard, and `200` without removing anything with several
  ([#760](https://github.com/osvaldoandrade/codeq/issues/760)).
- After a leader change, a create repeated with the same `taskId` or
  `idempotencyKey` returns the task that was already acknowledged, and a
  schedule slot that has fired does not fire again. A node that had just won
  the election decided from a store that did not hold its predecessor's last
  writes yet, and made the task a second time. Results, nacks, dead-letter
  requeues, retention cleanup and updates of topics, schedules and
  subscriptions had the same gap and could be refused or applied to an old
  copy. There is nothing to do
  ([#814](https://github.com/osvaldoandrade/codeq/issues/814)).
- A write that reaches a new leader waits until that node has applied what the
  previous leader committed. If the node cannot catch up, HTTP writes get
  `503 leader_unavailable` with `Retry-After`: nothing was read or written, so
  the client can repeat the request
  ([#814](https://github.com/osvaldoandrade/codeq/issues/814)).
- A follower no longer answers a repeated create with an `idempotencyKey` from
  its own copy. HTTP clients see no difference, because the follower forwards
  the create to the leader. On the gRPC producer stream such a create now gets
  the not-leader error every other create sent to a follower already gets
  ([#814](https://github.com/osvaldoandrade/codeq/issues/814)).

### Announced for the next release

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
