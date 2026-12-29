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

## 0.6.0

### What breaks in this release

- `attempts` counts deliveries. It is incremented once, when a task is
  claimed; a nack and an expired lease no longer add to it. `maxAttempts: N`
  now gives a task N deliveries, and `attempts` on a claimed task is the
  number of the delivery in hand. Before, a task that failed on every run was
  dead-lettered after about half as many runs: the default of 5 gave 3, and
  `maxAttempts: 2` gave no retry. If you doubled `maxAttempts` to compensate,
  halve it when you upgrade, and change a client that reads `attempts` as two
  per delivery. A task in progress during the upgrade keeps the attempts it
  has. In a Raft cluster the leader counts, so during a rolling upgrade the
  count follows the build that leads
  ([#740](https://github.com/osvaldoandrade/codeq/issues/740)).
- `webhooks.denyPrivateNetworks` defaults to `true`, as v0.5.16 announced. The
  server no longer calls a task or schedule `webhook` or a subscription
  `callbackUrl` whose host is, or resolves to, a loopback, private (RFC 1918),
  link-local, unique-local, carrier-grade NAT or unspecified address, and it
  answers `400` when a client registers such an address. If your receivers are
  inside your network, list them in `webhooks.allowedHosts`
  (`WEBHOOKS_ALLOWED_HOSTS`: exact hosts, IP addresses or `*.suffix`, for
  example `*.svc.cluster.local`), or set `webhooks.denyPrivateNetworks: false`
  (`WEBHOOKS_DENY_PRIVATE_NETWORKS=false`). Once the list is not empty, only
  listed hosts are accepted. A value you have already set is kept. Webhooks and
  subscriptions registered before the upgrade stay; a call to a private address
  is refused, logged and counted in
  `codeq_webhook_deliveries_total{outcome="failure"}`
  ([#760](https://github.com/osvaldoandrade/codeq/issues/760)).
- Every HTTP response with a status of 400 or above now has the body
  `{"error": "<code>", "message": "<text>"}`, the readiness probes included.
  `error` used to be a code on some routes and a sentence on others; it is
  always a stable `snake_case` code now, and the sentence is in `message`. A
  client that matches the text of `error` has to match the code. The codes
  that existed keep their spelling and their status, except `not-owner`, which
  is `not_lease_owner`, `not-in-progress`, which is `task_not_in_progress`,
  and `request_too_large`, which is `payload_too_large`. `docs/errors.md`
  lists every code, its status and which requests are safe to send again
  ([#766](https://github.com/osvaldoandrade/codeq/issues/766)).
- Heartbeat, progress, nack, abandon and result now answer alike. An unknown
  task is `404 task_not_found`; heartbeat and abandon answered `500`. A task
  that nobody holds, because it was requeued or is finished, is
  `409 task_not_in_progress` for every worker; its former holder got
  `403 not-owner` from most routes, and a heartbeat of a finished task was
  accepted. `403 not_lease_owner` means that another worker holds the task. A
  worker that reads one of the three has lost the task and should stop
  working on it
  ([#736](https://github.com/osvaldoandrade/codeq/issues/736)).
- In Raft mode a write that fails in replication is no longer answered with a
  `4xx` or a `500`. A write that never entered the log is forwarded to the new
  leader, or answered with `503 leader_unavailable` and `Retry-After`. A write
  that did, for example because the leader lost its quorum while committing
  it, is `504 outcome_unknown` without `Retry-After`: it may have been
  applied, so send a create again only with the same `taskId` or
  `idempotencyKey`
  ([#815](https://github.com/osvaldoandrade/codeq/issues/815)).
- An administrator route answers `403 forbidden`, no longer `401`, to a valid
  token without administrator authority. `401 unauthorized` now always means
  that the token itself was not accepted
  ([#766](https://github.com/osvaldoandrade/codeq/issues/766)).
- A failure of the storage is `500 internal`. Reading a task or a result
  answered `404` to it, and a create or a claim `400`, so a client could take
  a failing disk for a task that does not exist. The reason is in the log of
  the server and no longer in the response
  ([#766](https://github.com/osvaldoandrade/codeq/issues/766)).
- The items of a batch create and of a batch of results have the code in
  `error` and the text in `message`. A batch of results completes only the
  tasks whose result was stored; it used to complete the others too
  ([#766](https://github.com/osvaldoandrade/codeq/issues/766)).
- A cleanup (`POST /v1/codeq/admin/tasks/cleanup`) and a subscription
  heartbeat with a body that is not valid JSON are refused with `400`. They
  ran with the defaults. The body is still optional
  ([#766](https://github.com/osvaldoandrade/codeq/issues/766)).
- On the gRPC streams `CreateAck`, `ResultAck`, `HeartbeatAck`, `NackAck` and
  `AbandonAck` have a new field `code` with the codes of the HTTP API, and
  `ServerError.code` holds the same codes instead of the name of a gRPC
  status. `error_message` stays and starts with the code
  ([#766](https://github.com/osvaldoandrade/codeq/issues/766)).
- The Go clients return the code: the error of a refused create is a
  `domain.Error`, which `errors.Is(err, domain.ErrTaskIDConflict)` and
  `domain.CodeOf(err)` read. `workerclient.Client.Run` returns when the server
  refuses its claims for what they ask, such as a command the token does not
  cover; it used to wait forever. In `pkg/domain`, `StorageCapacityCode` is
  removed (use `ErrStorageCapacity`) and `BatchSubmitResponse.Error` is
  replaced by `Err`, an `error`
  ([#766](https://github.com/osvaldoandrade/codeq/issues/766)).
- The server refuses a request over one of its limits, and never cuts it down
  to the limit. The defaults are a body of 1 MiB for a create, a batch create,
  a result and a batch of results (`413 payload_too_large`), 30 days for
  `delaySeconds` and `runAt`, and 12 hours for `leaseSeconds` of a claim and
  `extendSeconds` of a heartbeat (`400 invalid_request`). Each limit is a
  setting: `limits.maxBodyBytes`, `limits.maxDelaySeconds` and
  `limits.maxLeaseSeconds`, or `LIMITS_MAX_BODY_BYTES`,
  `LIMITS_MAX_DELAY_SECONDS` and `LIMITS_MAX_LEASE_SECONDS` in the
  environment. If your clients need more, set the limit on every node before
  you upgrade; earlier releases ignore the settings. On v0.5.16 the metric
  `codeq_upcoming_refusal_total` counts the requests that need it. In Raft
  mode a body may be at most 16 MiB. A delay or a lease of more than 292
  years, which used to overflow and end at once, is refused with the others.
  `docs/limits.md` has the details
  ([#767](https://github.com/osvaldoandrade/codeq/issues/767)).
- The batch limits, 100 creates, 100 results and 10 claims, hold on the gRPC
  streams too, and are settings: `limits.maxCreateBatch`,
  `limits.maxResultBatch` and `limits.maxClaimBatch`. A worker that asks for
  more than 10 tasks in one `Ready`, such as one built with a `BatchSize` over
  10, gets a `ServerError` and no tasks: raise `limits.maxClaimBatch` or lower
  the size before you upgrade
  ([#767](https://github.com/osvaldoandrade/codeq/issues/767)).
- A task, a schedule or a topic is created only under a name of 1 to 200
  characters from `[A-Za-z0-9._:@+-]` that starts with a letter or a digit.
  What is stored under another name keeps working: a task can be read, claimed
  and completed, and a schedule keeps firing. The server logs a warning with
  the event `codeq_schedule_old_command` when such a schedule fires, at most
  once an hour for each; store it again under another command. This release
  also finds the waiting tasks of a command that contains `/` after a restart;
  the releases from v0.4.0 to v0.5.17 do not
  ([#767](https://github.com/osvaldoandrade/codeq/issues/767)).
- A server whose `defaultLeaseSeconds` is larger than `limits.maxLeaseSeconds`,
  or that has a limit out of range, does not start and names the setting
  ([#767](https://github.com/osvaldoandrade/codeq/issues/767)).
- The server refuses to start with a configuration it does not fully
  understand. It used to ignore what it did not understand and run with the
  default. Run `codeq-server --validate` of this release with your
  configuration file and the environment of your server before you upgrade; it
  lists everything below that applies to you
  ([#770](https://github.com/osvaldoandrade/codeq/issues/770)):
  - A key of the configuration file that is not a setting, at the top level,
    below another key or in `persistenceConfig` (`PERSISTENCE_CONFIG`
    included). Correct the key or delete it. A file that is more than one YAML
    document is refused too.
  - `CODEQ_CONFIG_PATH` naming a file that does not exist. Unset the variable
    to run without a file.
  - An environment variable that should be a number or a boolean and is not.
    A boolean is `true`, `1`, `yes`, `false`, `0` or `no`; `RAFT_ENABLED=on`,
    for example, used to mean `false`.
  - An entry of `RAFT_PEERS`, `RAFT_PEER_HTTP_ADDRS` or `RAFT_PEER_DIAL_ADDRS`
    that is not `id=address`. It used to be dropped.
  - An `env` other than `dev` and `prod`. Any other value was treated as
    `prod`, so write `prod`.
  - A `logLevel` other than `debug`, `info`, `warn` and `error`, or a
    `logFormat` other than `json` and `text`.
  - A `timezone` that is not an IANA time zone, which used to mean UTC, and a
    `backoffPolicy` other than `exp_full_jitter`, `exp_equal_jitter`,
    `exponential`, `linear` and `fixed`, which used to mean `exp_full_jitter`.
    To keep what your server does today, write that value.
  - Without `raft.muxEnabled`, a peer whose port plus the index of a shard is
    over 65535. That shard could never reach it.
  - A command line argument other than `--validate`.
- For programs that import `pkg/config`: `LoadConfig` and `LoadConfigOptional`
  return the errors above, `LoadConfigOptional` no longer ignores a file that
  does not exist, and neither function logs. `Config.Validate` joins its errors
  one per line and drops the prefix `config validation failed`
  ([#770](https://github.com/osvaldoandrade/codeq/issues/770)).
- The static-ring cluster mode is removed. `cluster.enabled` selected a
  consistent-hash ring of nodes with static membership and no replication.
  A server now refuses to start, and names the setting, when its
  configuration file has a top-level `cluster` key (whatever it contains,
  `enabled: false` included) or when its environment sets `CLUSTER_ENABLED`,
  `CLUSTER_SELF_ID`, `CLUSTER_GRPC_ADDR` or `CLUSTER_NODES` to a non-empty
  value. Delete the key and the variables. If you ran the mode, move to Raft
  (the `raft.*` keys; `deploy/docker-compose/raft-cluster` is a working
  three-node example) or to a single node. There is no conversion in place,
  because each ring node holds only the tasks whose IDs it owns: start the
  new deployment empty, send producers to it, keep workers on the old nodes
  until their queues are empty, then stop the old nodes.
  `deploy/docker-compose/cluster` is gone
  ([#771](https://github.com/osvaldoandrade/codeq/issues/771)).
- The configuration keys `sharding`, `redisAddr` and `redisPassword` are
  removed. The server decoded them and used none of them. A configuration
  file that still has one of them at the top level refuses to start; delete
  the key. A node is split into Pebble shards with `numShards` in
  `persistenceConfig`, which is unchanged
  ([#771](https://github.com/osvaldoandrade/codeq/issues/771)).
- `codeq migrate-shards` and the `--redis-addr` flag of `codeq install` are
  removed. The command only returned an error and the flag was ignored. Both
  are errors now; take them out of your scripts
  ([#771](https://github.com/osvaldoandrade/codeq/issues/771)).
- The Go packages `pkg/app`, `pkg/persistence`, `pkg/persistence/memory` and
  `pkg/persistence/persistencetest` are removed, and with them
  `domain.ShardSupplier`, `config.ClusterConfig`, `config.ClusterNodeSpec`,
  `config.ShardingConfig`, `config.ShardBackendConfig` and the
  `config.Config` fields `Cluster`, `Sharding`, `RedisAddr` and
  `RedisPassword`. A program that used `pkg/app` to build a server with its
  own authentication provider calls the new `pkg/server.Run` instead, with
  `server.WithProducerValidator` and `server.WithWorkerValidator` or with a
  provider registered through `auth.RegisterProvider`;
  `examples/custom-auth` is a complete program. `pkg/server` runs the HTTP
  server and the shutdown itself and does not expose the application, its
  gin engine or its services. Nothing replaces `pkg/persistence`: the server
  persists on Pebble and reads no storage registry
  ([#771](https://github.com/osvaldoandrade/codeq/issues/771)).
- `config.LoadConfig` and `config.LoadConfigOptional` return a
  `*config.RemovedKeyError` for each removed setting they find. It carries
  the setting, the release that removed it and what replaces it
  ([#771](https://github.com/osvaldoandrade/codeq/issues/771)).
- With the cluster mode gone, concurrent creates that share an
  `idempotencyKey` produce one task in every mode. The single-node and Raft
  cases were already fixed; the ring was the last one
  ([#734](https://github.com/osvaldoandrade/codeq/issues/734)).

### What the next release will change

- From v0.7.0 a claim for which neither the request nor the `eventTypes` of the
  token names a command gets `400 invalid_request`. Today a claim without commands
  under a grant with `*` is for `GENERATE_MASTER` and `GENERATE_CREATIVE`; then `*`
  no longer stands for any command there. Name the commands now: in each claim
  (`commands` over HTTP and in `Ready`, `Commands` in the Go client), or in
  `eventTypes` in place of `*`. Nothing changes for a grant without `*`. The server
  logs a warning about the claims to change, at most once an hour for each tenant,
  with the event `codeq_deprecated_claim`
  ([#768](https://github.com/osvaldoandrade/codeq/issues/768)).
- v0.7.0 removes `allowProducerAsWorker` (`ALLOW_PRODUCER_AS_WORKER`), which lets
  every token that may create tasks work on them too, and refuses to start while
  it is on. Give the tokens of your workers the worker scopes they use and
  `eventTypes`, as `docs/security/scopes.md` describes, turn the setting off while
  you run v0.6.0, and see that your workers still get their tasks. The server logs
  a warning at startup while it is on, with the event `codeq_deprecated_setting`
  ([#768](https://github.com/osvaldoandrade/codeq/issues/768)).
- From v0.7.0 a data directory records the number of shards it was created with,
  and the server refuses to start with another `numShards`. Today it starts, and
  the tasks stored under the old number cannot be reached. If you changed
  `numShards` on a directory that held data, set it back before you upgrade
  ([#772](https://github.com/osvaldoandrade/codeq/issues/772)).
- From v0.7.0 the settings `raft.topicCatalogProtocol` and
  `raft.scheduleCatalogProtocol` are deprecated: the cluster finds out by itself
  when every node can use a feature. They keep working in v0.7.0
  ([#772](https://github.com/osvaldoandrade/codeq/issues/772)).
- From v0.7.0 the policy of a topic is applied to the tasks of its queue. Today
  only the fields of absolute expiry are; the others are stored and have no
  effect. The server logs one warning at startup for each topic whose tasks
  will be treated differently (`event=codeq_upcoming_topic_policy`, with the
  tenant, the topic and the fields). Look at each of them before you upgrade
  to v0.7.0 and correct the values that were never meant to apply
  ([#773](https://github.com/osvaldoandrade/codeq/issues/773)):
  - `maxAttempts` becomes the default of a task created without its own.
  - `priorityTiers` are the priorities a task may have, within 0 to 9. A create
    with another priority answers `400`. A stored 10 is read as 9.
  - `deadLetterTopicRef` takes effect while the topic it names exists: each
    task that is dead-lettered then also becomes a new task of that queue, and
    the original stays where it is. Make sure something consumes that queue.
    A topic with `absoluteExpiry` is left out, because the copy would outlive
    the task.
  - `retentionSeconds` is how long a finished task and its result are kept,
    counted from the moment it finished. Without it they are kept for 24 hours.
    Dead-lettered tasks have a setting of their own, `dlqRetentionSeconds`.
  - `maxConsumers` is the most tasks of the queue in progress at once.
- From v0.7.0 a dead-lettered task is kept for 14 days, where it is kept for
  about one day today. This holds for every queue, with a topic or without, and
  the new policy field `dlqRetentionSeconds` changes it. Plan for the disk space
  if many of your tasks are dead-lettered
  ([#773](https://github.com/osvaldoandrade/codeq/issues/773)).
- From v0.7.0 the rate limits of the API (`rateLimit.producer`,
  `rateLimit.worker`, `rateLimit.admin`) are counted for each tenant, where they
  are counted for each token today, and they also apply to creates and claims on
  the gRPC streams. If you set them, check that the values fit a whole tenant
  ([#779](https://github.com/osvaldoandrade/codeq/issues/779)).

## 0.7.0

### What breaks in this release

- A claim for no command gets `400 invalid_request`, and on the worker stream a
  `ServerError` with that code. A claim is for the commands it names, or else for
  the ones that the `eventTypes` of its token list, and `*` lists none. Until now
  a claim without commands under a grant with `*` was for `GENERATE_MASTER` and
  `GENERATE_CREATIVE`; with `["*", "render"]` it is for `render` now. Name the
  commands in each claim (`commands` over HTTP and in `Ready`, `Commands` in the
  Go client, whose `Run` returns the refusal), or list them in `eventTypes`.
  v0.6.0 logs a warning with the event `codeq_deprecated_claim` for each tenant
  that has claims to change
  ([#768](https://github.com/osvaldoandrade/codeq/issues/768)).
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
- The way back to v0.6.x closes when the last node of a cluster runs this
  release. Seconds later the cluster version rises above 1, which is what
  v0.6.x can apply, and from then on the data can hold records that v0.6.x
  misreads. A node without Raft is past that point as soon as it has started.
  To keep the way back open, set `RAFT_MAX_CLUSTER_VERSION=1` on every node
  before its first start of this release, and remove it, one node at a time,
  when you no longer need it. Use the variable and not the key
  `raft.maxClusterVersion`: v0.6.x refuses a configuration file with a key it
  does not know.
  [Upgrading a cluster](https://github.com/osvaldoandrade/codeq/blob/main/docs/upgrading.md)
  has the steps of the upgrade and of the way back
  ([#772](https://github.com/osvaldoandrade/codeq/issues/772)).
- A server refuses to start when `numShards` in `persistenceConfig` is not the
  number its data directory was created with, as v0.6.0 announced. Earlier
  releases started, and the tasks stored before the change were out of reach.
  Set `numShards` back to the number the error names; it cannot be changed for a
  directory that holds data. If you lowered it under an earlier release and have
  run with the lower number since, keep the number and move the unused stores
  out of the directory instead
  ([the data directory](https://github.com/osvaldoandrade/codeq/blob/main/docs/upgrading.md#the-data-directory),
  [#772](https://github.com/osvaldoandrade/codeq/issues/772)).

### What the next release will change

- From v0.8.0 the server ignores `raft.topicCatalogProtocol` and
  `raft.scheduleCatalogProtocol`; the cluster version alone turns queue topics
  and recurring schedules on. Before you upgrade to it, check that
  `clusterVersion` on `GET /version` is 1 or above on every node, and delete
  the two settings. A cluster that stays at version 0 names the reason in the
  log of its leader (`the cluster version cannot rise yet`); most often a node
  has no entry in `raft.peerHTTPAddrs`
  ([#772](https://github.com/osvaldoandrade/codeq/issues/772)).
- From v0.8.0 a Raft node that starts with an empty data directory takes no part
  in a cluster that has been formed before until an operator adds it, with the new
  commands `codeq cluster remove` and `codeq cluster add`. Until then it answers
  `503`, does not vote and confirms no writes, like a node that is down. Today it
  takes its old place by itself. It then votes although it has forgotten which
  writes it had confirmed, and an acknowledged write can be lost when the leader
  fails at that moment. If you replace nodes or empty their volumes with a script,
  add the two commands to it when you upgrade. Until then follow
  [the steps for an empty data directory](https://github.com/osvaldoandrade/codeq/blob/main/docs/storage-safety.md#a-node-that-starts-with-an-empty-data-directory).
  A node with `raft.bootstrap` forms a new cluster only once each of its peers has
  answered that its data directory is empty too, so start all nodes of a new cluster.
  Nothing changes for a server without Raft and for nodes that keep their data
  directory
  ([#784](https://github.com/osvaldoandrade/codeq/issues/784)).
- From v0.8.0 a server with `raft.enabled: true` syncs every commit to disk
  unless `fsyncOnCommit` is set to `false`. Today it does so only with
  `fsyncOnCommit: true`, and without it a power failure on several nodes at once
  can take acknowledged writes. A commit then waits for the disks of a majority,
  so throughput depends on how fast they sync. Try `fsyncOnCommit: true` in
  `persistenceConfig` before you upgrade, or set it to `false` to keep what you
  have. Nothing changes for a server without Raft
  ([#787](https://github.com/osvaldoandrade/codeq/issues/787)).
- From v0.8.0 the Helm chart deploys a `StatefulSet` in place of the
  `Deployment`, `replicaCount` is 1 for a single node and 3 or 5 for a Raft
  cluster, and `autoscaling` is gone: a data directory belongs to one process.
  Install the chart of v0.7.0 first, because it makes Helm keep the volume with
  your tasks. If you set `replicaCount` above 1 or `autoscaling.enabled: true`,
  go back to one replica now; today such pods share one volume, and only one of
  them can open it
  ([#788](https://github.com/osvaldoandrade/codeq/issues/788)).
- From v0.8.0 the gauge `codeq_queue_depth` is deprecated, and
  `codeq_queue_tasks` replaces it. The old one is adjusted in memory when a task
  is created, claimed or requeued from the dead letters, so it is wrong after a
  restart, a `nack` or a change of the Raft leader. The new one has the counts of
  the store, for the states `ready`, `delayed`, `in_progress` and `dlq`. v0.8.0
  has both; change your dashboards and alerts then
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).

## 0.8.0

### What breaks in this release

- A Raft node that starts with an empty data directory takes no part in a cluster that
  was there before, until it is removed and added with `codeq cluster remove` and
  `codeq cluster add`. Until then it answers `503`, does not vote and confirms no
  writes, like a node that is down. v0.7.0 let it take its old place, although it had
  forgotten which writes it had confirmed, and an acknowledged write could be lost. If a
  script of yours replaces nodes or empties their volumes, add the two commands to it
  ([Replace a node](https://github.com/osvaldoandrade/codeq/blob/main/docs/cluster-operations.md#replace-a-node),
  [#784](https://github.com/osvaldoandrade/codeq/issues/784)).
- The first start of a new cluster needs every node that is named in
  `raft.peerHTTPAddrs`. Until now a majority was enough. If you write your own manifests
  for Kubernetes, set `podManagementPolicy: Parallel` in the StatefulSet and
  `publishNotReadyAddresses: true` in its headless Service, because no node is ready
  before it has reached the others
  ([Start a new cluster](https://github.com/osvaldoandrade/codeq/blob/main/docs/cluster-operations.md#start-a-new-cluster),
  [#784](https://github.com/osvaldoandrade/codeq/issues/784)).
- Set `raft.peerHTTPAddrs` on every node of a cluster. An empty node without it has
  nobody to ask, takes part at once as before, and logs a warning
  ([#784](https://github.com/osvaldoandrade/codeq/issues/784)).
- `codeq cluster` works from cluster version 3 on. When a node loses its data while you
  upgrade from v0.7, start it empty with the new release, finish the upgrade on the other
  nodes, and then remove it and add it
  ([the steps](https://github.com/osvaldoandrade/codeq/blob/main/docs/upgrading.md#a-node-that-loses-its-data-during-the-upgrade),
  [#784](https://github.com/osvaldoandrade/codeq/issues/784)).
- A server with `raft.enabled: true` syncs every commit to disk, unless
  `fsyncOnCommit` in `persistenceConfig` is `false`. A cluster keeps every write it
  has acknowledged, even when all of its nodes crash or lose their power at once,
  and a node no longer forgets a vote it gave. Nothing changes for a server without
  Raft, nor for one that sets `fsyncOnCommit`
  ([what a crash can take](https://github.com/osvaldoandrade/codeq/blob/main/docs/storage-safety.md#when-an-acknowledged-write-is-on-the-disk),
  [#787](https://github.com/osvaldoandrade/codeq/issues/787)).
- The slower the disks sync, the more this costs: where a sync took a little more
  than 1 ms, a benchmark kept 71% of its throughput with hundreds of requests at
  once, and 30% with 32 clients that wait for each answer
  ([figures](https://github.com/osvaldoandrade/codeq/blob/main/docs/performance.md#a-cluster-with-and-without-the-syncs)).
  To stay with the old behavior, set `fsyncOnCommit: false` on every node: when a
  majority of the nodes crashes at once, the writes acknowledged since the last sync
  can then be lost, as with v0.7.0, and the server logs a warning when it starts
  (event `codeq_raft_unsynced`)
  ([#787](https://github.com/osvaldoandrade/codeq/issues/787)).
- Before you upgrade a cluster, look at `codeq_storage_sync_duration_seconds` of
  v0.7.0: it shows how long your disks take for a sync. A write waits for three
  syncs, one after the other, and writes that arrive together share them. A node
  also stores its vote before it gives it, so keep `raft.heartbeatMS` and
  `raft.electionMS` (1000 each, unless you set them) far above that time
  ([#787](https://github.com/osvaldoandrade/codeq/issues/787)).
- A configuration made from `deploy/config/codeq-pebble.example.yml` holds
  `fsyncOnCommit: false`, which keeps the old behavior. Delete the line, on every
  node, to have the cluster sync
  ([#787](https://github.com/osvaldoandrade/codeq/issues/787)).
- During a rolling upgrade the nodes of both releases work together, and the
  cluster is as safe as v0.7.0 is. From the start of the last node with this
  release on it keeps what it acknowledges. The new nodes sync and the old ones do
  not, so under load a new node can need a while to catch up. Wait until `GET
  /readyz` of the new node answers `200` before you stop the next one
  ([when it does not](https://github.com/osvaldoandrade/codeq/blob/main/docs/upgrading.md#when-a-new-node-does-not-catch-up)).
  A node that goes back to v0.7.0 no longer syncs unless `fsyncOnCommit` is `true`,
  and refuses the tasks of a topic with `absoluteExpiry`
  ([#787](https://github.com/osvaldoandrade/codeq/issues/787)).
- The Helm chart installs a `StatefulSet` in place of the `Deployment`. It goes on
  with the volume of the release, so the tasks stay, but the old server has to be
  down before the new one starts, and the chart refuses the upgrade until it is.
  Run v0.7.0 first. Then, for a release called `codeq`:

  ```bash
  # Only if you do not have the chart of v0.7.0:
  kubectl annotate pvc codeq-pebble helm.sh/resource-policy=keep
  kubectl scale deployment codeq --replicas=0
  kubectl wait pod --for=delete --selector app.kubernetes.io/instance=codeq --timeout=2m
  helm upgrade codeq oci://ghcr.io/osvaldoandrade/charts/codeq --version 0.8.0 -f my-values.yaml
  ```

  Before that, delete `image.tag`, `autoscaling`, `secrets.enabled` and
  `service.targetPort` from your values, and set `replicaCount: 1`: the chart
  accepts 1, 3 and 5, and a single node does not become a cluster by an upgrade.
  The objects now have the name of the release. The old chart called them `codeq`
  in every release, so if yours has another name, add `fullnameOverride: codeq`.
  The
  [README of the chart](https://github.com/osvaldoandrade/codeq/blob/main/helm/codeq/README.md#moving-from-the-chart-of-v070)
  has the way back too
  ([#788](https://github.com/osvaldoandrade/codeq/issues/788)).

### What the next release will change

- From v0.9.0 a server whose Raft port listens off loopback without TLS refuses to
  start. This release logs a warning at every start (`codeq_raft_plaintext`). Give
  the nodes certificates before you upgrade
  ([how](https://github.com/osvaldoandrade/codeq/blob/main/docs/security/transport.md#move-a-running-cluster-to-tls)),
  or set `raft.allowInsecure: true` (`RAFT_ALLOW_INSECURE`, in the Helm chart
  `config.raft.allowInsecure`) if something else protects the port, such as a service
  mesh or a network of its own. Nothing changes for a server without Raft
  ([#783](https://github.com/osvaldoandrade/codeq/issues/783)).
- v0.9.0 removes the gauge `codeq_queue_depth`. Look for the name in your own
  dashboards and alerts before you upgrade to it, because an alert on a metric that
  does not exist never fires. `sum by (command) (codeq_queue_tasks{state="ready"})`
  has the same numbers in this release already
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
- From v0.9.0 a topic can have subscriptions
  ([ADR 0025](https://github.com/osvaldoandrade/codeq/blob/main/docs/adr/0025-fan-out-topics.md)),
  and `limits.maxSubscriptionsPerTopic` (`LIMITS_MAX_SUBSCRIPTIONS_PER_TOPIC`) bounds
  how many. Today the setting does nothing. v0.9.0 does not start with a value over
  100, and `0` means 16 there and no longer no limit. If you have set it, lower it to
  100 or less before you upgrade, or delete it
  ([#791](https://github.com/osvaldoandrade/codeq/issues/791)).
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
- From v0.9.0 the callback to the `webhook` of a task or a schedule follows only the
  redirects `307` and `308`. After a `301`, `302` or `303` the server sends a `GET`
  without a body to the new URL today, and takes a `2xx` for a delivery. v0.9.0 counts
  such an answer as a failed attempt. If a receiver of yours redirects, name the final
  URL as the `webhook` before you upgrade
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- From v0.9.0 a task that has not ended by its
  [absolute deadline](https://github.com/osvaldoandrade/codeq/blob/main/docs/absolute-expiry.md)
  calls its `webhook`, with the new status `EXPIRED`. Today it calls nobody. The body
  of every callback also gets new fields. Before you upgrade, let your receivers accept
  a status and fields that they do not know
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- From v0.9.0 the server sends the callback to the `webhook` of a task or a schedule
  until the receiver answers `2xx`, for up to 24 hours. Today it gives up after five
  attempts, about half a minute after the end of the task. So a callback can arrive
  hours later, and a receiver that keeps refusing one gets it about 70 times in a day:
  answer `2xx` to a callback that you do not want. Without a setting of yours
  `resultWebhookMaxAttempts` is `0` then, which means no limit, and
  `resultWebhookMaxBackoffSeconds` is 1800 instead of 60. A value that you have set
  stays, also one that came with `deploy/config/codeq.example.yml`. To keep five
  attempts, set `resultWebhookMaxAttempts` to `5`
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- From v0.9.0 a node has at most 64 callbacks on their way to one host and port at the
  same time, and 256 in all. Today there is no limit. The others wait, so let a
  receiver answer first and do its work afterwards
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- From v0.9.0 the field `artifacts` of a callback is always a list. Today it is `null`
  for a single result without artifacts. And a callback that arrives after the absolute
  deadline of its task has no `result`, `error`, `artifacts` or `metadata`, because
  nothing of a task is kept past its deadline
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- From v0.9.0 `codeq_webhook_deliveries_total{kind="task_result",outcome="failure"}`
  counts a callback when the server gives it up, which can be a day after the end of
  the task. An alert on it, such as `CodeqWebhookFailureRate`, comes that late. v0.9.0
  has a metric for the age of the oldest callback that has not arrived
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- From v0.9.0 `Run` of `pkg/workerclient` connects again by itself when the
  connection breaks or its node goes away. Today it returns then. It ends when its
  context does, and returns `nil` for that, not `context.Canceled`. It still returns an
  error when the server refuses the token or a setting for good. If your program calls
  `Run` in a loop, let the loop end once `ctx.Err() != nil`, which works with this
  release too. A loop that waits for `context.Canceled` would never end
  ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- From v0.9.0 `Run` waits up to 25 seconds for its handlers once its context has ended,
  and their contexts end only after that. Today they end at once. If something kills
  your program less than 30 seconds after it has told it to stop, set the new
  `Config.DrainTimeout` when you upgrade
  ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- From v0.9.0 the worker client renews the lease of a task for as long as its handler
  runs. Today another worker gets the task when the lease ends. A handler that hangs
  then keeps its task, so give the work in your handlers a time limit. The token of a
  worker needs the scope `codeq:heartbeat` for this, and `codeq:nack` where
  `workerclient.Abandon` needs `codeq:abandon` today. Add both before you upgrade
  ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- From v0.9.0 a worker client without a `WorkerID` makes a name of the host and a random
  part. Today the server takes the subject of the token. Set `WorkerID` to that subject
  if you look for it in the `workerId` of a task, or if you report over HTTP about tasks
  that came on the stream
  ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- The Go clients of v0.9.0 speak only the new services on the worker stream and the
  producer stream, which a server has from v0.9.0 on. Upgrade your servers first, and
  then the programs that are built with `pkg/workerclient` or `pkg/producerclient`.
  Programs that are built with this release keep working until your servers run v1.0.0
  ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- Four smaller changes come to the worker client with v0.9.0. A `WorkerID` has 1 to 255
  printable ASCII characters and no space at either end, where today any text works. A
  handler that returns the empty `workerclient.Result{}` gives its task back, where
  today that completes the task. A client has one `Run` at a time and refuses a second
  one, so make a client for each. `Config.IdleBackoff` has no effect any more, because
  the client chooses its pauses itself
  ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- v1.0.0 removes some names of the Go clients, among them `Connect` and `Session` of
  `pkg/producerclient`. v0.9.0 still has them, marks them as deprecated and says what
  takes their place, so there is nothing to do before
  ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- From v0.9.0 the gRPC services are in versioned packages, `codeq.worker.v1` for
  the worker stream and `codeq.producer.v1` for the producer stream. If you
  generated a client of your own from `workerpb.proto` or `producerpb.proto`, it
  calls `workerpb.WorkerStream` or `producerpb.ProducerStream`. v0.9.0 serves these
  names next to the new ones, so your client keeps working; v1.0.0 removes them.
  There is nothing to do now. Once all your servers run v0.9.0, generate the client
  again from the `.proto` files of that release, and do so before you upgrade to
  v1.0.0. A program that uses the Go clients (`pkg/workerclient`,
  `pkg/producerclient`) has to be built with v0.9.0 or later by then
  ([#796](https://github.com/osvaldoandrade/codeq/issues/796)).
- v0.9.0 changes what the CLI prints when a command fails. Today that is the answer of
  the server, twice: `error (404): {"error":"task_not_found","message":"no such task"}`.
  v0.9.0 prints one line with the code, the message, the HTTP status and the ID of the
  request and, where there is something to do about it, one more that says what. The exit
  status stays `1`. If a script of yours takes the JSON out of the text, let it look for
  the code alone (`task_not_found`), which is in both
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- From v0.9.0 `codeq worker start` needs the scope `codeq:nack` to give a task back,
  where it needs `codeq:abandon` today. It gives tasks back with `--ack abandon`, which
  is the default. Add the scope to the token before you upgrade the CLI
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- From v0.9.0 `codeq worker start` ends with the exit status `1` when the server refuses
  its token or what it asks for, such as an event that the token does not allow. Today it
  writes a warning, asks again for ever and ends with `0` when you stop it. If something
  restarts the command when it fails, give that a pause and an alert
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- From v0.9.0 the CLI follows no redirect. If the address of your server begins with
  `http://` and the server redirects to `https://`, set the `https://` address now, in
  `--base-url`, in `CODEQ_BASE_URL` or in the profile (`codeq init`). With the redirect the
  token travels unencrypted first
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- From v0.9.0 the CLI has no identity service built in. Today `codeq init` and
  `codeq auth login` take `https://api.storifly.ai/v1/accounts` when you name no
  other address. v0.9.0 asks for the address, and ends with an error when there is
  nobody to ask. A profile that has one keeps it. If a script logs in on a new
  machine, let it pass `--iam-base-url` or set `CODEQ_IAM_BASE_URL`, which works with
  this release too ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- From v0.9.0 the worker routes answer `403` with `forbidden` to a valid token that
  has no subject (`sub`), no `eventTypes` or no scope at all. A worker token without
  `eventTypes` gets the same from `GET /v1/codeq/tasks/{id}`,
  `GET /v1/codeq/tasks/{id}/result` and `GET /v1/codeq/raft/status`. v0.8.0 answers
  `401` with `unauthorized`, as it does to a token that is not valid. The `message`
  says what the token lacks. If your worker gets a new token after a `401`, see to it
  that it reports a `403` as an error: a new token of the same kind does not help
  ([#886](https://github.com/osvaldoandrade/codeq/issues/886)).
- From v0.9.0 `GET /v1/codeq/admin/queues` always answers with a list that has one
  entry for each queue. v0.8.0 does so when you ask for it with `format=list`, and
  v0.9.0 takes that parameter too, so you can change your client now. Without it
  v0.8.0 answers with a number for each queue and state, as v0.7.0 does:

  ```json
  {"codeq:q:generate_master:acme:pending:3": 12, "codeq:q:generate_master:acme:dlq": 1}
  ```

  In the list, `pending:<priority>` is in `ready` and in `readyByPriority`, `inprog`
  is `inProgress`, and a pause is `paused: true`:

  ```json
  {"queues": [{"command": "generate_master", "ready": 12, "delayed": 0, "inProgress": 0, "dlq": 1, "readyByPriority": [{"priority": 3, "count": 12}], "paused": false}]}
  ```

  The list has pages of 100 queues, or of as many as you ask for with `limit`, up to
  500: read the next one with `cursor=<nextCursor>` until an answer has no
  `nextCursor` ([#886](https://github.com/osvaldoandrade/codeq/issues/886)).
- From v0.9.0 `GET /v1/codeq/admin/schedules` takes `limit` and `cursor`, and with
  either of them it answers one page. Today it ignores both and answers every schedule.
  If a client of yours already sends one of them, delete it from the request, or let the
  client follow `nextCursor` until an answer has none. Without them nothing changes
  ([#887](https://github.com/osvaldoandrade/codeq/issues/887)).

## 0.9.0

### What breaks in this release

- The gauge `codeq_queue_depth` is gone, as v0.8.0 announced. Use
  `sum by (command) (codeq_queue_tasks{state="ready"})`, which has the same numbers and
  is there since v0.8.0. Look for the old name in your dashboards and alerts before you
  upgrade, because an alert on a metric that does not exist never fires
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
- `limits.maxSubscriptionsPerTopic` (`LIMITS_MAX_SUBSCRIPTIONS_PER_TOPIC`) bounds how
  many subscriptions a topic can have, as v0.8.0 announced. A server does not start
  with a value over 100, and `0` means 16 and no longer no limit. If you have set it,
  lower it to 100 or less before you upgrade, or delete it
  ([#791](https://github.com/osvaldoandrade/codeq/issues/791)).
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
- The gRPC streams have new names with a version, `codeq.worker.v1.WorkerStream` and
  `codeq.producer.v1.ProducerStream`. Their `.proto` files are under
  [`api/proto`](https://github.com/osvaldoandrade/codeq/tree/main/api/proto). v0.9.0
  still serves the old names, `workerpb.WorkerStream` and `producerpb.ProducerStream`,
  as before, so no client has to change with this upgrade. v1.0.0 removes them. If you
  generated a client from the old files, generate it from the new ones once every node
  runs v0.9.0, because an older server does not know the new names. Three things are
  different there: how a refusal looks, the end of a lease, which is a time and not a
  text, and a node that leads no shard, which ends the stream
  ([the whole list](https://github.com/osvaldoandrade/codeq/blob/main/docs/streams.md#from-the-names-before-v090),
  [#796](https://github.com/osvaldoandrade/codeq/issues/796)).
- The CLI has no identity service built in. `codeq auth login` asks for the address when
  neither `--iam-base-url`, `CODEQ_IAM_BASE_URL` nor the profile has one, and fails when
  there is nobody to ask. `codeq init` goes on without it. If a script logs in on a new
  machine, let it name the address
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- What a command prints when it fails is another text. It was the answer of the server,
  twice. Now it is one line with the code, the message, the HTTP status and the ID of
  the request, and one more where there is something to do about it. The exit status is
  still `1`. A script that took the JSON out of the text can look for the code alone,
  such as `task_not_found`
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- `codeq worker start` needs the scope `codeq:nack` to give a task back, which is what
  it does without `--ack`. It needed `codeq:abandon`. Add the scope to the token before
  you upgrade the CLI
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- `codeq worker start` ends with the exit status `1` when the server refuses its token
  or what it asks for, also when that happens while it runs. It went on for ever with a
  warning. If something restarts the command when it fails, give that a pause and an
  alert ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- The CLI follows no redirect of the server or of the identity service, because it would
  take the token or the password along. The error names the address. Set it in
  `--base-url`, in `CODEQ_BASE_URL` or in the profile
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- `GET /v1/codeq/admin/queues` always answers with a list that has one entry for each
  queue. v0.8.0 does so for `format=list` only, and answers any other request with a
  number for each queue and state:

  ```json
  {"codeq:q:generate_master:acme:pending:3": 12, "codeq:q:generate_master:acme:dlq": 1}
  ```

  In the list, `pending:<priority>` is in `ready` and in `readyByPriority`, `inprog`
  is `inProgress`, and a pause is `paused: true`:

  ```json
  {"queues": [{"command": "generate_master", "ready": 12, "delayed": 0, "inProgress": 0, "dlq": 1, "readyByPriority": [{"priority": 3, "count": 12}], "paused": false}]}
  ```

  A page has 100 queues, or as many as you ask for with `limit`, up to 500. Read the
  next one with `cursor=<nextCursor>` until an answer has no `nextCursor`.

  Change your client before you upgrade: let it send `format=list` and read the list.
  Then it gets the same from v0.8.0 and from v0.9.0, also while the nodes of a cluster
  run different versions. v0.9.0 ignores the parameter, so you can leave it out later
  ([#919](https://github.com/osvaldoandrade/codeq/issues/919)).
- The worker routes answer `403` with `forbidden` to a valid token that has no subject
  (`sub`), no `eventTypes` or no scope at all. A worker token without `eventTypes` gets
  the same from `GET /v1/codeq/tasks/{id}`, `GET /v1/codeq/tasks/{id}/result` and
  `GET /v1/codeq/raft/status`. v0.8.0 answers `401` with `unauthorized`. A `401` now
  always means that the token is missing or not valid. If your worker gets a new token
  after a `401`, see to it that it reports a `403` as an error: a new token of the same
  kind does not help ([#919](https://github.com/osvaldoandrade/codeq/issues/919)).
- A result callback follows only the redirects `307` and `308`. After a `301`, `302`
  or `303` the server used to send a `GET` without a body to the new URL and to count
  its `2xx` as a delivery. Such an answer is now a failed attempt: name the final URL
  as the `webhook`
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- **Upgrade your servers first, and then build your programs with the Go clients of this
  release.** On the gRPC streams the clients use the names of v0.9.0, which an older server
  does not know. Over HTTP they work with v0.8.0 as well. Programs that were built with
  v0.8.0 go on working with a server of this release
  ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- `Run` of `pkg/workerclient` goes on until its context ends, and returns `nil` then, not
  `context.Canceled`. When the connection breaks or its node stops, it connects again and
  reports the tasks in hand there, where it used to return. It returns an error only when
  the server refuses the token or a setting for good. If your program calls `Run` in a loop,
  let the loop end once `ctx.Err() != nil`. A client has one `Run` at a time and refuses a
  second one ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- When its context ends, `Run` takes no more tasks and waits up to 25 seconds for the
  handlers, whose contexts used to end at once. What is not done by then goes back to the
  queue. If something kills your program less than 30 seconds after it has told it to stop,
  set `Config.DrainTimeout` ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- The worker client renews the leases of its tasks. **The token of a worker needs the scope
  `codeq:heartbeat` for that, and `codeq:nack` to give a task back unused**, for which
  `Abandon` needed `codeq:abandon`. A handler that hangs keeps its task, so give the work in
  it a time limit ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- Without a `WorkerID` the worker client makes a name of the host and a random part. Before,
  the server took the subject of the token. A `WorkerID` has 1 to 255 printable ASCII
  characters and no space at either end
  ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- What a handler does wrong has other consequences in the worker client. The empty
  `workerclient.Result{}` completed the task, and now gives it back as `NackWithBackoff`
  does. So does a panic, which ended the program; it is in the log with its stack. A result
  that is no JSON object, or larger than the server takes, now fails the task at once,
  because the next delivery would do the work for the same end
  ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- A server whose Raft port listens without TLS on an address that other machines can
  reach does not start, as v0.8.0 announced. Such an address is a wildcard like
  `:7000`, the address of an interface, or a name other than `localhost`. The server
  ends with status 1 before it opens its data directory, and says which address it
  is:

  ```
  [ERROR] invalid configuration:
  [ERROR] raft.allowInsecure is not true, and Raft would listen without TLS at raft.bindAddr ":7000", which is off loopback: nothing encrypts what it replicates there, and nothing identifies a peer. Give the nodes certificates (tls.raft, see docs/security/transport.md), or set raft.allowInsecure: true where something else protects the port
  ```

  A server without Raft is not concerned. Neither is a node whose `raft.bindAddr` is
  on loopback, or whose `tls.raft.mode` is `permissive` or `strict`. To see before the
  upgrade whether a node is concerned, look for `codeq_raft_plaintext` in its log:
  v0.8.0 writes that warning at every start of such a node. Or run
  `codeq-server --validate` of v0.9.0 with the configuration of the node. It prints
  the second line above and exits with status 1, and starts nothing.

  Then do one of these on every node before you upgrade. v0.8.0 knows both:
  - give the nodes certificates
    ([how, in a cluster that runs](https://github.com/osvaldoandrade/codeq/blob/main/docs/security/transport.md#move-a-running-cluster-to-tls));
  - or, if something else protects the port, such as a service mesh or a network of
    its own, set `raft.allowInsecure: true` (`RAFT_ALLOW_INSECURE=true`), which says
    that plaintext is meant.

  A Go program gets the error from `config.Config.Validate`, as a `*config.ValueError`
  with the key `raft.allowInsecure`
  ([#783](https://github.com/osvaldoandrade/codeq/issues/783)).
- In a rolling upgrade of a cluster that has neither certificates nor the setting, the
  first node that gets v0.9.0 does not start: it ends at once with the error above,
  and whatever starts it again gets the same. The nodes that still run v0.8.0 go on. A
  cluster of three keeps its majority and serves with two nodes, and nothing was
  written to the data directory of the third. Give that node the setting or the
  certificates and start it again, or start v0.8.0 on it again; then change the other
  nodes before you go on
  ([#783](https://github.com/osvaldoandrade/codeq/issues/783)).
- The Helm chart refuses to install or upgrade a cluster (`replicaCount` 3 or 5) whose
  values have neither `tls.raft.mode` nor `config.raft.allowInsecure: true`. Its nodes
  listen on port 7000 of their pods, which every pod can reach. `helm upgrade` fails
  with a message that names both values, and changes nothing, so a cluster that was
  installed with the chart of v0.8.0 goes on as it is. Add one of the two to your
  values and upgrade again;
  [TLS in the README of the chart](https://github.com/osvaldoandrade/codeq/blob/main/helm/codeq/README.md#tls)
  has both. The chart sees neither `RAFT_ALLOW_INSECURE` nor `TLS_RAFT_MODE` in
  `extraEnv`: put them into the values. A release that keeps the chart of v0.8.0 and
  only changes `image.tag` has no such check: its first new pod stays in
  `CrashLoopBackOff`, with the error in its log, while the others serve.
  `values-raft.yaml` and the values that `codeq install` writes for the sizes `medium`
  and `large` now set `config.raft.allowInsecure: true`, with a comment that says what
  has to protect the port then. A single node is not concerned
  ([#783](https://github.com/osvaldoandrade/codeq/issues/783)).
- The server no longer logs `codeq_raft_plaintext`. Whatever watched the log for it has
  nothing to find in v0.9.0
  ([#783](https://github.com/osvaldoandrade/codeq/issues/783)).

### What the next release will change

- From v1.0.0 the body of a result callback no longer has the fields `taskId`,
  `eventType`, `status` and `completedAt`. From v0.9.0 on it is an event, which has
  the same in `task.id`, `task.command`, `task.status` and `occurredAt`. v0.9.0 sends
  both, so change your receivers once the cluster runs v0.9.0. `result`, `error` and
  `artifacts` stay where they are
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- v1.0.0 removes the names of the Go clients that this release marks as deprecated:
  `Connect`, `Session` and `ErrDraining` of `pkg/producerclient`, and `Abandon`,
  `ErrDraining`, `Config.IdleBackoff` and `Task.LeaseUntil` of `pkg/workerclient`. **Replace
  `Connect` and `Session` before you upgrade your servers to v1.0.0:** a session opens the
  stream by its old name, which v1.0.0 does not serve. A server of this release logs the
  warning `codeq_deprecated_stream` for a tenant that still does so. The comment on each
  name says what takes its place
  ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- v1.0.0 removes the old names of the gRPC streams, `workerpb.WorkerStream` and
  `producerpb.ProducerStream`, and the Go packages `pkg/api/workerpb` and
  `pkg/api/producerpb`. Before you upgrade to it, build the programs that use
  `pkg/workerclient` or `pkg/producerclient` with v0.9.0 or later, and generate every other
  client from the `.proto` files of v1. Go tools report an import of the two packages as
  deprecated. A server of v0.9.0 says which clients are left: it logs the warning
  `codeq_deprecated_stream` once per start for each tenant with a client that uses an old
  name
  ([how to change a client](https://github.com/osvaldoandrade/codeq/blob/main/docs/streams.md#from-the-names-before-v090),
  [#796](https://github.com/osvaldoandrade/codeq/issues/796)).
- v1.0.0 does not start with `raft.topicCatalogProtocol` or
  `raft.scheduleCatalogProtocol`, as a key or as a variable. Since v0.7.0 the cluster
  version turns topics and schedules on by itself. Delete both settings once
  `clusterVersion` on `GET /version` is 1 or above; `codeq-server --validate` names the
  ones you have. v0.7.0 announced that v0.8.0 ignores them, but v0.8.0 and this release
  still obey them
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
- The Go packages lose in v1.0.0 the names that belong to what it removes:
  `ContentBase64` and `ContentType` of `domain.ArtifactIn`, `LocalArtifactsDir` of
  `config.Config`, `TopicCatalogProtocol` and `ScheduleCatalogProtocol` of
  `config.RaftConfig`, and `config.DefaultIdentityServiceURL`. A program that uses one of
  them does not build with v1.0.0
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
- The Helm chart of v1.0.0 refuses the value `config.localArtifactsDir`, and it mounts no
  volume for artifacts. Delete the value from your own values before you upgrade to it, and
  do not upgrade with `--reuse-values`, which brings it back. If you installed the cluster
  with `persistence.artifacts.enabled: true`, leave that as it is: Kubernetes lets no
  upgrade take the volume away
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
- From v1.0.0 the server has no identity service built in. Today a configuration that
  names none takes the keys for the tokens of producers from `http://api.codecompany.ai`,
  and so does the Helm chart. The server says so when it starts:
  `identityServiceUrl is the built-in default`. If yours says that, and you have not named
  another `producerAuthProvider`, set `identityServiceUrl`, or `identityJwksUrl` together
  with `identityIssuer`, before you upgrade
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
- From v1.0.0 a result no longer takes the content of a file: an entry of `artifacts`
  with `contentBase64` gets `400 invalid_request`. Today the server writes the content to
  the disk of the node that takes the result, and it has no route to read it back. Before
  you upgrade, let your workers put files into a storage of your own and send the `url` of
  each one with the result. That works with this release too and stays as it is. v1.0.0
  does not start with `localArtifactsDir` (`LOCAL_ARTIFACTS_DIR`) either, and it does not
  delete what is in that directory
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
- v1.0.0 no longer finds a task by an idempotency key that v0.5.15 or an older release
  has stored. A create that repeats such a key makes a new task then. This matters only
  if a task from that time is still in the store, because a key lasts as long as its
  task
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
- Two settings have no effect, and v1.0.0 does not start with them:
  `allowedClockSkewSeconds` (`ALLOWED_CLOCK_SKEW_SECONDS`) and `identityServiceApiKey`
  (`IDENTITY_SERVICE_API_KEY`, and `secrets.identityServiceApiKey` in the values of the Helm
  chart). A token is valid until its `exp` and not longer, whatever the first one says.
  Delete both from your configuration before you upgrade to v1.0.0
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
- The Go package `pkg/domain` loses in v1.0.0 what only the server itself could use:
  `WithConcurrency`, `WithMaxDeferrals`, `WithTaskExpiry`, `WithTaskMetadata`,
  `WithTaskTraceContext`, `RequestedConcurrency`, `RequestedMaxDeferrals`,
  `RequestedTaskExpiry`, `RequestedTaskMetadata` and `TaskTraceContext`. The constants
  `CmdGenerateMaster` and `CmdGenerateCreative` go too: write the name of the command in
  their place. `config.Config` loses the fields of the two settings above, and
  `jwks.Config` loses `ClockSkew`, which has no effect
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).

## 1.0.0-rc.1

### What breaks in this release

- The event that the server posts to the `webhook` of a task (`taskEnded` in the OpenAPI
  document) no longer has the fields `taskId`, `eventType`, `status` and `completedAt`.
  This concerns you if a receiver of yours reads one of them at the top of the body, as
  every receiver written for v0.8 or an older release does. Let it read `task.id`,
  `task.command`, `task.status` and `occurredAt` instead, and do so before you upgrade:
  v0.9.0 sends both. `result`, `error` and `artifacts` stay where they are
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- An event is made when its task ends, and every attempt sends it as it was made. So a
  receiver gets events with the four old fields and without them during the upgrade, and
  afterwards the old ones that were still on their way, for a day by default. One that was
  given up on v0.9.0 has them too when an administrator has it sent again. A receiver that
  reads the new fields understands all of them
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- The names of the Go clients that v0.9.0 deprecated are gone, so a program that uses one
  does not compile with this release. Build it with v0.9.0 before: tools such as
  `staticcheck` name each place there. What to write instead
  ([#795](https://github.com/osvaldoandrade/codeq/issues/795)):
  - For `Connect` and `Session` of `pkg/producerclient`, call `Produce` and `ProduceBatch`
    on the `Client`, which connects by itself. Its `ProduceBatch` returns an error when one
    of the creates has failed, where that of a session had it in the results alone.
  - For `Abandon()` of `pkg/workerclient`, return `Defer(0, "")`.
  - Delete what compares an error with `ErrDraining` of one of the clients: `Run` and the
    `Client` go on at another node by themselves.
  - Delete `Config.IdleBackoff` and what reads `Task.LeaseUntil` of `pkg/workerclient`: the
    client chooses its pauses and renews the leases itself.
- The gRPC streams are gone under the names that they had before v0.9.0,
  `workerpb.WorkerStream` and `producerpb.ProducerStream`. A worker that opens a stream by
  one of them gets the status `UNIMPLEMENTED` and no tasks, and a producer cannot create
  any. Look for the warning `codeq_deprecated_stream` in the log of v0.9.0 before you
  upgrade: it comes once per start for each tenant that has such a client. These have one
  ([#796](https://github.com/osvaldoandrade/codeq/issues/796)):
  - A program that was built with `pkg/workerclient` or `pkg/producerclient` of v0.8.0 or
    older. Build it with v0.9.0 or later.
  - A program that was built with those of v0.9.0 and calls `Connect` of
    `pkg/producerclient`. Call `Produce` on the `Client` instead.
  - A client that was generated from `workerpb.proto` or `producerpb.proto`. Generate it
    from the files in
    [`api/proto`](https://github.com/osvaldoandrade/codeq/tree/main/api/proto), and change
    [what is different](https://github.com/osvaldoandrade/codeq/blob/main/docs/streams.md#from-the-names-before-v090).

  The Go packages `pkg/api/workerpb` and `pkg/api/producerpb` are gone as well. Import
  `pkg/api/codeq/worker/v1` and `pkg/api/codeq/producer/v1`.
- `raft.topicCatalogProtocol` and `raft.scheduleCatalogProtocol`
  (`RAFT_TOPIC_CATALOG_PROTOCOL`, `RAFT_SCHEDULE_CATALOG_PROTOCOL`) are gone, and the
  server does not start with one of them. The cluster version turns topics and schedules on
  by itself. Before you upgrade, look at `clusterVersion` on `GET /version` of your nodes.
  At 1 or above, delete the settings. At 0, topics and schedules work only because of the
  settings and answer `503 feature_unavailable` without them, so find out first [why the
  version does not
  rise](https://github.com/osvaldoandrade/codeq/blob/main/docs/upgrading.md#when-the-version-does-not-rise).
  `codeq-server --validate` of the new release names the settings that you have. A node
  without Raft never needed them
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
- In Go, `config.RaftConfig` no longer has `TopicCatalogProtocol` and
  `ScheduleCatalogProtocol`
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
- The Go package `pkg/domain` has lost what only the server itself could use. A program that
  names one of these does not compile with this release
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)):
  - `WithConcurrency`, `WithMaxDeferrals`, `WithTaskExpiry`, `WithTaskMetadata`,
    `WithTaskTraceContext`, `RequestedConcurrency`, `RequestedMaxDeferrals`,
    `RequestedTaskExpiry`, `RequestedTaskMetadata` and `TaskTraceContext`. They had no
    effect outside the server. Delete the call, and set the field of
    `producerclient.CreateRequest` that has the same purpose.
  - The constants `CmdGenerateMaster` and `CmdGenerateCreative`. Write `"GENERATE_MASTER"`
    and `"GENERATE_CREATIVE"` in their place. The queues with these names are like any
    other, and nothing changes for them.
- The server has no identity service built in. Up to v0.9.0 a configuration that named none
  took the keys for the tokens of producers from `http://api.codecompany.ai`, and so did
  the Helm chart. Now the server does not start with such a configuration: it says
  `identityServiceUrl is required` before it opens its store, and the chart refuses it
  before Helm changes anything. This concerns you if v0.9.0 logs
  `identityServiceUrl is the built-in default` when it starts and you have not named
  another `producerAuthProvider`, such as `static`. Set `identityServiceUrl`, or
  `identityJwksUrl` and `identityIssuer`, to your identity provider. With
  `identityJwksUrl` alone the issuer still came from the built-in service, so set both. If
  your tokens do come from `http://api.codecompany.ai`, name it, and nothing changes
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
- In Go, the constant `config.DefaultIdentityServiceURL` is gone. A program that installs a
  validator of its own with `server.WithProducerValidator` needs no identity settings, as
  before
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
- A result no longer takes the content of a file. An entry of `artifacts` with
  `contentBase64` gets `400 invalid_request` from `POST /v1/codeq/tasks/{id}/result`, and
  `POST /v1/codeq/tasks/batch/results` refuses that item and takes the others. The worker
  keeps the task and can send the result again. This concerns you if one of your workers
  sends that field. Before you upgrade, let it put the file into a storage of your own and
  send the `url` of the file instead, which v0.9.0 takes too. An entry with a `url` and
  its `name` works as before, and `contentType`, which the server never used, is ignored
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
- The server does not start with `localArtifactsDir` (`LOCAL_ARTIFACTS_DIR`), whatever its
  value. You can have it without having chosen it: up to v0.9.0 the Compose files and what
  `codeq install --target docker` writes had the variable. Delete it when you upgrade, not
  before: v0.9.0 still stores files there. `codeq-server --validate` of v1.0.0 names the
  place. The server deletes nothing in that directory. A result from before keeps its
  `file://` URLs, and each file stays on the node that took the result
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
- The Helm chart has no value `config.localArtifactsDir` and mounts no volume for
  artifacts. It refuses values that have the first, which is what `helm upgrade
  --reuse-values` makes of a release of an older chart: give your own values with `-f`. If
  you have set `persistence.artifacts.enabled`, the claims stay and nothing uses them. In a
  cluster, which `codeq install --size medium` and `large` made with it, leave it and its
  size in your values, because Kubernetes lets no upgrade take a volume away from the nodes
  ([how to get rid of it](https://github.com/osvaldoandrade/codeq/blob/main/helm/codeq/README.md#volumes-for-artifacts),
  [#799](https://github.com/osvaldoandrade/codeq/issues/799)).
- In Go, `domain.ArtifactIn` has no `ContentBase64` and no `ContentType`, and
  `config.Config` no `LocalArtifactsDir`. A program that names one of them does not
  compile: delete what uses it
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
- The server no longer finds a task by an idempotency key that v0.5.15 or an older release
  has stored: a create that repeats such a key makes a new task. This concerns you only if
  tasks from before your upgrade to v0.6.0 are still in the store, which you see by their
  `createdAt`, and a producer still repeats their creates. A key goes with its task, and a
  finished task goes after 24 hours or the `retentionSeconds` of its topic. So these are
  tasks that still wait, and dead letters. Let them finish or delete them before you
  upgrade. Keys that v0.6.0 or a later release has stored work as before
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
- The server does not start with `allowedClockSkewSeconds` (`ALLOWED_CLOCK_SKEW_SECONDS`)
  or `identityServiceApiKey` (`IDENTITY_SERVICE_API_KEY`), whatever their value. Neither had
  an effect, so nothing changes without them: a token is valid until its `exp` and not
  longer. Delete both before you upgrade; `codeq-server --validate` of v1.0.0 names the
  places. Look into the Secret too that `secrets.existingSecret` of the Helm chart names, if
  you have one. A `clockSkew` inside `producerAuthConfig` or `workerAuthConfig` is ignored,
  as before, and does not stop the server
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
- The Helm chart has no value `config.allowedClockSkewSeconds` and no
  `secrets.identityServiceApiKey`. It refuses values that have one of them, or another value
  that v1.0.0 has removed, and names all that are there. You can have the first one without
  having chosen it: the charts up to v0.9.0 had it, so it is in a copy of their
  `values.yaml`, and `helm upgrade --reuse-values` brings it back. Delete it from your
  values, and give them with `-f`
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
- In Go, `config.Config` has no `AllowedClockSkewSeconds` and no `IdentityServiceApiKey`,
  and `jwks.Config` no `ClockSkew`. A program that names one of them does not compile:
  delete what sets it
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
