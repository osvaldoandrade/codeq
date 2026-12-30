# Changelog

What changed in each release of codeQ, newest first, in the layout of
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

The sections are built at release time from the fragments that pull requests
add to [`changelog.d/`](changelog.d/README.md). A pull request adds a fragment
and leaves this file alone.

## [1.0.0-rc.2] - 2026-12-30

This candidate takes the place of v1.0.0-rc.1. It carries nothing for an earlier
release: no reader of older data, no cluster version, no setting, flag or chart value
that only an earlier release had, and no promise about what a later release keeps
([ADR 0029](https://github.com/osvaldoandrade/codeq/blob/main/docs/adr/0029-a-release-stands-alone.md)).

It opens no data directory of v0.9.0 or of v1.0.0-rc.1: install it with an empty one.
Its nodes form no cluster with a node of another data format.

1.0.0 follows when
[the checklist](https://github.com/osvaldoandrade/codeq/blob/main/docs/release-1.0-checklist.md)
is met. One of its points is open: a consumer with its own programs runs on a
candidate.

### Changed

- The scopes of a token decide whether it works on tasks, and `eventTypes` only
  restricts the commands it may claim. A token that names a worker scope
  (`codeq:claim`, `codeq:heartbeat`, `codeq:abandon`, `codeq:nack` or
  `codeq:result`) and has no claim `eventTypes` was refused on the worker routes
  and on the worker stream. It now works on every command of its tenant that is
  not reserved, and names the commands in each claim, as a token with `*` does. If
  you relied on that refusal, give such tokens an `eventTypes` list, or take the
  worker scope away from them. A token with `eventTypes` claims what its list
  allows, as before, and a reserved `cf-` command still takes a token whose
  `eventTypes` name it. What `codeq:admin` and the role `ADMIN` stand for does not
  count as a worker scope
  ([scopes](https://github.com/osvaldoandrade/codeq/blob/main/docs/security/scopes.md#working-on-tasks),
  [#1025](https://github.com/osvaldoandrade/codeq/issues/1025)).
- A token whose `eventTypes` name no command is refused as before, whatever its
  scopes: an empty list, a list of blank entries, or a claim that is no list, such
  as a string or `null`. Leave the claim out of a token that is to claim every
  command. The message of the `403` is
  `the eventTypes of the token name no command`, and a token without the claim
  that names no worker scope gets `the token has no worker scope`. No answer says
  `the token has no eventTypes` any more
  ([#1025](https://github.com/osvaldoandrade/codeq/issues/1025)).
- `GET /v1/codeq/whoami` leaves `eventTypes` out for a token without that claim,
  and answers a list, also an empty one, for a token that has it. Until now it
  answered `[]` for both. `adminclient.Identity.EventTypes` is `nil` for a token
  without the claim. A provider written against `pkg/auth` returns `nil` in
  `Claims.EventTypes` only for a token that has no such list: `nil` and an empty
  list are different tokens now. The static provider does so for a configuration
  without the key `eventTypes`
  ([#1025](https://github.com/osvaldoandrade/codeq/issues/1025)).

### Removed

- codeQ no longer promises that a later release keeps what an earlier one had.
  `docs/compatibility.md` and `UPGRADING.md` are gone, and no release announces
  a change one release ahead. Before you install a release, read its section in
  the [changelog](https://github.com/osvaldoandrade/codeq/blob/main/CHANGELOG.md):
  the entries under "Breaking changes" and "Removed" say what a client, a
  program or a configuration has to change
  ([ADR 0029](https://github.com/osvaldoandrade/codeq/blob/main/docs/adr/0029-a-release-stands-alone.md),
  [#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- The build compares nothing with the last release: `make api-check`,
  `make go-api-check` and `make proto-breaking` are gone, with their steps in
  CI. A changelog fragment has one of the categories `security`, `breaking`,
  `added`, `changed`, `removed` and `fixed`, and `make changelog-check` refuses
  the categories `deprecated` and `upcoming`
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- The Helm chart installs and upgrades releases of this chart only. It no longer moves a
  release of the chart of v0.7.0, which was a Deployment, and the section of its README
  about that is gone. Install this chart as a new release
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- The value `persistence.artifacts` is gone, and the chart makes no volume for artifacts.
  Kubernetes refuses an upgrade of a cluster whose StatefulSet has that volume, so such a
  cluster stays on the chart that installed it. The claims `codeq-artifacts` and
  `artifacts-<pod>` are yours to delete
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- The chart no longer names the values that earlier charts had. `raft.bootstrap`,
  `raft.restored`, `autoscaling` and `secrets.identityServiceApiKey` are ignored, as Helm
  ignores any value that a chart does not use. A setting under `config` that the server
  does not know, such as `config.allowProducerAsWorker`, `config.localArtifactsDir` or
  `config.subscriptionMinIntervalSeconds`, goes into its configuration file, and the
  server does not start with it: the pod is not ready, and its log names the key. The
  chart also says nothing any more about values that `helm upgrade --reuse-values` took
  from an older chart. Give your own values with `-f`, and check them with
  `helm template` and `codeq-server --validate` before you install
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- The Go clients no longer work around a server of an earlier release. `pkg/workerclient`
  with a `BatchSize` over HTTP asks for a batch and for nothing else: it does not ask for
  a single task after an empty answer. `adminclient.Client.ListQueues` returns what the
  server sent, without `feature_unavailable` for a server that cannot list its queues.
  The error for a stream address behind which no stream of codeQ is says
  `is not the worker stream of a codeQ server`, without a release in it. Run the clients
  of this release against servers of this release
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- The cluster version is gone. Every feature works from the first request to a
  cluster: no route answers `503` `feature_unavailable` because a node may run an
  earlier release, and nothing is kept back until every node runs this one. A
  cluster does not run builds of two data formats, so there is nothing to wait for
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- `raft.maxClusterVersion` and `RAFT_MAX_CLUSTER_VERSION` are gone. The server does
  not start with the setting in its file; delete it. There is no way back to an
  earlier release with the same data directory
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- `GET /version` no longer returns `clusterVersion`, `minClusterVersion`,
  `maxClusterVersion` and `pinnedClusterVersion`. It returns `dataFormatVersion`,
  the format of the data that the build reads and writes, and `formed`, which is
  true once the cluster has its ID. `adminclient.ServerVersion` has
  `DataFormatVersion` and `Formed` in place of the four fields, and the web console
  shows the data format. A program that read `clusterVersion` to see whether a
  feature is on needs no check any more
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- A new cluster gets its ID once its leader has heard from every member, as before.
  Until then `POST /v1/codeq/admin/cluster/backup`, `GET` and
  `POST /v1/codeq/admin/cluster/members`, `DELETE /v1/codeq/admin/cluster/members/{id}`
  without `force` and `POST /v1/codeq/admin/cluster/transfer` answer `503`
  `feature_unavailable` with `the cluster has no ID yet`. The leader logs
  `the cluster cannot get its record yet` with what it waits for
  ([the ID of the cluster](https://github.com/osvaldoandrade/codeq/blob/main/docs/cluster-operations.md#the-id-of-the-cluster),
  [#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- The manifest of a backup has no `clusterVersion`
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- The server no longer warns about a schedule whose command the rule for command
  names refuses (`codeq_schedule_old_command`), and reads no task, schedule,
  topic, idempotency key or queue entry in a form that only an earlier release
  wrote ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- `make test-upgrade` and the job `upgrade` of CI are gone, with the scenarios that
  ran two releases in one cluster
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- `codeq worker start` has no `--wait-seconds` any more. The flag did nothing and gave a
  warning; now it is an unknown flag and the command fails. Delete it from your scripts
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- `codeq task create` sends a negative `--delay-seconds` or `--max-attempts` as it is,
  where it sent none before. The server refuses a negative delay with
  `400 invalid_request`. Leave the flag out when you mean none
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- The command line has no advice for a server of another release any more. A `404` with
  `no such route` is printed as the server sent it, without the line that said that the
  server is older than the command
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- A data directory carries one number, the format of its data, and a build opens a
  directory with its own number only. This release has data format 3. It does not
  open a data directory of v1.0.0-rc.1 or of an earlier release, and those releases
  do not open one of this release: the server stops at its start and says
  `has data format 1 … and this build reads and writes data format 3 only`. Nothing
  is converted, and the refused directory keeps its files as they were. Let the old installation finish its tasks, install this release with
  empty data directories, and create the topics and the schedules again. A release
  with the same data format takes the directories over, node after node as for a
  restart. `GET /version` shows the number as `dataFormatVersion`
  ([Moving to another release](https://github.com/osvaldoandrade/codeq/blob/main/docs/upgrading.md),
  [#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- A store that holds data and has no marker is refused as well
  (`holds data and no marker that names its data format`). An earlier release
  adopted such a directory
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- A backup is restored by a build with the data format of the backup.
  `codeq-server restore` refuses any other one
  (`the backup holds data format 1 … and this build reads and writes data format 3 only`),
  and `codeq admin backup` prints `data format` in place of `cluster version`. Restore
  a backup of an earlier release with that release
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- The nodes of a cluster run builds with the same data format. Every connection
  between two nodes for Raft begins with the number, and a node ends a connection
  that names another number or none: a build of another data format, v1.0.0-rc.1
  and every earlier release among them, exchanges nothing with a node of this
  release, and both log `codeq_raft_data_format_refused` once for each peer.
  `codeq cluster add` refuses a node with another data format
  (`its build reads and writes data format …`), and a node that is to join a
  cluster of another format stops at its start
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- `install.sh` and the npm package read the `SHA256SUMS.txt` of a release in one form,
  `<checksum>  <name>`. The form of the releases up to v0.6.0, with `dist/` before the
  name, is malformed now, so these two no longer install such a release
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- `POST /v1/codeq/tasks/{id}/result` and `POST /v1/codeq/tasks/batch/results` no longer
  refuse an artifact with `contentBase64`. The server does not know the field any more and
  ignores it as any other that it does not know, so an artifact without a `url` is left
  out of the result without a word. A worker that still sends the content of a file has to
  store the file itself and send its `url`
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- The `.proto` files of the streams no longer reserve the field numbers of the packages
  `workerpb` and `producerpb`, which earlier releases had. Nothing changes for a client
  that is generated from the files of this release
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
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

### Fixed

- `codeq auth login` sends the API key of the identity service in the header `X-API-Key`,
  and the URLs of the login and of the token exchange have no query. The key was in the
  query of both, as `?key=`. Tikti refuses a request with `key` in its query, whatever its
  headers say, so a login without `--login-url` and `--exchange-url` failed with `401`,
  "Invalid or missing API key". A key in a URL also ends up in access logs
  ([#1028](https://github.com/osvaldoandrade/codeq/issues/1028)).
- A profile keeps the URLs of its login and of its exchange, and one that was saved with
  the key in them still sends it there. `codeq auth show` prints such a profile with
  `?key={{apiKey}}` in `Login URL` or `Exchange URL`. Set it up again with
  `codeq auth login --login-url '{{iamBaseUrl}}/signInWithPassword' --header 'X-API-Key: {{apiKey}}' --exchange-url '{{iamBaseUrl}}/token/exchange' --exchange-header 'X-API-Key: {{apiKey}}'`,
  which logs in and keeps these settings
  ([#1028](https://github.com/osvaldoandrade/codeq/issues/1028)).
- The value of a header of `--header` and `--exchange-header` takes `{{apiKey}}` and
  `{{iamBaseUrl}}`, as a URL does, and the one of `--header` takes `{{email}}` and
  `{{password}}` too. A profile for another identity service has the key where that
  service wants it: a request to a URL of `--login-url` or `--exchange-url` has the key
  where its URL, a header or the body names it, and nowhere else. `codeq auth show` prints
  the headers of the two requests, as `Login Headers` and `Exchange Headers`, with `****`
  for a value that somebody has put in one
  ([#1028](https://github.com/osvaldoandrade/codeq/issues/1028)).

## [1.0.0-rc.1] - 2026-12-29

This is the first candidate of 1.0.0. It has what 1.0.0 will have: everything that
v0.9.0 announced is removed, and
[the compatibility policy](https://github.com/osvaldoandrade/codeq/blob/v1.0.0-rc.1/docs/compatibility.md)
says what every release of 1.x keeps. From here on a candidate changes no contract any
more, and gets repairs only.

Upgrade to it from v0.9.0, one node after the other, as to 1.0.0 itself. A candidate of
1.0.0 closes its cluster version, so a cluster that runs on this one goes on to the next
candidate and to 1.0.0 in the same way.

1.0.0 follows when
[the checklist](https://github.com/osvaldoandrade/codeq/blob/main/docs/release-1.0-checklist.md)
is met. Two of its points take time and other people: a consumer with its own programs
runs on a candidate, and a candidate has run for two weeks without a change to a
contract.

### Added

- [Compatibility](https://github.com/osvaldoandrade/codeq/blob/v1.0.0-rc.1/docs/compatibility.md)
  says what every release of 1.x keeps: the HTTP API, the gRPC streams, callbacks, the Go
  packages, settings, the command line, metrics and the way to upgrade. It also says what a
  release may add, what is no promise, and how something goes away: only a major release
  removes it, and a release before that has deprecated it
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
- [examples/fanout](https://github.com/osvaldoandrade/codeq/blob/main/examples/fanout/main.go)
  is a program that creates a topic with two subscriptions, publishes an order to
  it and runs a worker for each copy, with the Go clients
  ([#801](https://github.com/osvaldoandrade/codeq/issues/801)).
- The fault-injection scenarios publish to topics with subscriptions now, while
  nodes are killed, paused and cut off, and two new scenarios take the leader away
  while messages are published and subscriptions change, with one shard and with
  three. The checker holds a publish to what
  [subscriptions](https://github.com/osvaldoandrade/codeq/blob/main/docs/subscriptions.md)
  promise: one task for each subscription on every node, the first answer again for
  a repeat, and nothing for a subscription that came later.
  [Resilience](https://github.com/osvaldoandrade/codeq/blob/main/docs/resilience.md#messages-to-topics)
  describes the new invariant and names what is still not covered
  ([#999](https://github.com/osvaldoandrade/codeq/issues/999)).

### Changed

- The throughput in the
  [README](https://github.com/osvaldoandrade/codeq/blob/main/README.md#deployment-modes-and-measured-throughput)
  and in
  [Performance](https://github.com/osvaldoandrade/codeq/blob/main/docs/performance.md#a-cluster-with-and-without-the-syncs)
  is that of v0.9.0, measured again on runners with three kinds of processors. The
  figures 76,639, "9-10k", 83k and 23k tasks per second are gone: the workers of those
  benchmarks sent completions that the server refused, so none of their tasks was
  completed ([#801](https://github.com/osvaldoandrade/codeq/issues/801)).
- The [wiki](https://github.com/osvaldoandrade/codeq/wiki) describes v0.9.0. It says
  how codeQ works and links to the documents of the repository, which it repeated
  before. The list of what was wrong there, `docs/wiki-review.md`, is gone with the
  mistakes ([#801](https://github.com/osvaldoandrade/codeq/issues/801)).
- On a server with several shards a message with a `messageId` of yours now needs one
  node that leads every shard, where it needed the first shard and those of its
  subscriptions: a task of an earlier publish can be on any of them. Until the nodes
  have brought the leaders together, which they do by themselves, the answer is
  `503 leader_unavailable` as before, and nothing is stored
  ([#1005](https://github.com/osvaldoandrade/codeq/issues/1005)).
- A publish answers `409 task_id_conflict` when more than 1,024 other task IDs on a
  shard begin with its `messageId` and a colon. Do not make the ID of one message the
  beginning of the IDs of thousands of others
  ([subscriptions](https://github.com/osvaldoandrade/codeq/blob/main/docs/subscriptions.md#repeating-a-publish),
  [#1005](https://github.com/osvaldoandrade/codeq/issues/1005)).

### Removed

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
    [what is different](https://github.com/osvaldoandrade/codeq/blob/v1.0.0-rc.1/docs/streams.md#from-the-names-before-v090).

  The Go packages `pkg/api/workerpb` and `pkg/api/producerpb` are gone as well. Import
  `pkg/api/codeq/worker/v1` and `pkg/api/codeq/producer/v1`.
- `raft.topicCatalogProtocol` and `raft.scheduleCatalogProtocol`
  (`RAFT_TOPIC_CATALOG_PROTOCOL`, `RAFT_SCHEDULE_CATALOG_PROTOCOL`) are gone, and the
  server does not start with one of them. The cluster version turns topics and schedules on
  by itself. Before you upgrade, look at `clusterVersion` on `GET /version` of your nodes.
  At 1 or above, delete the settings. At 0, topics and schedules work only because of the
  settings and answer `503 feature_unavailable` without them, so find out first [why the
  version does not
  rise](https://github.com/osvaldoandrade/codeq/blob/v1.0.0-rc.1/docs/upgrading.md#when-the-version-does-not-rise).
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
  ([how to get rid of it](https://github.com/osvaldoandrade/codeq/blob/v1.0.0-rc.1/helm/codeq/README.md#volumes-for-artifacts),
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

### Fixed

- A publish that is repeated knows its message whatever has become of the
  subscriptions. In v0.9.0 the answer to a repeat lacked the task of a subscription
  that was deleted since, and when every subscription that got the message was
  deleted, the repeat was a new message: it was answered with no task, or stored
  again for subscriptions that had come after the first publish. Now the server
  finds the tasks of a message by their IDs. Nothing is stored differently, so the
  repair takes effect as soon as a node with it leads
  ([#1005](https://github.com/osvaldoandrade/codeq/issues/1005)).

## [0.9.0] - 2026-12-29

### Breaking changes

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
  [docs/worker-subscriptions.md](https://github.com/osvaldoandrade/codeq/blob/v1.0.0-rc.1/docs/worker-subscriptions.md)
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
  [version 4](https://github.com/osvaldoandrade/codeq/blob/v1.0.0-rc.1/docs/upgrading.md#the-cluster-version),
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
  ([the whole list](https://github.com/osvaldoandrade/codeq/blob/v1.0.0-rc.1/docs/streams.md#from-the-names-before-v090),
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

### Added

- A topic can have subscriptions, so that several consumers get every message. Each
  subscription is a queue of its own with the command `<topic>:<name>`, a policy and,
  if you want, a filter on the metadata of a message. Manage them under
  `/v1/codeq/admin/topics/{topic}/subscriptions`, with the scope
  `codeq:topics:manage`. `codeq:queues:read` is enough to read and to list them, in
  pages as the topics are listed. Workers claim their queues like any other, with a
  grant that names them ([#791](https://github.com/osvaldoandrade/codeq/issues/791)).
- A subscription with waiting tasks is only deleted with `purge=true`, which deletes
  the tasks too. That needs the scope `codeq:queues:manage` as well, as the purge of a
  queue does. The audit trail has the changes of subscriptions under
  `subscription.upsert` and `subscription.delete`
  ([#791](https://github.com/osvaldoandrade/codeq/issues/791)).
- `POST /v1/codeq/topics/{topic}/publish` stores a message as one task for each
  subscription whose filter accepts it. Repeating it with the same `messageId` stores
  nothing twice. `Publish` does the same on the stream `codeq.producer.v1`.
  `POST /v1/codeq/tasks` creates one task as before, whether the topic of that name has
  subscriptions or not ([#791](https://github.com/osvaldoandrade/codeq/issues/791)).
- A message can have a `concurrencyKey`, which all of its tasks get. With
  `"ordered": true` in the policy of a subscription, its workers get the messages of a
  key one at a time and in the order in which you published them. A server with more
  than one shard refuses a message with a key
  ([#791](https://github.com/osvaldoandrade/codeq/issues/791)).
- A publish can answer `503 publish_incomplete`, a new error code: some subscriptions
  have the message and others may not. Publish it again with the `messageId` of the
  answer, and the missing ones get it. This can only happen on a server with several
  shards, or to a message whose tasks have more than 16 MiB of payload together
  ([#791](https://github.com/osvaldoandrade/codeq/issues/791)).
- In a cluster with several shards a message needs one node that leads the first shard
  and every shard that gets a task of it. The nodes see to that by themselves. If you
  have set `raft.keepLeadersTogether: false`, most messages are refused with
  `503 leader_unavailable`, so remove the setting before you publish to topics
  ([#791](https://github.com/osvaldoandrade/codeq/issues/791)).
- The new metrics `codeq_topic_published_total{topic}` and
  `codeq_topic_fanout_tasks_total{topic}` count the messages and the tasks that they
  became ([#791](https://github.com/osvaldoandrade/codeq/issues/791)).
- All of this turns on at [cluster version
  4](https://github.com/osvaldoandrade/codeq/blob/v1.0.0-rc.1/docs/upgrading.md#the-cluster-version),
  which a cluster reaches by itself after its last node is upgraded. While a node still
  runs a release before v0.9.0, these requests answer `503 feature_unavailable`
  ([#791](https://github.com/osvaldoandrade/codeq/issues/791)).
- The body of a result callback is an event. Its `type` is `task.completed`,
  `task.failed`, `task.dead_lettered`, `task.cancelled` or `task.expired`, so a
  receiver can tell a task that its worker gave up from one whose attempts ran out.
  `task` has the ID, the command, the status, the attempts and the `metadata`.
  The fields of the body before are still there
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- Every callback has the header `X-CodeQ-Event-Id`, which is the same each time the
  event is sent, and `X-CodeQ-Delivery-Attempt`. An event can arrive more than once,
  as before: a receiver now knows a repeat by its ID
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- A task that has not ended by its absolute deadline sends `task.expired`. It was the
  one way to end a task that called no `webhook`. The status in the event is `EXPIRED`,
  which a receiver that knows the other statuses has not seen before
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- `artifacts` is always a list in a callback. It was `null` for a single result without
  artifacts, and an empty list for one of a batch
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- Nothing of a task is kept past its
  [absolute deadline](https://github.com/osvaldoandrade/codeq/blob/main/docs/absolute-expiry.md),
  also not in a callback that waits for its receiver. One that is sent after the
  deadline says `"contentExpired": true` and has no `result`, `error`, `artifacts` or
  `metadata`
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- The OpenAPI document `api/openapi/codeq.v1.yaml` describes the event and its headers
  as the webhook `taskEnded`, so a tool can make the types of a receiver from it
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- The events start at cluster version 4, together with the stored callbacks. Until
  then the body is the one of v0.8. `docs/callbacks.md` describes the event, how to
  check its signature and what a receiver has to do
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- The Go package `pkg/adminclient` is new. It administers a server over HTTP: topics and
  their subscriptions, schedules, queues and their tasks, dead letters, callbacks that have
  not arrived, the audit trail, the members of a cluster, and backups. A list comes one
  page at a time, or as a loop over all pages. The client sends a request again when a node
  does not answer or none leads, unless that could do something twice. `Backup` checks the
  backup while it writes it
  ([Go SDK](https://github.com/osvaldoandrade/codeq/blob/main/README.md#administer-a-server),
  [#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- The Go clients for producers and workers can work over HTTP: give the `Config` the URL of
  the server in `HTTPBaseURL` in place of `Addr`. So they no longer need a server that has
  opened its gRPC streams. Both settings take the nodes of a cluster, separated by commas.
  The client goes on to another node when one stops or does not answer, and to the leader
  when a node names it
  ([Go SDK](https://github.com/osvaldoandrade/codeq/blob/main/README.md#go-sdk),
  [#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- `pkg/producerclient` creates tasks without a session: `Produce` and `ProduceBatch` are
  methods of the `Client`, which connects by itself. While the server does not answer it
  sends a create again, until the context of the call ends. That makes no second task,
  because the client gives an ID to a create that has no ID and no key. `Get`, `Result` and
  `WaitResult` read a task, and `Cancel` withdraws it
  ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- `Publish` of `pkg/producerclient` gives a message to the subscriptions of a topic. The
  client sends it again until each of them has its task, and none gets two. A worker finds
  the message in `Task.MessageID` and `Task.Subscription`
  ([Go SDK](https://github.com/osvaldoandrade/codeq/blob/main/README.md#publish-messages),
  [#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- `pkg/workerclient` keeps the lease of a task while its handler runs, so a handler can
  take as long as it needs. `Config.OnSettled` hears for each task whether the server has
  stored what the handler returned. `Task.ReportProgress` stores the progress of a task,
  `FailedWith` fails one with a result, and `Completed` takes any value that encodes to a
  JSON object ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- `Config.TokenSource` of the Go clients returns a new token when the server refuses the
  one in use ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- `domain.RetryAfter(err)` says whether the request that failed with `err` can succeed
  later, and when. An error of the HTTP API has a `RequestID`, under which the server has
  the request in its log and in the audit trail
  ([errors](https://github.com/osvaldoandrade/codeq/blob/main/docs/errors.md#go),
  [#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- A client of the gRPC streams can send pings (keepalive of HTTP/2) to notice that the
  network to its node is gone: one in 5 seconds at most, while it has a stream. Before,
  the server ended the connection of a client that sent more than one in 5 minutes. The Go
  clients send them by themselves
  ([limits](https://github.com/osvaldoandrade/codeq/blob/main/docs/limits.md#limits-without-a-setting),
  [#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- A worker and a producer can do on their gRPC stream what they can do over HTTP, with the
  names of v1. A worker reports the progress of a task, and gets the last one with the
  task and the time of its claim. The answer to a heartbeat has the new end of the lease.
  A producer cancels a task. A refusal says how long to wait when the reason passes by
  itself
  ([the streams](https://github.com/osvaldoandrade/codeq/blob/main/docs/streams.md),
  [#796](https://github.com/osvaldoandrade/codeq/issues/796)).
- In a Raft cluster a node that leads no shard ends a stream of v1 with the code
  `not_leader`, and names the address at which the leader takes streams: the host of its
  HTTP address, with the port that it says on `GET /version`. If your clients reach the
  nodes in another way, tell each node its address for them with
  `workerStreamAdvertiseAddr` and `producerStreamAdvertiseAddr`
  (`WORKER_STREAM_ADVERTISE_ADDR`, `PRODUCER_STREAM_ADVERTISE_ADDR`). Set the two on a node
  once it runs v0.9.0, and take them out before it goes back: an older server refuses to
  start with a key that it does not know
  ([settings](https://github.com/osvaldoandrade/codeq/blob/main/deploy/config/README.md#streams),
  [#796](https://github.com/osvaldoandrade/codeq/issues/796)).
- The ports of the streams answer the health checks of gRPC and have its reflection, so
  `grpc_health_probe` and `grpcurl` work there. Neither needs a token. The probe of a pod
  has to ask without the name of a service: a stream is `SERVING` only on a node that leads
  a shard ([health](https://github.com/osvaldoandrade/codeq/blob/main/README.md#architecture),
  [#796](https://github.com/osvaldoandrade/codeq/issues/796)).
- `codeq` has a command for every route of an administrator. `codeq queue` lists,
  pauses, resumes and purges queues. `codeq task` and `codeq dlq` list, cancel, requeue
  and delete tasks. `codeq topic` and `codeq schedule` create, change and delete topics,
  their subscriptions and schedules. `codeq callback` lists the callbacks that have not
  arrived and sends them again, `codeq audit list` shows who has changed what, `codeq
  cluster status` which node leads each shard, and `codeq auth whoami` what a token may
  do. The commands that delete tasks, topics, subscriptions or schedules say what will
  be gone and ask first. In a script they need `--yes`.
  [The command line](https://github.com/osvaldoandrade/codeq/blob/main/docs/cli.md)
  describes them all, with the scope that each one needs
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- `codeq apply -f <file>` creates the topics, the subscriptions and the schedules that a
  file describes, or changes them to what it says. It checks the whole file before it
  changes anything, says for each what it did, and stops at the first that the server
  refuses. Running it again changes nothing
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- `-o json`, `-o yaml` and `-o table` choose the output of a command. `json` is the
  answer of the server byte for byte, and a list of several pages is one document.
  Without the flag the commands that v0.8.0 has print what they printed there
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- `codeq task create` has a flag for every field of a task, such as `--task-id`,
  `--idempotency-key`, `--dedup-key`, `--run-at`, `--delay`, `--expires-at`,
  `--max-attempts`, `--max-deferrals` and `--metadata`
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- `codeq topic publish` gives a message to the subscriptions of a topic, and says how many
  of them get it. With `--message-id` you can run it again, and no task is created twice
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- `--base-url` takes the addresses of several nodes, with commas between them. When one
  does not answer, `codeq` asks the next
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- `codeq version --server` shows the version of the server
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- codeQ has a web console at `/console/`, on the port of the API. It shows the queues
  with what holds each of them up, their tasks with payload, error and attempts, the
  dead letters, the callbacks that have not arrived, the schedules, the topics with their
  subscriptions, the audit trail and the members of a cluster. It pauses, resumes and
  purges queues, requeues, cancels and deletes tasks, sends callbacks again, and edits
  schedules, policies and subscriptions. It is part of the binary, loads nothing from
  another server, and works with the token of the person who uses it, so it can do what
  that token may do in the API.
  [docs/console.md](https://github.com/osvaldoandrade/codeq/blob/main/docs/console.md)
  describes it ([#798](https://github.com/osvaldoandrade/codeq/issues/798)).
- The console is off until you set `console.enabled: true` (`CONSOLE_ENABLED`). v0.8.x
  refuses a configuration file with a key it does not know: set it once every node runs
  v0.9.0, and remove it before a node goes back. The environment variable does no harm
  there ([#798](https://github.com/osvaldoandrade/codeq/issues/798)).
- `GET /v1/codeq/whoami` tells what a token says about its holder: the subject, the
  tenant, the scopes, the event types and when it ends. Every valid token may ask, of a
  producer as well as of a worker
  ([#798](https://github.com/osvaldoandrade/codeq/issues/798)).
- The fault-injection scenarios now fill the data volume of a node, kill a node
  while it starts, as its store opens and while a snapshot of the leader comes
  in, change the members of a cluster that is cut in two, run the faults against
  several shards and set the clock of the machine. A soak of two hours, the
  scenarios with five minutes of faults each and every fuzz target run every
  night.
  [Resilience](https://github.com/osvaldoandrade/codeq/blob/main/docs/resilience.md)
  says what each scenario shows, has the report of a run, and names what is not
  covered: a slow disk, clocks that differ between the nodes, and one cluster that
  runs for days
  ([#802](https://github.com/osvaldoandrade/codeq/issues/802)).
- `make fuzz` fuzzes every fuzz target of the module, where it ran three of nine,
  and `make test-chaos-soak` runs the soak
  ([#802](https://github.com/osvaldoandrade/codeq/issues/802)).
- `GET /v1/codeq/admin/topics` lists the topics of the token's tenant in the order
  of their names, each with its policy and its version. It answers up to `limit`
  topics (100 by default, 500 at most) and a `nextCursor` for the next page. It needs
  the scope `codeq:queues:read`, `codeq:topics:manage` or `codeq:admin`. A node of an
  older release answers `404`
  ([#887](https://github.com/osvaldoandrade/codeq/issues/887)).
- `GET /v1/codeq/admin/topics/{topicName}` takes a token with `codeq:queues:read` too,
  where an older release answers `403`. Nothing changes for storing and deleting a
  topic ([#887](https://github.com/osvaldoandrade/codeq/issues/887)).
- `GET /v1/codeq/admin/schedules` takes `limit` and `cursor` too, and then answers one
  page. Without them it answers every schedule, as before. An older release ignored
  both, so a client that already sends a `limit` now has to follow `nextCursor` until
  there is none ([#887](https://github.com/osvaldoandrade/codeq/issues/887)).
- The gauge `codeq_retention_behind_seconds` says for each shard how long ago the oldest
  finished task should have been removed. The alert
  [`CodeqRetentionBehind`](https://github.com/osvaldoandrade/codeq/blob/main/docs/observability.md#codeqretentionbehind)
  tells when a shard has not kept up for an hour
  ([#946](https://github.com/osvaldoandrade/codeq/issues/946)).

### Changed

- The callback to the `webhook` of a task or a schedule is stored by the commit that
  ends the task and sent afterwards. A restart, a crash or a change of the Raft leader
  no longer loses the callbacks that have not arrived: the server delivers them when
  it is back, or the next leader does. A server that is told to stop waits for the
  answers to those on their way, for three seconds at most
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- `GET /v1/codeq/admin/callbacks?state=failed` lists the callbacks that were given
  up after their last attempt, with the reason, and
  `POST /v1/codeq/admin/callbacks/{id}/redeliver` has one sent again.
  `state=pending` lists the ones still on their way. Both routes need the scope
  `codeq:dlq:manage` or `codeq:admin`
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- codeQ sends a callback until the receiver answers `2xx`, for 24 hours at most. It
  used to give up after five attempts, about half a minute after the end of the task.
  `resultWebhookMaxAttempts` is `0` by default now, which sets no limit, and
  `resultWebhookMaxBackoffSeconds` is 1800 instead of 60, so a receiver that is down
  all day gets a callback about 70 times. A value that you have set still counts, also
  one that came with `deploy/config/codeq.example.yml`: delete it to have the new
  default, or set `resultWebhookMaxAttempts` to `5` to keep five attempts
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- The new setting `resultWebhookWindowSeconds` (`RESULT_WEBHOOK_WINDOW_SECONDS`) says
  how long codeQ sends a callback, 86400 seconds by default. v0.8 refuses a
  configuration file with the new key: set it once every node runs v0.9.0, and delete
  it before a node goes back
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- `codeq_webhook_deliveries_total{kind="task_result",outcome="failure"}` counts a
  callback when it is given up, which can be a day after the end of its task, and so
  the alert `CodeqWebhookFailureRate` comes that late. The new alert
  `CodeqCallbacksLate` watches `codeq_callback_oldest_pending_age_seconds` and says
  after 20 minutes that a receiver is down. Load `deploy/observability/alerting-rules.yml`
  again to have it
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- A node delivers at most 256 callbacks at the same time, and at most 64 to one host
  and port. A receiver that does not answer gets one at a time and does not hold
  back the callbacks to others
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- `codeq_callbacks{shard,state}` and `codeq_callback_oldest_pending_age_seconds{shard}`
  show the callbacks a leader has to deliver, and
  `codeq_callback_attempts_total{outcome}` counts the attempts. For a callback that is
  given up, the log has the event `codeq_callback_given_up` with its ID, its task, the
  host of the receiver and the reason, in place of the line `result callback failed`
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- A backup has the callbacks that were pending. A cluster that is restored from it
  sends them, also the ones that have arrived since, with the same event ID
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- All of this starts at cluster version 4, which a Raft cluster reaches by itself
  once every node runs v0.9.0. Until then the callbacks are kept in memory, the two
  routes answer `503 feature_unavailable`, and a node that restarts for the upgrade
  loses the callbacks it has not delivered, as before
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- `LeaseSeconds` of the worker client no longer has to cover the longest task. It is how
  long it takes until another worker gets the tasks of one that is gone. With at least 60
  seconds, and at least 30 more than `shutdown.gracePeriodSeconds` of the server, a node
  that stops does not have to wait for the handlers of the worker: their results go to the
  next leader. If you raised the grace period for long tasks, you can lower it again
  ([how long a stop takes](https://github.com/osvaldoandrade/codeq/blob/main/docs/cluster-operations.md#how-long-a-stop-takes),
  [#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- `codeq install`, the Compose files and the Helm chart open the gRPC streams: workers on
  port 9091 and producers on 9092. The server itself still opens a stream only when it has
  an address for it. With Compose, `CODEQ_WORKER_STREAM_PORT` and
  `CODEQ_PRODUCER_STREAM_PORT` name other ports of the machine. With the chart an upgrade
  adds the ports to your Services, the one of the workers when `config` has
  `workerJwksUrl` or `workerAuthProvider`. A stream without a certificate stays closed
  while HTTP has one, until you name one in `tls.default` or in the block of the stream.
  `config.workerStreamAddr` and `config.producerStreamAddr` open a stream in every case,
  and `""` keeps it closed
  ([streams in the chart](https://github.com/osvaldoandrade/codeq/blob/main/helm/codeq/README.md#streams),
  [#796](https://github.com/osvaldoandrade/codeq/issues/796)).
- `codeq worker start` gives a task back with a delay of 5 seconds. It got the same task
  again at once, hundreds of times in a second
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- `--wait-seconds` of `codeq worker start` does nothing any more, and the command says
  so. The worker waits up to 30 seconds for a task
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- While no node leads the cluster, a command tries again for up to 30 seconds, or 90 when
  it is about many tasks. It failed at once. `codeq task create` gives the task an ID
  before it sends it, unless it has an idempotency key, so that no try makes a second
  one ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- A name that is no command, as in `codeq task lst`, is an error with the exit status
  `1`. It showed the help and ended with `0`
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- Every release, a release candidate too, has passed the long fault-injection tests on
  its own commit. Until now it had passed the CI, which gives them a short time. A
  release that could not wait for them, such as the fix of a security hole, says so in
  the message of its tag
  ([#803](https://github.com/osvaldoandrade/codeq/issues/803)).
- The tags of releases are annotated from this one on. In a clone,
  `git rev-parse v0.9.0` prints the name of the tag object, and
  `git rev-parse 'v0.9.0^{commit}'` that of the commit, which is the one that
  `GET /version` answers with
  ([#803](https://github.com/osvaldoandrade/codeq/issues/803)).
- In a cluster with several shards one node leads all of them again within about 8
  seconds after the leader has failed, not 15. Until then a claim misses the tasks of some
  shards, and most messages to topics are refused
  ([#882](https://github.com/osvaldoandrade/codeq/issues/882)).
- The server and the Go clients give a task or a message without an ID one that begins with
  the time, a UUID of version 7. The IDs used to be random. Tasks that were created one
  after the other lie side by side on the disk now, so workers claim about twice as many
  tasks a second from a backlog that does not fit into memory
  ([figures](https://github.com/osvaldoandrade/codeq/blob/main/docs/performance.md#ids-that-begin-with-the-time)),
  and the server removes finished tasks two to four times as fast. There is nothing to do.
  Tasks that you have keep their IDs, and the gain grows as they go
  ([#986](https://github.com/osvaldoandrade/codeq/issues/986)).
- Everybody who sees an ID can tell from it when the task was created. If your clients make
  up random IDs, let them begin with the time too, or leave them to the server
  ([#986](https://github.com/osvaldoandrade/codeq/issues/986)).

### Deprecated

- Some names of the Go clients are deprecated. Programs that use them still build, and Go
  tools report the use ([#795](https://github.com/osvaldoandrade/codeq/issues/795)):
  - `Connect` and `Session` of `pkg/producerclient`: call `Produce` and `ProduceBatch` on
    the `Client`. Its `ProduceBatch` returns an error when one of the creates has failed,
    where that of a session has it in the results alone.
  - `workerclient.Abandon()`: `Defer(0, "")` does the same.
  - `ErrDraining` of both clients: `Run` and the `Client` go on at another node by
    themselves and never return it.
  - `Config.IdleBackoff` and `Task.LeaseUntil` of `pkg/workerclient`: the client chooses
    its pauses and renews the lease itself. The first has no effect any more.

### Fixed

- `Close` of a `Session` of `pkg/producerclient` ended the whole program with the panic
  "send on closed channel" when a `Produce` was under way. The `Produce` returns an error
  now ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- After `codeq install --execute` in the size `dev` the other commands work: the profile
  has the address and the token of the server that was started. A profile of another
  server stays as it is
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- `--iam-base-url`, `--iam-api-key` and their variables win over the profile, as every
  other setting does ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- `codeq auth login` works with a password that has a quote or a backslash in it, and
  reads the email address and the password from a pipe
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- `codeq init` shows only a part of the stored API key when it asks for one
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).
- The server no longer warns at every start that `identityServiceApiKey` is not set.
  Nothing uses that setting, so nothing is missing without it. Now it warns when the
  setting is there, and when `allowedClockSkewSeconds` is anything but 60: neither of the
  two has an effect ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
- The server removes finished tasks for as long as there are any whose retention is over.
  It used to do so for 10 seconds in every 30, and a shard that finished more than about
  2,000 tasks a second for days kept more and more of them. Claims and results no longer
  wait while it reads those tasks from the disk. How many go in a second
  [depends on the disk](https://github.com/osvaldoandrade/codeq/blob/main/docs/observability.md#what-the-server-removes-by-itself)
  ([#946](https://github.com/osvaldoandrade/codeq/issues/946)).
- A stored schedule can always be paused. A `PUT` that only sets `paused` was refused
  with `422` or `400` when the topic of the schedule, `limits.minScheduleIntervalSeconds`
  or the outbound policy no longer allowed what is stored, so one had to delete the
  schedule to stop it. It is checked when it is resumed
  ([#949](https://github.com/osvaldoandrade/codeq/issues/949)).
- To find a key, the store reads fewer blocks from its files. The bloom filters that
  tell it which tables do not have the key were never written. Now they are. A claim of
  a task that has waited for long reads 1.5 blocks instead of 3.7. In our measurement
  with five million tasks a node did 9 % more creates, claims and completions, with 7 %
  less CPU for each. There is nothing to do: an existing store gets the filters with its
  compactions, and an earlier release still opens it
  ([#957](https://github.com/osvaldoandrade/codeq/issues/957)).
- In a topic with an absolute deadline, a store with several shards treats a repeated
  `idempotencyKey` as one with a single shard does. Until now it gave the earlier task
  also to a create with another command or payload, which now gets
  `409 task_id_conflict`, and it did not first make sure that this task lasts
  ([#959](https://github.com/osvaldoandrade/codeq/issues/959)).
- A batch of creates that repeat earlier ones in such a topic takes one commit for each
  shard, and no longer one for each create
  ([#959](https://github.com/osvaldoandrade/codeq/issues/959)).
- When a write panics, which ends one request and not the server, everything that the
  request had taken is free again. A lock stayed taken before: after the next change of
  the leader, no write of the shard went through until the node was started again. Tasks
  that the request had in hand could not be claimed until then either. No such panic is
  known ([#960](https://github.com/osvaldoandrade/codeq/issues/960)).
- A node that does not lead keeps its connections to the leader. Until now it kept 32,
  and with more requests than that at once it opened a connection for most of those it
  passed on, and closed it again. Under load it could run out of ports that way, and
  then answered `503 leader_unavailable`
  ([#963](https://github.com/osvaldoandrade/codeq/issues/963)).
- A node of a cluster that applies its log again after a start no longer answers reads
  from the past ([#992](https://github.com/osvaldoandrade/codeq/issues/992)). Its store
  goes through older states then, so a task that the node had shown as finished could
  wait again there, or be missing. The node now answers `503` `leader_unavailable` until
  it has everything that it had, and `GET /readyz` says `applying its log again`. Writes
  and claims were never affected, because they go to the leader. A node does this
  [after an upgrade from a release before v0.6.0 and in a few other
  cases](https://github.com/osvaldoandrade/codeq/blob/main/docs/storage-safety.md#restart-of-a-raft-voter).
  One of them has become rare: a process that was killed while it started.
- With `raft.muxEnabled`, a node that had too many files open tried to accept the
  connections of other nodes without a pause. That occupied a processor and wrote hundreds
  of thousands of lines a second into the log. The node waits between two tries now, up to a
  second, and writes one line for all of them
  ([#993](https://github.com/osvaldoandrade/codeq/issues/993)).
- A leader whose process had stood still, while the others elected another leader,
  could keep a write of its own that the cluster never agreed on, and its state
  differed from that of the others from then on
  ([#1007](https://github.com/osvaldoandrade/codeq/issues/1007)). hashicorp/raft
  handles a heartbeat beside its main loop. The heartbeat of the new leader gave the
  former one the new term before it knew that it led no more, the next write it was
  handed went into its log under that term, and the entry of the new leader at that
  place then passed for a copy of it. The first heartbeat of a term now goes through
  the main loop, where a leader ends before it writes another entry. It took a process
  that got no CPU for longer than an election, such as a container that is throttled or
  a virtual machine that is frozen, and a write that waited for it when it ran again.
  Every release with Raft had it.
- A node that kept such an entry does not repair itself. It shows in what only that
  node has: one ready task too many in what `GET /v1/codeq/admin/queues/{command}`
  answers there, for good, or a task that no other node returns. If one node of a
  cluster differs from the others in that way,
  [replace it](https://github.com/osvaldoandrade/codeq/blob/main/docs/cluster-operations.md#replace-a-node):
  remove it, start it empty and add it again
  ([#1007](https://github.com/osvaldoandrade/codeq/issues/1007)).

### Announced for the next release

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
  ([how to change a client](https://github.com/osvaldoandrade/codeq/blob/v1.0.0-rc.1/docs/streams.md#from-the-names-before-v090),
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

## [0.8.0] - 2026-12-29

### Security

- The help of the `codeq` command no longer shows secrets. It printed the values of
  `CODEQ_PRODUCER_TOKEN`, `CODEQ_WORKER_TOKEN` and `CODEQ_IAM_API_KEY` as the defaults
  of their flags. An error of `codeq auth login` no longer repeats the URL of the
  identity service, which has the API key in it. If the log of a CI job or an issue
  holds such an output of an earlier release, replace that token or key
  ([#797](https://github.com/osvaldoandrade/codeq/issues/797)).

### Breaking changes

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
  ([the steps](https://github.com/osvaldoandrade/codeq/blob/v1.0.0-rc.1/docs/upgrading.md#a-node-that-loses-its-data-during-the-upgrade),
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
  ([when it does not](https://github.com/osvaldoandrade/codeq/blob/v1.0.0-rc.1/docs/upgrading.md#when-a-new-node-does-not-catch-up)).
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
  [README of the chart](https://github.com/osvaldoandrade/codeq/blob/v1.0.0-rc.1/helm/codeq/README.md#moving-from-the-chart-of-v070)
  has the way back too
  ([#788](https://github.com/osvaldoandrade/codeq/issues/788)).

### Added

- The HTTP API, both streams and Raft can speak TLS. `tls.http`,
  `tls.workerStream`, `tls.producerStream` and `tls.raft` take a `certFile` and a
  `keyFile`, and `tls.default` is for every listener without a block of its own. A
  listener can also ask its clients for a certificate (`clientAuth`). Without the
  settings everything speaks plaintext, as before.
  [Transport security](https://github.com/osvaldoandrade/codeq/blob/main/docs/security/transport.md)
  is the guide ([#783](https://github.com/osvaldoandrade/codeq/issues/783)).
- Between the nodes of a Raft cluster TLS is mutual: with `tls.raft.mode: strict` a
  node lets no peer in that has no certificate of the CA of the cluster. A cluster
  that runs moves to it in three rolling restarts, without downtime
  ([#783](https://github.com/osvaldoandrade/codeq/issues/783)).
- Add the new settings to a node only once it runs v0.8.0, and take them out before
  it goes back to v0.7.0. An older server refuses to start with them in its file. It
  ignores the variables, and then speaks plaintext
  ([#783](https://github.com/osvaldoandrade/codeq/issues/783)).
- The server takes a certificate that changes on disk without a restart, and logs
  one that is about to expire. `codeq_tls_certificate_expiry_timestamp_seconds`
  says when each certificate in use expires
  ([#783](https://github.com/osvaldoandrade/codeq/issues/783)).
- `raft.peerHTTPCAFile` names the CA for the `https://` addresses in
  `raft.peerHTTPAddrs`. A node presents the certificate of its own HTTP listener to
  a peer that asks for one
  ([#783](https://github.com/osvaldoandrade/codeq/issues/783)).
- The Go clients take a `tls.Config` in `TLS`, and `Insecure` for a connection that
  is meant to be plaintext. A client with neither still connects in plaintext and
  now logs a warning ([#783](https://github.com/osvaldoandrade/codeq/issues/783)).
- The CLI has the flags `--ca-cert`, `--client-cert`, `--client-key` and
  `--insecure`, and `codeq init` stores them in the profile
  ([#783](https://github.com/osvaldoandrade/codeq/issues/783)).
- The Helm chart mounts a Secret with a certificate for each listener
  (`tls.<listener>.secretName`), and its probes, the nodes and the `ServiceMonitor`
  use HTTPS when the API has one. It can ask cert-manager for the Secrets
  (`tls.certManager`). [Its README](https://github.com/osvaldoandrade/codeq/blob/main/helm/codeq/README.md#tls)
  has the steps for a cluster that runs
  ([#783](https://github.com/osvaldoandrade/codeq/issues/783)).
- Nodes can be added to a Raft cluster, removed from it and replaced while it
  serves tasks, and an operator can move its leadership. `codeq cluster members`,
  `add`, `remove` and `transfer` do that, and so do the routes under
  `/v1/codeq/admin/cluster`. They need a token with the scope `codeq:operator`,
  which `codeq:admin` does not include.
  [Operating a cluster](https://github.com/osvaldoandrade/codeq/blob/main/docs/cluster-operations.md)
  is the guide ([#784](https://github.com/osvaldoandrade/codeq/issues/784)).
- A node that is to join starts with an empty data directory and with members of the
  cluster in `raft.join` (`RAFT_JOIN`). It answers `503` on `/readyz` until it is
  added, and votes once it has the state of every shard
  ([#784](https://github.com/osvaldoandrade/codeq/issues/784)).
- Changing the members and moving the leadership turn on at cluster version 3, which a
  cluster reaches by itself once every node runs v0.8.0 or later
  ([#784](https://github.com/osvaldoandrade/codeq/issues/784)).
- `codeq cluster remove --force` lets a cluster go on that has lost its quorum for
  good, at any cluster version. It can cost the last writes, so read
  [the steps](https://github.com/osvaldoandrade/codeq/blob/main/docs/cluster-operations.md#when-the-quorum-is-lost-for-good)
  first. The nodes that were given up must never start again with their old data
  ([#784](https://github.com/osvaldoandrade/codeq/issues/784)).
- In Raft mode `/readyz` and `/healthz` have a check `membership`, with the `reason`
  when it fails. `/version` says whether the node holds nothing of a cluster (`empty`),
  and whom the cluster has gone on without (`losses`, `stayed`), and each group in
  `/v1/codeq/raft/status` has the `standing` of the node. A node that is not a member
  of its cluster answers all requests for tasks with `503` `leader_unavailable`
  ([#784](https://github.com/osvaldoandrade/codeq/issues/784)).
- Three new error codes: `member_refused`, `quorum_at_risk` and `member_not_ready`
  ([#784](https://github.com/osvaldoandrade/codeq/issues/784)).
- Add `raft.join` to a configuration file only for v0.8.0 or later. An older server
  refuses to start with a key that it does not know
  ([#784](https://github.com/osvaldoandrade/codeq/issues/784)).
- `codeq admin backup -o <file>` takes a backup of everything a cluster stores
  while it serves tasks, and checks it. `--verify <file>` checks one again later,
  and `-o -` writes to the standard output, for example into a compressor. The
  token needs the scope `codeq:operator`, and one node has to lead every shard.
  The file is not encrypted: it has every payload, every result and the URLs of
  the webhooks. The route behind it is `POST /v1/codeq/admin/cluster/backup`
  ([#785](https://github.com/osvaldoandrade/codeq/issues/785)).
- `codeq-server restore --from <file> --data-dir <dir>` writes the data directory
  of one node from a backup. The node starts alone, or as the first node of a new
  cluster that the others are added to. A cluster can be restored this way after
  it has lost every node, and a single node can become a cluster.
  [docs/recovery.md](https://github.com/osvaldoandrade/codeq/blob/main/docs/recovery.md)
  has the steps and says what comes back. Tasks that finished after the backup run
  again
  ([#785](https://github.com/osvaldoandrade/codeq/issues/785)).
- The Helm chart makes a cluster from a restored volume: the first node begins with it,
  and you add the others. Its
  [README](https://github.com/osvaldoandrade/codeq/blob/main/helm/codeq/README.md#from-a-single-node-to-a-cluster)
  has the commands that turn a single node into a cluster
  ([#785](https://github.com/osvaldoandrade/codeq/issues/785)).
- A directory that was restored has data format 2 until a cluster was formed with
  it, and a server without Raft keeps that format. Releases before v0.8.0 refuse to
  start with it
  ([#785](https://github.com/osvaldoandrade/codeq/issues/785)).
- A cluster that the Helm chart installed can go from three nodes to five and back
  while it works. A node that a higher `replicaCount` adds waits until
  `codeq cluster add` makes it a member, and Helm prints the command with its
  addresses. The
  [README of the chart](https://github.com/osvaldoandrade/codeq/blob/main/helm/codeq/README.md#scaling-a-cluster)
  has the steps
  ([#788](https://github.com/osvaldoandrade/codeq/issues/788)).
- Every release publishes the Helm chart as
  `oci://ghcr.io/osvaldoandrade/charts/codeq`. It has the version of the release
  and installs its server, and it is one of the files that the release signs
  ([#788](https://github.com/osvaldoandrade/codeq/issues/788)).
- The Helm chart can install a Raft cluster: `replicaCount` 3 or 5, each node with
  a volume and an address of its own. `values-raft.yaml` in the chart is one to
  start from. An upgrade replaces one node after the other
  ([#788](https://github.com/osvaldoandrade/codeq/issues/788)).
- The Helm chart takes every setting of the server under `config`, and the tokens
  of the static provider and the other secrets under `secrets` or from a `Secret`
  of yours. It exposes the gRPC streams, gives a large store ten minutes to open
  (`startupTimeoutSeconds`), and has an optional `ServiceMonitor` and
  `NetworkPolicy`
  ([#788](https://github.com/osvaldoandrade/codeq/issues/788)).
- `accessLog: true` (`ACCESS_LOG`) writes a line to the log for every HTTP request:
  method, pattern of the route, status, duration, tenant and request ID, and neither
  the token nor the payload. It is off by default, see
  [Access log](https://github.com/osvaldoandrade/codeq/blob/main/docs/observability.md#access-log)
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
- `codeq_queue_oldest_ready_age_seconds{command}` says how long the task that waits
  longest in a queue has been ready. It grows while the workers do not keep up, also
  when none of them takes a task any more, which no histogram can show
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
- `metrics.maxSeries` (`METRICS_MAX_SERIES`, 2000 unless set) bounds how many
  commands have series of their own in `GET /metrics`. Clients make up commands, and
  the series of each one stayed in memory until the server stopped. Now the first
  2000 that a server meets keep theirs, and all others count under
  `command="_other"`. `codeq_metrics_folded_total` says how often that happened. With
  more commands than that, raise the setting to go on seeing each of them, see
  [Series per command](https://github.com/osvaldoandrade/codeq/blob/main/docs/observability.md#series-per-command)
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
- `deploy/observability` has a Grafana dashboard and Prometheus alert rules for
  codeQ. [docs/observability.md](https://github.com/osvaldoandrade/codeq/blob/main/docs/observability.md#what-to-alert-on)
  says for each alert what it means and what to do. The rules that were in
  `deploy/docker-compose/local-dev` are gone: two of them asked for a metric that
  never existed, so they never fired
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
- A forgotten pause is easier to notice. The gauge `codeq_queue_paused{command}` is 1
  while a queue is paused, and `GET /v1/codeq/admin/queues` has an entry
  `codeq:q:<command>:<tenant>:paused` for it. One of the alerts in
  `deploy/observability` fires when a queue has been paused for a day
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
- `GET /metrics` describes the Raft group of every shard as the scraped node
  sees it: `codeq_raft_is_leader`, `codeq_raft_term`,
  `codeq_raft_last_contact_seconds`, `codeq_raft_commit_index`,
  `codeq_raft_applied_index`, `codeq_raft_last_snapshot_age_seconds` and
  `codeq_raft_peers`, each with the label `shard`. They are read at the moment of
  the scrape, so the first one after an election shows the new leader. A server
  without Raft does not have them
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
- `metrics.tenantLabel: true` (`METRICS_TENANT_LABEL`) gives the metrics about queues
  the label `tenant`. It is off by default, because everybody who can read
  `GET /metrics` sees the IDs of the tenants then. `metrics.maxSeries` bounds the
  queues that have series of their own, see
  [Series per command](https://github.com/osvaldoandrade/codeq/blob/main/docs/observability.md#series-per-command)
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
- Two histograms tell how long tasks wait for a worker and how long they take, per
  command. `codeq_task_wait_seconds` is the time that a task was ready before it was
  claimed, and `codeq_task_run_seconds` the time from the claim to the result or the
  nack. A task that is delivered again counts again. What each of them leaves out is
  in [How long tasks wait and run](https://github.com/osvaldoandrade/codeq/blob/main/docs/observability.md#how-long-tasks-wait-and-run)
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
- codeQ keeps an audit trail of administrative actions: who changed a topic, who
  changed or ran a schedule, who paused, resumed or purged a queue, who requeued,
  cancelled, deleted or cleaned up tasks, when, and what came of it. An action that
  a rule of codeQ refuses is recorded too, and one that changes nothing is not. The
  records are replicated and hold no payload, token or webhook. `docs/audit.md`
  describes them ([#790](https://github.com/osvaldoandrade/codeq/issues/790)).
- `GET /v1/codeq/admin/audit` lists the records of the token's tenant, the newest
  first, with the filters `since`, `until`, `action`, `actor` and `target`. It needs
  the scope `codeq:queues:read` or `codeq:admin`; a token with `codeq:operator`
  reads every tenant with `allTenants=true`
  ([#790](https://github.com/osvaldoandrade/codeq/issues/790)).
- A Raft cluster writes audit records from cluster version 3 on, which it reaches
  by itself once every node runs v0.8.0 or later. Below it the actions are only
  logged and the listing is empty
  ([#790](https://github.com/osvaldoandrade/codeq/issues/790)).
- The setting `audit.retentionSeconds` (`AUDIT_RETENTION_SECONDS`) says how long a
  record is kept. The default is 90 days. v0.7.x refuses a configuration file with
  a key it does not know: add the key once every node runs v0.8.0 or later, and
  remove it before a node goes back. The environment variable does no harm there
  ([#790](https://github.com/osvaldoandrade/codeq/issues/790)).
- Every record is also one line of the log, with `"event":"codeq_audit"`. The
  metric `codeq_audit_write_failures_total` counts the actions whose record could
  not be stored: set an alert on it
  ([#790](https://github.com/osvaldoandrade/codeq/issues/790)).
- The HTTP API has a reference that people and tools can read:
  `api/openapi/codeq.v1.yaml`, an OpenAPI 3.1 document with every route, its
  parameters, its answers, their error codes and the scope it needs. Tests hold
  the server to it. Each release has the file among its downloads, and
  [docs/api.md](https://github.com/osvaldoandrade/codeq/blob/main/docs/api.md)
  says how to turn it into a page
  ([#794](https://github.com/osvaldoandrade/codeq/issues/794)).
- `SECURITY.md` says how to report a vulnerability in private, what happens then,
  and which versions get fixes: the latest minor release and the one before it
  ([#800](https://github.com/osvaldoandrade/codeq/issues/800)).
- A release has the server as a binary too: `codeq-server-<os>-<arch>` for Linux
  and macOS, each for amd64 and arm64
  ([#800](https://github.com/osvaldoandrade/codeq/issues/800)).
- You can check who built what you run. The files and the image of a release have
  provenance and a bill of materials (SPDX), and `SHA256SUMS.txt` and the image
  are signed with cosign. There is no key to install: the signature names the
  release workflow and the tag. `docs/security/verifying-a-release.md` has the
  commands for `gh` and for cosign
  ([#800](https://github.com/osvaldoandrade/codeq/issues/800)).
- The same commit gives the same binaries on every machine. To compare one with
  that of a release, build it with `scripts/release/build.sh`
  ([#800](https://github.com/osvaldoandrade/codeq/issues/800)).
- The answer to a heartbeat over HTTP has the new end of the lease in
  `leaseUntil` ([#886](https://github.com/osvaldoandrade/codeq/issues/886)).
- `GET /v1/codeq/admin/queues?format=list` lists the queues with one entry each, on
  pages (`limit` and `cursor`). An entry is the answer of
  `GET /v1/codeq/admin/queues/{command}`, which now also has the ready tasks by
  priority in `readyByPriority`. A v0.7.0 server ignores the parameter and answers in
  the old form ([#886](https://github.com/osvaldoandrade/codeq/issues/886)).
- The history of a schedule says why a slot created no task. A slot whose task the
  server refuses has the new outcome `refused`, and `error` has the reason, also
  for a slot whose queue was full. The slot is given up, and the schedule goes on
  with the next one. Before, the server tried it again every second, and only the
  log said why. The outcome and the field need
  [cluster version](https://github.com/osvaldoandrade/codeq/blob/v1.0.0-rc.1/docs/upgrading.md#the-cluster-version)
  3 ([#886](https://github.com/osvaldoandrade/codeq/issues/886)).
- `POST /v1/codeq/tasks/claim/batch` takes `waitSeconds`: it waits up to 30 seconds
  for a first task and then takes what is there. While a node of the cluster still
  runs v0.7.0 the wait can end early: with `204` at once if that node is the leader,
  and with `504` after 10 seconds if it forwards the claim
  ([#906](https://github.com/osvaldoandrade/codeq/issues/906)).
- Workers that share a token can tell themselves apart over HTTP: the header
  `X-Worker-Id` names the worker on every request that claims a task or is about a
  claimed one. A process that has lost its lease to another one then gets
  `not_lease_owner`, as on the worker stream. Without the header the worker is the
  subject of the token, as before. While a node of the cluster still runs v0.7.0, the
  header has no effect and a lease belongs to the subject of the token. A worker that
  sends a name already then loses the leases it holds when the last node is upgraded,
  so send the header after the upgrade
  ([#906](https://github.com/osvaldoandrade/codeq/issues/906)).

### Changed

- A node that is told to stop hands its work over before it ends. `/readyz` answers
  `503` with the status `draining`, the workers on the streams finish their tasks,
  another node takes the shards over without an election, and for five seconds the
  requests that still arrive are passed on to it. So a rolling restart of a cluster is
  no break for its clients: until now writes failed for one to two seconds each time a
  leader stopped. A single node ends as soon as its workers have finished, also when a
  claim waits. A second `SIGTERM` or Ctrl-C skips every wait but the one for the disk.
  [Stop a node](https://github.com/osvaldoandrade/codeq/blob/main/docs/cluster-operations.md#stop-a-node)
  has the steps ([#786](https://github.com/osvaldoandrade/codeq/issues/786)).
- `shutdown.gracePeriodSeconds` (`SHUTDOWN_GRACE_PERIOD_SECONDS`) is how long a server
  takes to stop at most, 30 seconds unless you set it. The workers on the streams have
  15 of them. **Raise it when your tasks on a stream take longer, and look at what stops
  the server:** it has to wait at least five seconds longer than that before it kills it.
  Docker waits for 10 seconds unless you say otherwise. The compose files of codeQ now set
  `stop_grace_period: 40s`, and the Helm chart refuses a `terminationGracePeriodSeconds`
  that is too small. Add the setting to a configuration file only for v0.8.0 or later: an
  older server refuses to start with a key that it does not know
  ([#786](https://github.com/osvaldoandrade/codeq/issues/786)).
- A write over HTTP waits for up to two seconds for the next leader of its shard before
  it is answered `503` `leader_unavailable`. That covers most elections after a node was
  lost too. A cluster that has lost its quorum refuses every write two seconds later
  than before ([#786](https://github.com/osvaldoandrade/codeq/issues/786)).
- The gRPC streams have a new event, `Drain`: the node wants the client to leave, because
  it stops or was removed from the cluster. `Run` of the Go client for workers lets the
  handlers finish, reports their results and returns `workerclient.ErrDraining`.
  `Produce` returns `producerclient.ErrDraining` for a task that it has not sent. Connect
  again after either. A client of v0.7.0 logs a warning about an event that it does not
  know, and its last results are stored as well. The producers leave after the workers.
  One of v0.7.0 goes on creating, and loses its stream five seconds after they have left
  ([#786](https://github.com/osvaldoandrade/codeq/issues/786)).
- `POST /v1/codeq/tasks/claim/batch` takes all its tasks at once. Until now it claimed
  one after the other, and each waited for a sync of its own when the server syncs
  every write, as a cluster now does by default. Where a claim took 70 ms, a batch of
  ten took 780 ms and takes 90 ms now
  ([#787](https://github.com/osvaldoandrade/codeq/issues/787)).
- `codeq install --target kubernetes` installs the published chart of its own
  release; `--chart` takes another one. `small` is a single node, `medium` a Raft
  cluster of three and `large` one of five. Until now they asked for several
  servers on one volume, of which only one could run
  ([#788](https://github.com/osvaldoandrade/codeq/issues/788)).
- In the metrics a queue has one name, however its command is written. `Render` and
  `render` are the same queue and had series of their own each; now both count under
  the one that the server saw first. After a restart it takes the name from the tasks
  that it has, where `codeq_dispatch_parked` had it in lower case
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
- `codeq_queue_tasks{command,state}` replaces the gauge `codeq_queue_depth`. It says
  how many tasks of a queue are `ready`, `delayed`, `in_progress` and dead letters
  (`dlq`), as `GET /v1/codeq/admin/queues/{command}` does. In dashboards and alerts,
  write `sum by (command) (codeq_queue_tasks{state="ready"})` instead of
  `codeq_queue_depth{queue="ready"}`: every node reports the shards that it leads, so
  the sum over the nodes is the number in the cluster. See
  [Queues](https://github.com/osvaldoandrade/codeq/blob/main/docs/observability.md#queues)
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
- What Raft logs is part of the log of the server. It goes to the standard output,
  follows `logLevel` and `logFormat`, and names the shard in `shard`; the messages
  begin with `raft:`. Until now these lines went to the standard error, in a format
  of their own and at the debug level. Change what looks for them there
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
- `updatedAt` of a task whose delay is over is the time at which the delay ended. It
  was the time at which the next claim noticed that, which can be much later in a
  queue without workers
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
- Creates with a task ID, an idempotency key or a deduplication key no longer wait for
  each other's commits. All of them shared 32 locks, so at most 32 could share a sync or
  a round of Raft, however many clients there were. With 256 clients and
  `fsyncOnCommit`, which is on in a Raft cluster now, a cluster of three nodes took 180
  creates per second with an ID and 820 without; it takes 960 with one now
  ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- The two stream listeners have limits for a connection, without settings. The first
  message of a stream, `Hello`, has to come within 10 seconds, or the stream ends with
  `DEADLINE_EXCEEDED`. A connection has 10 seconds for its handshakes and at most 1000
  streams. When nothing has come from a client for 30 seconds the server sends a ping,
  and ends the connection when no answer comes within 10 seconds. gRPC libraries answer
  by themselves, so clients need no change
  ([limits](https://github.com/osvaldoandrade/codeq/blob/main/docs/limits.md#limits-without-a-setting),
  [#796](https://github.com/osvaldoandrade/codeq/issues/796)).
- `install.sh` and the npm package check the binary against the `SHA256SUMS.txt`
  of its release, and refuse it when it does not match, when the list is missing
  or malformed, and when the download ends early. They print what did not match
  and install nothing. `install.sh` needs `sha256sum` or `shasum` for that
  ([#800](https://github.com/osvaldoandrade/codeq/issues/800)).
- `install.sh` builds from source only when there is no release to install: the
  platform has no binary, `CODEQ_INSTALL_REF` is not a release tag, or the latest
  release is not known. It used to do so after a failed download as well. Set
  `CODEQ_INSTALL_MODE=source` to build in any case, which works for every branch
  and tag now ([#800](https://github.com/osvaldoandrade/codeq/issues/800)).
- npm 12 runs the install script of a package only with your permission. Install
  the command with
  `npm install -g --allow-scripts=@osvaldoandrade/codeq @osvaldoandrade/codeq`;
  older versions of npm accept the option too
  ([#800](https://github.com/osvaldoandrade/codeq/issues/800)).
- The image tag `latest` is the highest final version. A fix for an older minor
  release gets the tags of its version and does not become `latest`
  ([#800](https://github.com/osvaldoandrade/codeq/issues/800)).
- The server image is a third of its size. It had two more copies of the server
  as placeholders in its data directories, and each new volume got one of them
  ([#800](https://github.com/osvaldoandrade/codeq/issues/800)).
- The [landing page](https://osvaldoandrade.github.io/codeq/) is new and
  describes the codeQ of today. The one that stood there since February told
  readers to install `@codeq/cli`, a package that does not exist
  ([#801](https://github.com/osvaldoandrade/codeq/issues/801)).
- The wiki was last changed in May 2026 and describes the server of that time.
  If you work from it, read first
  [what is wrong on each page](https://github.com/osvaldoandrade/codeq/blob/v0.8.0/docs/wiki-review.md)
  ([#801](https://github.com/osvaldoandrade/codeq/issues/801)).
- The development stack in `deploy/docker-compose/local-dev` builds again. It
  used an older Go than the code needs
  ([#801](https://github.com/osvaldoandrade/codeq/issues/801)).
- A server with several shards that syncs every write raises `GOMAXPROCS`, the number
  of threads that run Go code, to one more than it has shards when it has at least as
  many shards as processors. Until now all threads could wait for the disk at once,
  and the server stood still although its processors were idle: with 8 shards on 4
  processors a cluster did 920 tasks per second over HTTP in a benchmark, and does
  1,310 now. A server with a CPU limit below its number of processors keeps the value
  of Go, and so does one with `GOMAXPROCS` in its environment. The log says at the
  start which value it has and why (event `codeq_gomaxprocs`), and with a CPU limit
  which one to try
  ([figures](https://github.com/osvaldoandrade/codeq/blob/main/docs/performance.md#several-shards),
  [#880](https://github.com/osvaldoandrade/codeq/issues/880)).
- A Raft cluster with several shards has one node lead them all. After a failure the
  shards often had leaders on different nodes, and a worker that asked one node got only
  the tasks of that node's shards, or `503`. Now each node hands the shards it leads to
  the leader of the first one, ten seconds after the last election. An HTTP worker can
  ask any node, or a load balancer in front of them, and a claim that waits goes on at
  the new leader
  ([one leader for every shard](https://github.com/osvaldoandrade/codeq/blob/main/docs/cluster-operations.md#one-leader-for-every-shard),
  [#882](https://github.com/osvaldoandrade/codeq/issues/882)).
- If the leaders of your shards are on different nodes on purpose, set
  `RAFT_KEEP_LEADERS_TOGETHER=false` on every node before you upgrade. v0.7.0 ignores
  the variable, but does not start with the key `raft.keepLeadersTogether` in its
  configuration file. Add that once every node runs this release
  ([#882](https://github.com/osvaldoandrade/codeq/issues/882)).
- The metric `codeq_raft_handovers_total` counts the shards that a node hands over, and
  its log has an event for each. A handover raises `codeq_raft_term` as an election does
  ([#882](https://github.com/osvaldoandrade/codeq/issues/882)).
- After a start, `GET /readyz` of a node in a cluster answers `503` until its store has
  what the leader has, but for the last 1,000 entries of the log. Until now it answered
  `200` as soon as the node knew the leader, and a rolling upgrade that went on then
  could stop all writes until the node had caught up. The answer has a new check
  `replication` whose `reason` names the shard and the distance, and the log says it
  once a minute (event `codeq_catching_up`). There is no time limit
  ([what to do when a node does not catch up](https://github.com/osvaldoandrade/codeq/blob/v1.0.0-rc.1/docs/upgrading.md#when-a-new-node-does-not-catch-up),
  [#910](https://github.com/osvaldoandrade/codeq/issues/910)).
- `POST /v1/codeq/tasks/batch`, and a `CreateTaskBatch` on the producer stream, write
  their tasks at once, with one commit for each shard. Until now every task had a
  commit of its own and waited for the one before it, which takes long when the server
  syncs every write, as a cluster now does by default. Where a create took 39 ms, a
  batch of 50 took 1,758 ms and takes 37 ms now
  ([#934](https://github.com/osvaldoandrade/codeq/issues/934)).
- The tasks of a batch create that were in the same commit share its fate: when the
  outcome is not known, all of them have the error `outcome_unknown`, where only one
  had it before. As before, send such a task again only with the same `taskId` or
  `idempotencyKey`
  ([#934](https://github.com/osvaldoandrade/codeq/issues/934)).

### Deprecated

- The gauge `codeq_queue_depth` is deprecated, as v0.7.0 announced, and v0.9.0 removes
  it. Until then it has the same numbers as `codeq_queue_tasks{state="ready"}`, so it
  is right now after a `nack`, a restart and a change of the Raft leader too
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
- `POST /v1/codeq/workers/subscriptions` and
  `POST /v1/codeq/workers/subscriptions/{id}/heartbeat`, with which a worker asks
  the server to call it when a queue has a task, are deprecated, and so is their
  scope `codeq:subscribe`. In this release they work as before. Each of their
  answers, a refusal included, has a `Deprecation` and a `Link` header, and the
  first use after a start logs one warning (`codeq_deprecated_route`). Let your
  workers claim with `waitSeconds` or open a worker stream: both get a task as
  soon as there is one. How to change over is in
  [docs/worker-subscriptions.md](https://github.com/osvaldoandrade/codeq/blob/v1.0.0-rc.1/docs/worker-subscriptions.md)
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

### Fixed

- A server that ran without Raft and is started again as a node of a new cluster gives
  the cluster its [cluster version](https://github.com/osvaldoandrade/codeq/blob/v1.0.0-rc.1/docs/upgrading.md#the-cluster-version),
  also when it was started twice before the cluster had a leader. Since v0.7.0 it took
  its own version for the one of the cluster then, and the other nodes stayed at
  version 0 ([#784](https://github.com/osvaldoandrade/codeq/issues/784)).
- A slot of a schedule has one task, also when the server stopped after it had
  created the task and before it had recorded the slot, and the task was done and
  its retention over by the time a server was there again. The slot used to fire a
  second time then
  ([#785](https://github.com/osvaldoandrade/codeq/issues/785)).
- The Helm chart works with its default values: it runs the server of its own
  release. It asked for the image `0.1.0`, which does not exist, unless you set
  `image.tag`
  ([#788](https://github.com/osvaldoandrade/codeq/issues/788)).
- In the Compose stack in `deploy/docker-compose/local-dev` the profile `obs` loads
  the alert rules and the dashboard. The health check asks `/readyz`, so nothing
  starts before the server can take tasks
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
- A task in progress that passes its absolute deadline (`expiresAt`) counts as in
  progress until the server removes it, in `GET /v1/codeq/admin/queues/{command}`
  as toward `maxInFlight`. The next claim of its queue used to take it out of the
  answer while it still held its place
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
- The server forgets a queue that nobody claims from any more. Until now the name
  of every queue that a claim had asked for stayed in memory until a restart, also
  when the queue never had a task
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
- `codeq_task_completed_total` and `codeq_task_processing_latency_seconds` count
  every result. Those that came with `POST /v1/codeq/tasks/batch/results`, or
  several at once on a worker stream (`Config.BatchSize` of the Go worker client),
  were missing. With the upgrade the rates of both go up where workers send
  batches ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
- A schedule with `@every 1s` does not skip slots any more. The server looked for due
  schedules once a second, but at any time within it, and could find two slots at
  once, of which only one fires. It now looks right after each full second, so every
  schedule fires up to a second earlier than before
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
- `GET /v1/codeq/admin/queues/{command}` counts all states of a queue at one moment.
  A task that went from one state to another while the server counted could be
  missing in the answer, or be in it twice
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
- A result with an inline artifact whose `name` no file can have is refused with
  `400 invalid_request`, and the message says which artifact it is and why. It was
  answered with `500 internal`. That is a name with more than 255 bytes in a part of
  its path, and one that is the directory of another inline artifact of the result,
  such as `logs` next to `logs/out.txt`. A name of more than 3072 bytes in all is
  refused as well, because Linux cannot open a file by so long a path. In a batch of
  results only that result is refused.
  [docs/limits.md](https://github.com/osvaldoandrade/codeq/blob/main/docs/limits.md)
  has the rule ([#796](https://github.com/osvaldoandrade/codeq/issues/796)).
- Two inline artifacts of a result with the same `name` are one file with the content
  of the last one. They were stored at the same time, so the file could have parts of
  both, or on macOS the answer was `500 internal`
  ([#796](https://github.com/osvaldoandrade/codeq/issues/796)).
- A refused item of a batch no longer decides about the whole batch. When nothing of a
  batch of results was stored and one item was `CANCELLED` for a task that nobody has
  asked to cancel, the answer was `409 cancel_not_requested` instead of `200` with an
  answer for each item, even when the leader was missing or the outcome of the others
  was unknown
  ([#796](https://github.com/osvaldoandrade/codeq/issues/796)).
- When the leader changes, a batch create with a refused item goes to the new leader
  like any other. Its valid items were answered with `leader_unavailable`
  ([#796](https://github.com/osvaldoandrade/codeq/issues/796)).
- `POST /v1/codeq/tasks/batch/results` keeps the `artifacts` of each result. It
  answered with success and dropped them, so the producer got the result without them
  ([#796](https://github.com/osvaldoandrade/codeq/issues/796)).
- A result lists its `artifacts` in the order of the request. A result that is refused
  for what it says, such as a `FAILED` one without an `error`, leaves no files of its
  inline artifacts behind
  ([#796](https://github.com/osvaldoandrade/codeq/issues/796)).
- A Raft leader that got no CPU for longer than its lease took itself for the
  leader for a moment after it went on, although the others had elected another
  one: a container that is throttled, a frozen virtual machine, a process under
  `SIGSTOP`. A write was safe, because it could not commit. An answer that needs
  no commit came from a store that was behind: a create with the
  `deduplicationKey` of a task that had finished meanwhile was answered with that
  task, the replay of an `idempotencyKey` or a `taskId` showed the task as it was
  before, and a cancel, a result or a nack for a task the new leader had accepted
  was refused with `task_not_found`. Every release so far had this
  ([#884](https://github.com/osvaldoandrade/codeq/issues/884)).
- A leader now gives an answer below 500 to a write, other than `429` and the
  answer of a claim, only after a majority has confirmed that it leads, after the
  request came in. A node that is not confirmed forwards the request to the
  leader or answers `503 leader_unavailable`, which is safe to repeat: nothing
  was written. On the gRPC streams the ack has `leader_unavailable`. A batch
  answers it for the items that were not written and keeps the others
  ([#884](https://github.com/osvaldoandrade/codeq/issues/884)).
- A request that writes waits for nothing new. One that does not, a create that
  joins a waiting task for example, takes one round trip between the leader and
  a majority longer, and the requests that wait at the same time share it. The
  figures are in
  [Answers without a commit](https://github.com/osvaldoandrade/codeq/blob/main/docs/adr/0028-one-change-of-a-task-at-a-time.md#answers-without-a-commit)
  ([#884](https://github.com/osvaldoandrade/codeq/issues/884)).
- `codeq_leadership_rounds_total{result}` counts how often a leader asked a
  majority whether it still leads, and `codeq_leadership_waits_total` the
  answers that waited for it
  ([#884](https://github.com/osvaldoandrade/codeq/issues/884)).
- `GET /v1/codeq/tasks/{id}/result` says how a task ended that a `nack` or an
  expired lease dead-lettered: `FAILED`, the `error` and the time, as the
  `webhook` of the task gets them. It answered `404` for such a task, and with
  `waitSeconds` only after the whole wait
  ([#886](https://github.com/osvaldoandrade/codeq/issues/886)).
- A claim, a heartbeat, a `nack` and a `defer` over HTTP can leave out the body,
  since each of its fields has a default. They answered `400` to a request
  without one ([#886](https://github.com/osvaldoandrade/codeq/issues/886)).
- A paused schedule has no `nextRunAt` in the answers. It had
  `0001-01-01T00:00:00Z`
  ([#886](https://github.com/osvaldoandrade/codeq/issues/886)).
- A `nack` or a `defer` that ends a task after a request to cancel it keeps its
  `reason`: the last entry of the `attemptLog` has it as `error`. The entry had the
  reason of the cancel, as the task has
  ([#886](https://github.com/osvaldoandrade/codeq/issues/886)).
- A schedule for a topic with `absoluteExpiry` is refused with `422`, because it has
  no `expiresAt` for its tasks. The server stored it, and none of its slots fired
  ([#886](https://github.com/osvaldoandrade/codeq/issues/886)).
- A `401` has the header `WWW-Authenticate: Bearer realm="codeq"`, as RFC 6750 asks
  for, with `error="invalid_token"` if the request had a token
  ([#886](https://github.com/osvaldoandrade/codeq/issues/886)).
- An `X-Request-Id` of more than 128 bytes is replaced by an ID of the server, which
  the answer and the log have. The log could show another part of it than the answer
  ([#886](https://github.com/osvaldoandrade/codeq/issues/886)).
- A node of a cluster with `fsyncOnCommit: true` applies the entries of the Raft log
  that arrive together with one sync, up to 64 of them. Until now it synced each one,
  and a node that was away, or whose disk is slower than the others, caught up slowly
  or not at all. In a rolling upgrade from v0.7.0, where the new nodes sync and the
  old ones do not, writes could then stop for minutes when the next node went down
  ([#903](https://github.com/osvaldoandrade/codeq/issues/903)).
- A node that was away for so long that the leader sends it a snapshot of a shard
  answers requests about the tasks of that shard with `503` `leader_unavailable`
  until it has all of it, and `GET /readyz` answers `503` too. Until now it answered
  from the store that was being filled: `404` for a task that exists, or a queue
  without its tasks
  ([#910](https://github.com/osvaldoandrade/codeq/issues/910)).
- A task without a deadline is safe under an ID that a task with an absolute
  deadline (`expiresAt`) had before. It could be lost after its create was confirmed,
  if the create came in the very moment in which the server forgot the old ID, 48
  hours after it had removed the first task
  ([#925](https://github.com/osvaldoandrade/codeq/issues/925)).
- An `idempotencyKey` can be used again when its task had a deadline (`expiresAt`) and
  is over. If a create without a deadline did so in the very moment in which the server
  removed the old task, the server forgot the key, and the next create with it made a
  second task. Every release since v0.5.6, the first one with deadlines, can do that
  ([#928](https://github.com/osvaldoandrade/codeq/issues/928)).
- The server no longer keeps every `idempotencyKey` for ever. It removes the keys of
  tasks that are gone, also those that earlier releases have left, so the data
  directory no longer grows with every create that was ever made. It does so
  [in the background and slowly](https://github.com/osvaldoandrade/codeq/blob/main/docs/observability.md#what-the-server-removes-by-itself):
  a million keys take about 17 minutes. What a key does has not changed: as long as the
  task is kept, a create with the key returns it, and after that it makes a new one
  ([how long a key counts](https://github.com/osvaldoandrade/codeq/blob/main/README.md#repeat-a-create-safely),
  [#928](https://github.com/osvaldoandrade/codeq/issues/928)).
- A slot of a schedule that is more than 48 hours old, and that the schedule has left
  behind, never fires again. The server used to keep a record of every slot for that
  ([#928](https://github.com/osvaldoandrade/codeq/issues/928)).
- A node with `fsyncOnCommit: false`, the default without Raft, no longer loses its last
  writes when it is stopped. A store that closes waits for its compaction, for seconds on
  a busy node, and what the node had acknowledged just before the stop was only in its
  memory until then. When Docker, Kubernetes or systemd killed it meanwhile, those writes
  were gone. The node now syncs all its stores before it closes the first one, and a
  second signal does not end that sync. If it fails, or has not ended two seconds after
  the grace period, the node ends with status 1 and the error
  `the last writes can be lost`
  ([#941](https://github.com/osvaldoandrade/codeq/issues/941)).
- When a node handed a shard over after both other nodes had restarted, as in a rolling
  restart, the shard could be without a leader for one or two seconds. The node that was
  to lead asked for votes over connections from before the restarts, and got none. Each
  request of an election now has a new connection. Every release with Raft can do that
  ([#954](https://github.com/osvaldoandrade/codeq/issues/954)).
- A node that got a snapshot from the leader could fail to catch up. That happened when
  the answer to the first entries after the snapshot was lost: the node was killed, a
  connection broke, or the disk needed more than ten seconds. The node then loaded the
  same snapshot again and again, and was not ready until the leader had a newer one. No
  acknowledged task was lost. Every release with Raft can do that
  ([#955](https://github.com/osvaldoandrade/codeq/issues/955)).

### Announced for the next release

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
  [docs/worker-subscriptions.md](https://github.com/osvaldoandrade/codeq/blob/v1.0.0-rc.1/docs/worker-subscriptions.md)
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

## [0.7.0] - 2026-12-28

### Security

- The name of an inline artifact (`contentBase64`) has to stay with its result. A
  result with any other name, such as `../log.txt` or an empty one, is refused with
  `400 invalid_request`. The name of a linked artifact (`url`) is free
  ([#779](https://github.com/osvaldoandrade/codeq/issues/779)).

### Breaking changes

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

### Added

- `codeq-server --validate` names the deprecated settings of a configuration on
  the standard error, each in a line that starts with `[WARN]`. Its output and its
  exit status stay the same. Until now only a start showed them, in the log
  ([#768](https://github.com/osvaldoandrade/codeq/issues/768)).
- A Raft cluster has a cluster version, one number that says which features
  every member can apply. A feature that writes records the previous release
  does not know waits for it, so nodes of two adjacent minor releases work in
  one cluster during a rolling upgrade. The leader raises the version by
  itself, once every member reports on `GET /version` that it supports a
  higher one; for that every node needs the addresses of its peers in
  `raft.peerHTTPAddrs`. A node without Raft is at the highest version at once.
  [Upgrading a cluster](https://github.com/osvaldoandrade/codeq/blob/main/docs/upgrading.md)
  is the guide
  ([#772](https://github.com/osvaldoandrade/codeq/issues/772)).
- `raft.maxClusterVersion` (`RAFT_MAX_CLUSTER_VERSION`) holds the cluster
  version, for an operator who wants to be able to go back to the previous
  release. One node that sets it holds the whole cluster
  ([#772](https://github.com/osvaldoandrade/codeq/issues/772)).
- `GET /version` also returns `minClusterVersion`, `maxClusterVersion`,
  `clusterVersion`, `pinnedClusterVersion`, `clusterId` and `nodeId`
  ([#772](https://github.com/osvaldoandrade/codeq/issues/772)).
- Queue topics and recurring schedules need no setting in a Raft cluster any
  more. They turn on at cluster version 1, seconds after the last node runs
  this release or a new cluster has started
  ([#772](https://github.com/osvaldoandrade/codeq/issues/772)).
- A server refuses to start in a cluster whose version it does not support,
  and stops with an error when it learns of such a version while it runs. It
  would misread the records of the newer release
  ([#772](https://github.com/osvaldoandrade/codeq/issues/772)).
- Every Pebble store in a data directory carries a marker: the format of the
  data, the number of shards, which shard the store is, and the cluster it
  belongs to. The server checks it at every start and refuses a directory
  that does not fit its configuration, instead of serving some of the tasks.
  A directory written by an earlier release is adopted by the first start,
  with the line `data directory adopted` in the log
  ([#772](https://github.com/osvaldoandrade/codeq/issues/772)).
- A node whose data directory belongs to one Raft cluster refuses to join
  another, for example after a volume was attached to the wrong node
  ([#772](https://github.com/osvaldoandrade/codeq/issues/772)).
- A topic can set the backoff of its queue with `retry`:
  `{"policy", "baseSeconds", "maxSeconds"}`. It applies when a lease runs out
  and to a `nack` with `"backoff": true`, in place of `backoffPolicy`,
  `backoffBaseSeconds` and `backoffMaxSeconds` of the server
  ([#773](https://github.com/osvaldoandrade/codeq/issues/773)).
- A topic can say how long its dead letters are kept with `dlqRetentionSeconds`
  ([#773](https://github.com/osvaldoandrade/codeq/issues/773)).
- The policies of topics apply at cluster version 2, which a Raft cluster reaches
  by itself once every node runs v0.7.0. Below it the cluster treats them as
  v0.6.0 did, and a `PUT` with `retry` or `dlqRetentionSeconds` answers
  `503 feature_unavailable`
  ([#773](https://github.com/osvaldoandrade/codeq/issues/773)).
- `POST /v1/codeq/admin/queues/{command}/pause` and `/resume` hold back the
  tasks of a command and let them go on. While a queue is paused no claim and no
  stream gets a task of it; creates, schedules and delayed tasks go on, and a
  worker that holds a task can finish it. The pause lasts through restarts and
  changes of leader. It concerns the queue of the token's tenant only, needs no
  topic, and takes an optional `{"reason": "..."}`
  ([#774](https://github.com/osvaldoandrade/codeq/issues/774)).
- `GET /v1/codeq/admin/queues/{command}` has the new field `paused` and, for a
  paused queue, `pausedAt`, `pausedBy` and `pauseReason`
  ([#774](https://github.com/osvaldoandrade/codeq/issues/774)).
- `POST /v1/codeq/admin/queues/{command}/purge?state=ready|delayed|dlq&limit=N`
  deletes waiting tasks with their results and frees their deduplication keys. It
  answers `{"purged":n,"remaining":true|false}`: repeat it while `remaining` is
  true. The default limit is 100 and the largest 1000. A task a worker holds is
  never purged ([#774](https://github.com/osvaldoandrade/codeq/issues/774)).
- The three routes need the scope `codeq:queues:manage` or `codeq:admin`. In a
  Raft cluster they answer `503 feature_unavailable` until the cluster version
  is 2, which it reaches by itself once every node runs v0.7.0 or later
  ([#774](https://github.com/osvaldoandrade/codeq/issues/774)).
- `POST /v1/codeq/tasks/{id}/cancel`, with an optional `{"reason": "..."}`,
  withdraws a task. A task that waits ends at once with the new status
  `CANCELLED`, and its result callback is sent. A task that a worker holds stays
  with the worker, which is told to stop and decides how the task ends; if it
  gives the task back or lets the lease run out, the task ends `CANCELLED` and is
  not delivered again. Whoever may create a task may cancel it, and a token with
  the scope `codeq:tasks:cancel` may cancel every task of its tenant
  ([#775](https://github.com/osvaldoandrade/codeq/issues/775)).
- `CANCELLED` is a fifth status, and a final one. Clients have to expect it
  wherever they read the status of a task or of a result, in callbacks too: a
  client that waits only for `COMPLETED` or `FAILED` would wait forever
  ([#775](https://github.com/osvaldoandrade/codeq/issues/775)).
- A worker learns that its task was cancelled from `"cancelRequested": true` in
  the answer to a heartbeat or a progress report. On the worker stream the server
  pushes a `TaskCancel` and sets `cancel_requested` on `HeartbeatAck`. The worker
  then submits a result with the status `CANCELLED`, which the server accepts only
  after such a request and refuses with `409 cancel_not_requested` otherwise.
  `nack`, `defer` and `abandon` answer `"status": "cancelled"` for such a task
  ([#775](https://github.com/osvaldoandrade/codeq/issues/775)).
- The Go worker client ends the context of the handler when its task is
  cancelled, with `workerclient.ErrCancelRequested` as the cause, and has a
  `Cancelled` result. Each handler now has a context of its own, which also ends
  when the handler returns: work that a handler leaves behind needs another one
  ([#775](https://github.com/osvaldoandrade/codeq/issues/775)).
- In a Raft cluster a cancel is refused with `503 feature_unavailable` until every
  node runs v0.7.0 or later, because an older leader would drop the request
  ([#775](https://github.com/osvaldoandrade/codeq/issues/775)).
- The metric `codeq_task_cancelled_total{command,phase}` counts the tasks that
  ended `CANCELLED`, by where the cancel found them: `waiting` or `in_progress`.
  The label `status` of `codeq_task_completed_total` can be `CANCELLED` too
  ([#775](https://github.com/osvaldoandrade/codeq/issues/775)).
- `maxConsumers` in the policy of a topic is applied: it is the most tasks of the
  queue that may be in progress at once. A claim over it finds the queue empty
  and waits, and the end of a task wakes it. Until now the field was stored and
  had no effect, so check its value on your topics before you upgrade. Zero, or
  no topic, is no limit. A Raft cluster applies it from cluster version 2 on,
  which it reaches once every node runs v0.7.0 or later
  ([#776](https://github.com/osvaldoandrade/codeq/issues/776)).
- The new setting `limits.tenantMaxInFlight` (`LIMITS_TENANT_MAX_IN_FLIGHT`) is
  the most tasks one tenant may have in progress in all its queues together. The
  default of 0 is no limit. v0.6.x refuses a configuration file with a key it
  does not know: add the key once every node runs v0.7.0 or later, and remove it
  before a node goes back. The environment variable does no harm there
  ([#776](https://github.com/osvaldoandrade/codeq/issues/776)).
- `GET /v1/codeq/admin/queues/{command}` adds `inFlight`, `maxInFlight` and,
  with a limit per tenant, `tenantInFlight` and `tenantMaxInFlight`. A node that
  leads no shard leaves them out. The new metric `codeq_queue_inflight{command}`
  reports the tasks in progress
  ([#776](https://github.com/osvaldoandrade/codeq/issues/776)).
- Tasks of a queue can share a `concurrencyKey`, for example the customer they
  work for. At most `concurrencyLimit` of them (1 to 10000) are in progress at
  once. Without that field the new `maxInFlightPerKey` in the policy of the topic
  applies, and without either a key runs one task at a time. The other tasks of the
  key wait, the tasks of other keys do not, and no worker has to give a task back.
  Set the fields on a create, per item of a batch, on the producer stream, in the Go
  producer client or with `codeq task create --concurrency-key`. Every claim and
  `GET /tasks/{id}` return them
  ([#777](https://github.com/osvaldoandrade/codeq/issues/777)).
- `"ordered": true` in the policy of a topic delivers the tasks of a
  `concurrencyKey` one at a time and in the order of their creation. A task that is
  given back, or whose lease runs out, comes before the ones behind it, also while
  it waits for its delay. Such a topic may name only one priority. To give tasks an
  order, wait for the answer to each create or send them in one batch
  ([#777](https://github.com/osvaldoandrade/codeq/issues/777)).
- An `idempotencyKey` or a `deduplicationKey` next to a `concurrencyKey` counts
  among the tasks with that key. `taskId` together with a `concurrencyKey` is refused
  on a server with more than one shard
  ([#777](https://github.com/osvaldoandrade/codeq/issues/777)).
- `GET /v1/codeq/admin/queues/{command}` adds `parked`, the ready tasks that wait
  for their key, and `held`, the delayed ones that hold it. The new metric
  `codeq_dispatch_parked{command}` reports the first
  ([#777](https://github.com/osvaldoandrade/codeq/issues/777)).
- A Raft cluster takes these fields from cluster version 2 on, which it reaches once
  every node runs v0.7.0 or later. Until then a create with a `concurrencyKey` and a
  topic with `maxInFlightPerKey` or `ordered` are refused with `503`
  `feature_unavailable`
  ([#777](https://github.com/osvaldoandrade/codeq/issues/777)).
- `maxDispatchPerSecond` in the policy of a topic is how many tasks of its queue
  are delivered per second in the long run, and `dispatchBurst` how many may go
  out at once after a quiet time (default: what the rate allows in one second,
  and at least one task). A claim over the rate finds the queue empty and waits,
  and gets its task when the next one is due. The rate is kept in memory, so a
  new leader starts with a full burst. Below cluster version 2 a policy with
  these fields is refused with `503` `feature_unavailable`
  ([#778](https://github.com/osvaldoandrade/codeq/issues/778)).
- `GET /v1/codeq/admin/queues/{command}` adds `maxDispatchPerSecond` and
  `throttled`, and the new metric `codeq_dispatch_throttled_total{command}` counts
  the claims that the rate held back
  ([#778](https://github.com/osvaldoandrade/codeq/issues/778)).
- Quotas bound what one tenant keeps on the server. `limits.maxQueuedPerQueue` is
  for the tasks that wait in one queue, which is one command of the tenant, and a
  create beyond it answers `429 queue_full`. `limits.maxSchedulesPerTenant` and
  `limits.maxTopicsPerTenant` are for its schedules and topics, and a new one
  beyond them answers `429 quota_exceeded`. All of them are off until you set
  them. They refuse only what is new: a task that is nacked, requeued or loses its
  lease always goes back to its queue, and a topic or a schedule that exists can
  be stored again. A schedule that is due while its queue is full misses that
  slot. `limits.maxSubscriptionsPerTopic` does nothing until topics have
  subscriptions. `codeq_quota_refused_total` counts the refusals, and
  `docs/limits.md` has the details
  ([#779](https://github.com/osvaldoandrade/codeq/issues/779)).
- A worker stream holds at most `limits.maxReadyPerStream` open `Ready` requests,
  1024 unless you change it, and refuses the next one with `rate_limited`. A
  worker has one open for each free slot, so this only concerns workers with a
  `Concurrency` above 1024. `0` is no limit
  ([#779](https://github.com/osvaldoandrade/codeq/issues/779)).
- Every setting under `rateLimit` has an environment variable:
  `rateLimit.worker.burstSize` is `RATE_LIMIT_WORKER_BURST_SIZE`. A limit with only
  one of its two numbers limits nothing, and the server and
  `codeq-server --validate` now warn about it
  ([#779](https://github.com/osvaldoandrade/codeq/issues/779)).
- v0.6 refuses a configuration with one of the new keys under `limits`. Set them
  once every node runs v0.7.0 or later, and remove them before a node goes back
  ([#779](https://github.com/osvaldoandrade/codeq/issues/779)).
- A task can carry `metadata`, a map of strings next to its payload, for example
  `{"owner": "billing"}`. Set it on a create, per item of a batch, on the
  producer stream (`CreateTask.metadata`) or in the Go producer client.
  `GET /tasks/{id}`, every claim, the admin listings and the worker stream
  (`Task.metadata`) return it, and it stays with the task across retries,
  deferrals and a requeue from the dead-letter queue. A task has at most 16
  entries, with keys of 1 to 64 characters from `[A-Za-z0-9._:@+-]` and values of
  at most 256 bytes. Keys that start with `codeq.` are reserved for the server.
  Any other create answers `400 invalid_request`
  ([#780](https://github.com/osvaldoandrade/codeq/issues/780)).
- `GET /v1/codeq/admin/queues/{command}/tasks` accepts `metadata.<key>=<value>`,
  once for each key, and lists the tasks that match all of them. There is no
  index for it: a request reads at most 5,000 tasks and keeps those that match,
  so a page can hold fewer tasks than `limit`, or none, and still have a
  `nextCursor`. Follow the cursor until it is absent
  ([#780](https://github.com/osvaldoandrade/codeq/issues/780)).
- During a rolling upgrade of a Raft cluster, start to send `metadata` once every
  node runs v0.7.0. An older node that leads ignores the field, and a task that
  it changes loses the metadata it had. Nothing else of the task is lost
  ([#780](https://github.com/osvaldoandrade/codeq/issues/780)).
- A task has the new field `attemptLog` with its last ten attempts: the worker,
  when it claimed the task, when and how the attempt ended, and the error. The
  outcomes are `completed`, `failed`, `nack`, `deferred`, `abandoned`,
  `lease_expired` and `cancelled`. `GET /v1/codeq/tasks/{id}` and the listings
  return it, and a requeue from the dead-letter queue keeps it. A claim does not
  return it, so what a worker receives stays small. The reason of a `defer`,
  which only the debug log had, is in it too
  ([#781](https://github.com/osvaldoandrade/codeq/issues/781)).
- A task in progress has the new field `claimedAt`, also in the answer to a
  claim ([#781](https://github.com/osvaldoandrade/codeq/issues/781)).
- The log starts at cluster version 2, which a Raft cluster reaches by itself
  once every node runs v0.7.0. The attempts before that are not in it
  ([#781](https://github.com/osvaldoandrade/codeq/issues/781)).
- `GET /v1/codeq/admin/queues/{command}/tasks` accepts `state=completed`,
  `failed` and `cancelled`, and lists the tasks that finished with that status,
  the last ones first, with the paging and the `metadata` filter of the other
  states. `failed` lists every failed task, so it shows the tasks of `dlq` in the
  order they failed. A page can hold fewer tasks than `limit`, or none, and still
  have a `nextCursor`: go on until there is none
  ([#781](https://github.com/osvaldoandrade/codeq/issues/781)).
- The three states need cluster version 2, which a Raft cluster reaches by itself
  once every node runs v0.7.0, and answer `503 feature_unavailable` below it.
  Tasks that finished before that are not listed; you can still read, requeue
  and delete them by their ID. A completed task of a topic with absolute expiry
  is not listed either, because it leaves nothing behind
  ([#781](https://github.com/osvaldoandrade/codeq/issues/781)).
- A finished task has the new field `finishedAt`
  ([#781](https://github.com/osvaldoandrade/codeq/issues/781)).
- Each finished task takes one more entry in the store until retention removes
  it. Together with the attempt log that is about 300 bytes for a task that
  finishes on its first attempt
  ([#781](https://github.com/osvaldoandrade/codeq/issues/781)).
- A schedule can spread its tasks, choose what happens to missed slots and wait
  for its last task. All three fields are optional, and a schedule without them
  fires as before
  ([#782](https://github.com/osvaldoandrade/codeq/issues/782)):
  - `jitterSeconds` (up to 3600) delays each task by a random time, so that many
    schedules of one slot do not run in the same second.
  - `catchUp` says which slots still fire after nobody led for a while: `none`,
    `one` (the first missed slot, the default) or `all`, up to `max` (10 by
    default, at most 100). There is one task for each slot that fires, also when
    the leader changes again.
  - `overlap: skip` skips a slot while the task of the slot before it is
    unfinished.
- `POST /v1/codeq/admin/schedules/{name}/run` creates one task of a schedule now
  and answers `202` with it. The slots of the schedule do not change, and a
  paused schedule runs too
  ([#782](https://github.com/osvaldoandrade/codeq/issues/782)).
- `GET /v1/codeq/admin/schedules/{name}` shows in `recentRuns` what became of the
  last ten slots and manual runs, and
  `codeq_schedule_fires_total` has the new outcomes `skipped_overlap`, `missed`
  and `manual` ([#782](https://github.com/osvaldoandrade/codeq/issues/782)).
- In the `cron` of a schedule Sunday may be `7` as well as `0`, also in lists and
  ranges (`5-7`), and the name of a schedule may have 200 characters instead of
  63 ([#782](https://github.com/osvaldoandrade/codeq/issues/782)).
- The new setting `limits.minScheduleIntervalSeconds`
  (`LIMITS_MIN_SCHEDULE_INTERVAL_SECONDS`) bounds how often a schedule may fire.
  A `PUT` of a rule with two slots closer together answers `400 invalid_request`;
  schedules already stored keep firing. The default is no bound. v0.6 refuses a
  configuration with this key: set it once every node runs v0.7.0 or later, and
  remove it before a node goes back
  ([#782](https://github.com/osvaldoandrade/codeq/issues/782)).
- These additions are the feature `schedules-v2` of cluster version 2. During a
  rolling upgrade they wait until every node runs v0.7.0: a `PUT` that uses one,
  and a run, answer `503 feature_unavailable` until then, and no history is kept.
  Schedules that use none of them work all along. `docs/schedules.md` describes
  schedules in full
  ([#782](https://github.com/osvaldoandrade/codeq/issues/782)).

### Changed

- As announced in v0.6.0, `deadLetterTopicRef` takes effect while the tenant
  has a topic with that name: each task that is dead-lettered then also becomes
  a new task of that topic, with the same payload, metadata and trace and a
  `deadLetter` block that says where it comes from. The original stays in its own
  dead-letter queue.
  Make sure that something consumes the queue of the dead-letter topic, or
  delete the topic. A topic with absolute expiry keeps its dead letters to
  itself
  ([#773](https://github.com/osvaldoandrade/codeq/issues/773)).
- `deadLetterTopicRef` is optional now. Leave it out if the dead letters are to
  stay in their own queue only. A reference to a topic that does not exist is
  accepted and has no effect until it does, and one that leads back to the topic
  itself answers `422 validation_failed`
  ([#773](https://github.com/osvaldoandrade/codeq/issues/773)).
- `codeq_dead_letter_routes_total{command,outcome}` counts the dead letters of
  the topics that name a dead-letter topic: `copied`, or in their own queue only
  because of `no_topic`, `circle` or `absolute_expiry`. The log warns of such a
  topic at most once an hour
  ([#773](https://github.com/osvaldoandrade/codeq/issues/773)).
- As announced in v0.6.0, a task that is created without `maxAttempts` gets the
  `maxAttempts` of the topic of its queue. It used to get `maxAttemptsDefault`,
  5, whatever the topic said. A create that names a value is not affected, and a
  task keeps the value it was created with, so the tasks that exist at the
  upgrade are not affected either
  ([#773](https://github.com/osvaldoandrade/codeq/issues/773)).
- As announced in v0.6.0, a create whose priority is not in the `priorityTiers`
  of the topic answers `400 invalid_request`. A create without a priority has
  priority 0, so it is refused where 0 is not a tier: let the producer name a
  priority, or add 0 to the tiers
  ([#773](https://github.com/osvaldoandrade/codeq/issues/773)).
- A `PUT` of a topic refuses 10 in `priorityTiers` with `422 validation_failed`,
  because tasks have priorities from 0 to 9. A topic that is stored with 10
  keeps working, and its 10 is read as 9
  ([#773](https://github.com/osvaldoandrade/codeq/issues/773)).
- A `PUT` of a schedule whose priority the topic of its command does not allow
  answers `422 validation_failed`. A schedule that is stored already goes on
  firing with its priority
  ([#773](https://github.com/osvaldoandrade/codeq/issues/773)).
- As announced in v0.6.0, a finished task and its result are kept for the
  `retentionSeconds` of the topic, or for 24 hours without one, counted from the
  moment the task finished. It used to be 24 hours from its creation in most
  cases, so a task that had waited for 23 hours lost its result an hour after it
  completed
  ([#773](https://github.com/osvaldoandrade/codeq/issues/773)).
- As announced in v0.6.0, dead-lettered tasks are kept for 14 days, or for the
  new `dlqRetentionSeconds` of the topic. It was about a day. Expect the
  dead-letter queues, and an alert on their size, to grow for two weeks after the
  upgrade
  ([#773](https://github.com/osvaldoandrade/codeq/issues/773)).
- Tasks that finished before the upgrade go by the old rule, and topics with
  absolute expiry do not change
  ([#773](https://github.com/osvaldoandrade/codeq/issues/773)).
- The rate limits of the API (`rateLimit.producer`, `rateLimit.worker` and
  `rateLimit.admin`) count the requests of a tenant and no longer those of a
  token, and they also count what comes over the gRPC streams. A batch create over
  HTTP still counts once; on a producer stream every create in a batch counts, and
  on a worker stream every `Ready`. A run of a schedule and a cancel count as a
  create. Over the rate, a create on a stream has `rate_limited` in its ack, and a
  `Ready` waits, so the workers get their tasks more slowly. If you set these
  limits, check that the values fit everything a tenant sends, `rateLimit.worker`
  above all: it now also bounds how many tasks, or batches of tasks, all the
  stream workers of a tenant get in a minute. The example configuration had 500
  there ([#779](https://github.com/osvaldoandrade/codeq/issues/779)).
- The Helm chart keeps its volume claims when a release is uninstalled, and when
  a later chart no longer has them. Until now `helm uninstall` deleted the claim
  with the tasks. To get rid of the data, delete the claims yourself; the README
  of the chart has the command. Upgrade to this chart before you upgrade to the
  one of v0.8.0, which deploys codeQ differently
  ([#788](https://github.com/osvaldoandrade/codeq/issues/788)).
- The server no longer prints its list of routes at every start. The lines
  started with `[GIN-debug]`, were no JSON and ignored `logLevel`. Set
  `GIN_MODE=debug` to see them; setting `GIN_MODE=release` is not needed any
  more ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).

### Deprecated

- `raft.topicCatalogProtocol` and `raft.scheduleCatalogProtocol`
  (`RAFT_TOPIC_CATALOG_PROTOCOL`, `RAFT_SCHEDULE_CATALOG_PROTOCOL`) are
  deprecated, as v0.6.0 announced: the cluster version turns the two catalogs
  on. In this release they work as before. The server logs a warning
  (`codeq_deprecated_setting`) for each one that is set, and
  `codeq-server --validate` names it. Delete them once `clusterVersion` on
  `GET /version` is 1 or above on every node
  ([#772](https://github.com/osvaldoandrade/codeq/issues/772)).

### Fixed

- A rate limit no longer forgets what a client has used up when the client is
  quiet for ten minutes. A limit that takes longer than that to refill gave it the
  whole `burstSize` again
  ([#779](https://github.com/osvaldoandrade/codeq/issues/779)).
- The server works on at most 1024 messages of a gRPC stream at a time, besides the
  open `Ready` requests, which `limits.maxReadyPerStream` bounds. So the memory that a
  stream takes is bounded. The server stops reading a stream when that many of its
  messages are unanswered, and goes on when it is done with one of them. The Go
  clients need no change. A client of your own has to read the answers while it sends,
  see
  [On the streams](https://github.com/osvaldoandrade/codeq/blob/main/docs/limits.md#on-the-streams)
  ([#779](https://github.com/osvaldoandrade/codeq/issues/779)).
- The messages of the gRPC streams take less CPU time on the server
  ([#779](https://github.com/osvaldoandrade/codeq/issues/779)).
- A trace no longer ends at the queue. A task keeps the W3C trace context of the
  request that created it, in `traceParent` and `traceState`, which existed and
  were never filled. It comes from the headers `traceparent` and `tracestate`, or
  from the new fields `traceParent` and `traceState` of a create, which win. The
  producer stream ignored its `trace_parent` and `trace_state` and now uses them.
  A value that is not valid is ignored. Workers get the context with the claimed
  task, over HTTP and in the new fields `trace_parent` and `trace_state` of the
  worker stream's `Task`. This works with `tracingEnabled` off too
  ([#780](https://github.com/osvaldoandrade/codeq/issues/780)).
- The Go worker client runs each call of a handler in a span,
  `codeq.task.handle`, that continues the trace of the task. A program that has
  set a tracer provider with `otel.SetTracerProvider` sees one more span per task
  after the upgrade, and the spans its handlers start join the trace of the
  producer and follow its sampling decision. In any other program nothing is
  recorded
  ([#780](https://github.com/osvaldoandrade/codeq/issues/780)).
- The result callback carries the trace its task was created in, whether a
  result, a batch of results, a nack or an expired lease ended the task. Until
  now it carried at most the trace of the request that ended it
  ([#780](https://github.com/osvaldoandrade/codeq/issues/780)).
- A Raft follower passes the trace context of a request on to the leader. It
  dropped the headers
  ([#780](https://github.com/osvaldoandrade/codeq/issues/780)).
- A server that stops no longer ends in a panic (`pebble: closed`) while it is at
  work: with producers or workers connected over gRPC, when a schedule is due,
  when expired subscriptions are being removed, or when a new Raft leader makes
  itself known at that moment. It finishes what is in progress before it closes
  its stores. On a single node without `fsyncOnCommit`, the panic could lose the
  last writes the server had acknowledged. Before you stop such a node for this
  upgrade, stop the producers and workers that are connected to it over gRPC
  ([#786](https://github.com/osvaldoandrade/codeq/issues/786)).
- The log and the traces no longer hold the URL of a webhook that cannot be
  reached, which can carry credentials in its path or its query. A result
  callback that was given up logged the whole URL, and the error of every failed
  attempt, in the log line of a queue-ready notification and in the spans of
  both, repeated it. They name the host now and say in fixed words what went
  wrong, such as "connection refused" or "no answer in time". If you keep logs or
  traces of failed callbacks for long, look for such URLs and replace the
  credentials they show
  ([#793](https://github.com/osvaldoandrade/codeq/issues/793)).
- A worker can complete a task without a `result`: `{"status":"COMPLETED"}` over
  HTTP and `workerclient.Completed(nil)` in Go, one task or a batch. The server
  refused that with `invalid_request`, although the Go client documents nil for
  "no payload". The client only logged a warning, so the task was delivered again
  when its lease ended and landed in the dead-letter queue after its last attempt.
  The fix is in the server and helps workers built with older clients too.
  `GET /v1/codeq/tasks/{id}/result` shows such an outcome without a `result`, and
  its callback has `"result":null`, as the one of a failed task does. `FAILED`
  still needs an `error`
  ([#795](https://github.com/osvaldoandrade/codeq/issues/795)).
- `SHA256SUMS.txt` of a release names the files as they are downloaded, so
  `shasum -a 256 -c SHA256SUMS.txt` works next to them. The names had the prefix
  `dist/`, and the check failed for everybody who tried it
  ([#800](https://github.com/osvaldoandrade/codeq/issues/800)).
- A write the server acknowledged reaches the disk shortly after, also when
  nothing else is written. Without `fsyncOnCommit`, the default, it stayed in the
  memory of the process until later writes pushed it out. On a quiet server a
  task that had been acknowledged minutes ago was lost when the process was
  killed, for example for lack of memory, and in a cluster when that happened to
  a majority of the nodes at the same time. A killed process or a power failure
  can now take the writes of about the last 100 ms, or of ten times what a sync
  takes on your disk if that is longer
  ([#837](https://github.com/osvaldoandrade/codeq/issues/837)).
- `syncIntervalMs` in `persistenceConfig` sets how often the server syncs its
  writes in the background, in milliseconds. The default is 100: at most ten
  syncs per second and shard, fewer on a disk that needs more than 10 ms for one,
  and none while nothing is written. `0` turns it off and brings the old behavior
  back. `fsyncOnCommit: true` is still the setting that loses nothing. v0.6.x does
  not start with a configuration that has this key: set it once every node runs
  v0.7.0, and remove it before you go back to v0.6.x
  ([#837](https://github.com/osvaldoandrade/codeq/issues/837)).
- A server whose disk fails a background sync logs
  `codeq_storage_sync_failed` and exits, instead of acknowledging writes it can
  no longer keep. The metrics `codeq_storage_sync_total{outcome}` and
  `codeq_storage_sync_duration_seconds` describe the syncs.
  [Storage safety](https://github.com/osvaldoandrade/codeq/blob/main/docs/storage-safety.md#when-an-acknowledged-write-is-on-the-disk)
  says what each setting can lose
  ([#837](https://github.com/osvaldoandrade/codeq/issues/837)).
- A Raft leader keeps sending entries to a follower that refused some, answered
  too late or knew a newer term. When such an answer came at a bad moment, the
  follower got heartbeats but no more entries until the leader changed. The
  cluster then had one copy less than it seemed to have, with three nodes the
  loss of the other follower stopped it, and the leader hung when it was stopped
  ([#849](https://github.com/osvaldoandrade/codeq/issues/849)).
- A Go worker goes on after the server has refused a claim. Each refusal cost it
  a slot for good. Once all were gone it got no more tasks, while its stream stayed
  open and `Run` did not return. In a Raft cluster with one shard, the default,
  that happened to every worker whose node did not lead, and to the others when the
  leader changed. Now a slot asks again after `Config.IdleBackoff`, which doubles up
  to 5 seconds, and a worker goes to work when its node becomes the leader. It logs
  once that it has to wait and once that tasks come again. This is a fix of
  `pkg/workerclient`: build your workers with this version, whatever the version of
  the server is
  ([#860](https://github.com/osvaldoandrade/codeq/issues/860)).
- `workerclient.Client.Run` returns the error `forbidden` when the token lacks the
  scope `codeq:claim`. Such a worker went silent, and now it ends. Give its token
  the scope, see
  [Scopes](https://github.com/osvaldoandrade/codeq/blob/main/docs/security/scopes.md#working-on-tasks)
  ([#860](https://github.com/osvaldoandrade/codeq/issues/860)).
- Numbers in the payload and in the result of a task keep all their digits. A
  create over HTTP, and a result over HTTP or on the worker stream, turned them
  into doubles. That changed whole numbers above 2^53, such as IDs of 64 bits,
  without an error: a worker got `1234567890123456800` in place of
  `1234567890123456789`. Now everybody gets the number as it was written, `1.10`
  included, and `codeq task create --payload` sends it that way. Tasks and results
  that are stored already stay as they are. A result with a number that no double
  can hold, such as `1e400`, is still refused with `invalid_request`; in a batch
  that is now the answer for this item only
  ([#870](https://github.com/osvaldoandrade/codeq/issues/870)).

### Announced for the next release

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

## [0.6.0] - 2026-12-25

### Security

- A worker token must name its subject (`sub`), because a lease belongs to a
  worker with a name. The worker routes answer `401 unauthorized` to a token
  without one. On the worker stream `worker_id` in `Hello` can name the worker
  instead, and a session with neither is refused with `UNAUTHENTICATED`. If your
  workers use a custom authentication provider, check that it sets
  `Claims.Subject`; the `static` provider always does
  ([#768](https://github.com/osvaldoandrade/codeq/issues/768)).
- A topic-controller token (`codeq:topics:manage`) opens no stream. The producer
  stream and the worker stream refuse it with `PERMISSION_DENIED`
  ([#768](https://github.com/osvaldoandrade/codeq/issues/768)).
- A blank entry in the `eventTypes` of a token grants nothing. A token with only
  blank entries is refused on the worker routes and on the worker stream, like one
  without `eventTypes`, and a blank entry next to a command is ignored
  ([#768](https://github.com/osvaldoandrade/codeq/issues/768)).

### Breaking changes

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

### Added

- `POST /v1/codeq/tasks/{id}/defer` gives back a task the worker did not run,
  with `{"delaySeconds": n, "reason": "..."}`, and the delivery does not count
  against `maxAttempts`. It answers
  `{"status":"deferred","delaySeconds":n,"deferrals":k}`. Only the lease holder
  may call it, the scope `codeq:nack` is enough, and the delay and the errors
  are those of `nack`. A server older than v0.6.0 answers `404` without the
  code `task_not_found`, which lets a client fall back to `nack`. The worker
  stream has `Defer` and `DeferAck`, and the Go worker client a `Defer` result
  ([#761](https://github.com/osvaldoandrade/codeq/issues/761)).
- `abandon` does not count as a delivery either: it is a `defer` without a
  delay ([#761](https://github.com/osvaldoandrade/codeq/issues/761)).
- A task has the new fields `deferrals`, how often it was given back without
  counting, and `maxDeferrals`, how often it may be. Set `maxDeferrals` on a
  create, on the producer stream or in the Go producer client; without it the
  task follows the new server setting `maxDeferralsDefault`
  (`MAX_DEFERRALS_DEFAULT`), 1000 by default. Past the bound `defer` and
  `abandon` count like a nack, and a task dead-lettered this way has the error
  `MAX_DEFERRALS`. This also ends the loop of a task that was claimed and
  abandoned forever
  ([#761](https://github.com/osvaldoandrade/codeq/issues/761)).
- During a rolling upgrade of a Raft cluster, use `defer` and `maxDeferrals`
  once every node runs v0.6.0. While an older node leads, `defer` answers
  `404`, and a task that node writes loses both fields: its count starts again
  and its bound is the server's
  ([#761](https://github.com/osvaldoandrade/codeq/issues/761)).
- The metric `codeq_task_deferred_total{command}` counts the deliveries that
  were given back without counting
  ([#761](https://github.com/osvaldoandrade/codeq/issues/761)).
- `nack` accepts `"backoff": true`: the server chooses the delay from its
  backoff policy (`backoffPolicy`, `backoffBaseSeconds`, `backoffMaxSeconds`)
  and the attempts of the task, as it does for an expired lease, and answers
  the delay it applied. `delaySeconds` must then be absent or 0; otherwise the
  answer is `400 invalid_request`. Without the field nothing changes, and
  `delaySeconds: 0` still makes the task claimable at once. The worker stream
  has `Nack.backoff` and the Go worker client a `NackWithBackoff` result. An
  older node ignores the field and requeues the task without a delay, so use it
  once every node runs v0.6.0
  ([#763](https://github.com/osvaldoandrade/codeq/issues/763)).
- A token can carry the one administrative scope it needs in place of
  `codeq:admin`: `codeq:schedules:manage` for the recurring schedules,
  `codeq:queues:read` for the counters and task listings of the queues, and
  `codeq:dlq:manage` to requeue, delete and clean up tasks. It may carry
  several. `codeq:admin` and the role `ADMIN` open all of these routes as
  before. `docs/security/scopes.md` lists every scope and the routes it opens
  ([#768](https://github.com/osvaldoandrade/codeq/issues/768)).
- `GET /v1/codeq/admin/queues?allTenants=true` lists the queues of every
  tenant. It needs the new scope `codeq:operator`, which no other scope and no
  role includes. Give it only to whoever runs the installation
  ([#768](https://github.com/osvaldoandrade/codeq/issues/768)).
- One token can create tasks and work on them. The worker routes and the worker
  stream accept a token of the producer validator when it carries worker scopes,
  such as `codeq:claim`, and a command grant in `eventTypes`. If your identity
  provider already puts both into the tokens of producers, those tokens can
  consume once you upgrade
  ([#768](https://github.com/osvaldoandrade/codeq/issues/768)).
- Upgrade every node of a cluster before you issue tokens that depend on any of
  this: an older node refuses them, and ignores `allTenants=true`
  ([#768](https://github.com/osvaldoandrade/codeq/issues/768)).
- `codeq-server --validate` checks the configuration, the file and the
  environment, without starting the server or opening a store or a port. It
  prints every error at once and exits with status 1, or prints the effective
  configuration as YAML, with its secrets masked, and exits with status 0
  ([#770](https://github.com/osvaldoandrade/codeq/issues/770)).
- The environment can now be set with `CODEQ_ENV`, as with `env` in the
  configuration file. The value is `dev` or `prod`, and the server logs it when
  it starts. The production compose file and the bundles that `codeq install`
  writes for the sizes `small`, `medium` and `large` set `prod`
  ([#770](https://github.com/osvaldoandrade/codeq/issues/770)).
- For programs that build their own server: `server.Main` is the main function
  of a server binary, with `--validate`, and `server.Validate` is the check
  alone. `config.Check` loads and validates in one pass. What is wrong with a
  configuration is reported as `config.UnknownKeyError`, `config.FileError`,
  `config.EnvError` and `config.ValueError`, joined in one error
  ([#770](https://github.com/osvaldoandrade/codeq/issues/770)).

### Changed

- Every failed task is dead-lettered. A result submitted with
  `status: FAILED`, alone, in a batch or on the worker stream, now puts the
  task in the dead-letter queue, as exhausted attempts and an expired last
  lease already did: `state=dlq` lists it, the `dlq` count includes it, and
  the single and the bulk requeue return it to ready without attempts, error
  or result. Expect the count, and an alert on it, to show business failures
  as well. A task that failed by its result before the upgrade has no
  dead-letter entry and gets none: it stays readable by its ID until its
  retention ends, and a requeue answers `409 task_not_in_dlq`. The same holds
  for one that an older node completes while it leads during a rolling upgrade
  ([#762](https://github.com/osvaldoandrade/codeq/issues/762)).
- `nack` accepts `"retryable": false`, which dead-letters the task at once with
  the reason given, whatever its attempts. Without the field nothing changes.
  The worker stream has `Nack.retryable`, which is `true` when absent. An older
  node ignores the field, so use it once every node runs v0.6.0
  ([#762](https://github.com/osvaldoandrade/codeq/issues/762)).
- The webhook of a task is called whenever its last lease runs out. It was
  called when the background sweep found the expired lease, and not when a claim
  on the same queue found it first, so a queue with waiting workers often failed
  a task without telling its producer
  ([#762](https://github.com/osvaldoandrade/codeq/issues/762)).
- `codeq_task_completed_total` has the new label `reason`. It is empty for a
  completed task and says why a failed one was dead-lettered: `MAX_ATTEMPTS`,
  `LEASE_EXPIRED`, `MAX_DEFERRALS`, `NOT_RETRYABLE` or `FAILED_RESULT`. A query
  that needs one series per command and status has to sum over it
  ([#762](https://github.com/osvaldoandrade/codeq/issues/762)).
- A worker that waits gets a new task within milliseconds. A claim with
  `waitSeconds` used to look for a task every 250 ms and a `Ready` on the
  worker stream every 50 ms. Both now sleep until a task becomes ready or a
  delayed task is due, so idle workers cost next to nothing: each one looks
  again every 5 seconds as a safeguard. The new metric
  `codeq_claim_attempts_total` counts the attempts by `outcome` (`claimed`,
  `empty`, `error`)
  ([#764](https://github.com/osvaldoandrade/codeq/issues/764)).
- A `Ready` on the worker stream waits until there is a task for it or the
  worker closes its side of the stream. The server used to drop it without
  an answer after about 30 seconds, and that slot of a Go worker then got no
  more tasks. If your own client sends `Ready` again after a silence, stop
  doing so: each `Ready` the server holds now gets its own task
  ([#764](https://github.com/osvaldoandrade/codeq/issues/764)).
- A claim with `waitSeconds` that moves to a new Raft leader in the middle of
  its wait waits there only for the time that is left. It used to start
  over, so a client could wait almost twice as long as it asked
  ([#764](https://github.com/osvaldoandrade/codeq/issues/764)).
- A claim whose worker went away before the answer was sent is taken back: the
  task can be claimed again at once and the lost delivery counts as a deferral,
  not against `maxAttempts`. Until now the task stayed `IN_PROGRESS` until its
  lease ended. This covers `/tasks/claim`, long polls included, every task of
  `/tasks/claim/batch`, and both kinds of assignment on the worker stream. It is
  best effort: an answer lost after the server sent it still waits for the
  lease ([#765](https://github.com/osvaldoandrade/codeq/issues/765)).
- A batch claim on the worker stream delivers the tasks it has when one storage
  shard fails. They were leased, and the stream answered only the error
  ([#765](https://github.com/osvaldoandrade/codeq/issues/765)).

### Deprecated

- `allowProducerAsWorker` (`ALLOW_PRODUCER_AS_WORKER`) is deprecated, and v0.7.0
  removes it. It lets every producer token of the installation consume. Give the
  tokens that consume the worker scopes they use and `eventTypes`, then turn it
  off; `docs/security/scopes.md` has the steps. Until then it works as before,
  and the server logs one warning at startup, with the event
  `codeq_deprecated_setting`. `codeq install` no longer turns it on for the size
  `dev`, whose token is a worker's without it
  ([#768](https://github.com/osvaldoandrade/codeq/issues/768)).

### Removed

- The metric `codeq_upcoming_refusal_total` and the log event
  `codeq_upcoming_refusal` are gone. v0.5.16 used them to announce the
  requests that this release refuses. Remove them from your dashboards and
  alerts: a request over a limit is now answered with an error, see
  `docs/limits.md`
  ([#767](https://github.com/osvaldoandrade/codeq/issues/767)).

### Fixed

- The retention sweep and `POST /admin/tasks/cleanup` remove the dead-letter
  entry of a task together with the task. They left it behind, so the `dlq`
  count of a queue kept growing with tasks that no longer existed, and an alert
  on it fired for them. Entries that an older release left behind go with the
  next bulk requeue of that queue
  ([#744](https://github.com/osvaldoandrade/codeq/issues/744)).
- The jitter of `exp_full_jitter`, the default, and `exp_equal_jitter` is
  random. Every delay was drawn from a new source with the same seed, so tasks
  that failed together got equal delays and retried together
  ([#763](https://github.com/osvaldoandrade/codeq/issues/763)).
- The exponential backoff policies stay at `backoffMaxSeconds` for a task with
  more than about sixty attempts. The delay no longer fitted an integer, which
  on amd64 requeued such a task without a delay or, with `exp_equal_jitter`,
  made the server panic
  ([#763](https://github.com/osvaldoandrade/codeq/issues/763)).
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
- A restarted Raft voter continues from what its store holds instead of
  applying its log again. Its reads no longer go back in time, and when it is
  elected it serves writes as soon as it has applied what it missed, not after
  a replay that grew with the log
  ([#813](https://github.com/osvaldoandrade/codeq/issues/813)).
- The first start after the upgrade still applies the log once, because
  releases before v0.6.0 do not record how far a store is. Going back to one of
  them works as before: when this release starts again it sees that another one
  has opened the store, and applies the log once more. The server log names
  what a start did (`codeq_raft_resumed` or `codeq_raft_replay`) and
  [storage safety](https://github.com/osvaldoandrade/codeq/blob/main/docs/storage-safety.md#restart-of-a-raft-voter)
  describes it
  ([#813](https://github.com/osvaldoandrade/codeq/issues/813)).
- A result the server acknowledged is final. When a worker submitted its result
  just as its lease ran out, the requeue of that lease could still be written
  after it: the task ran again and the second result replaced the first. In a
  rarer case the task stayed `PENDING` in no queue, and no claim ever found it.
  All changes of one task now happen one after the other on the leader
  ([ADR 0028](docs/adr/0028-one-change-of-a-task-at-a-time.md),
  [#818](https://github.com/osvaldoandrade/codeq/issues/818)).
- A task that became ready at the moment an administrator asked to requeue or
  delete it, because its worker gave it back or its delay ended, could stay out
  of reach of every claim until a restart or a change of leader. The request was
  refused or did nothing, and the task was `PENDING` in its queue
  ([#818](https://github.com/osvaldoandrade/codeq/issues/818)).
- A result and the end of its task are written together. A failure between the
  two used to leave a stored result on a task that was not finished
  ([#818](https://github.com/osvaldoandrade/codeq/issues/818)).
- The holder of a lease that has run out can still submit its result, as long as
  the task has not been requeued. After that the answer is
  `task_not_in_progress`
  ([#818](https://github.com/osvaldoandrade/codeq/issues/818)).
- A lease never ends early. `leaseUntil` has whole seconds and is now rounded
  up; it used to be cut, so a lease could end up to a second before its time
  ([#818](https://github.com/osvaldoandrade/codeq/issues/818)).
- In a batch of results that names a task twice, the first result counts and the
  second answers `task_not_in_progress`. Both used to be acknowledged, and the
  second replaced the first
  ([#818](https://github.com/osvaldoandrade/codeq/issues/818)).
- `pkg/domain` no longer has `TaskCompleteUpdate` and `TaskDeleteInfo`. Only the
  storage of the server used them
  ([#818](https://github.com/osvaldoandrade/codeq/issues/818)).
- Commands stored before v0.6.0 may have a slash in their name, and the queue
  of one can look like a part of another: the entries of `jobs/acme/dlq/x` lie
  among the dead letters of the command `jobs` of the tenant `acme`. They were
  counted and listed with that queue, even if they were another tenant's, and
  a requeue of its dead letters or the repair of its expired leases could take
  them out of the index, after which no worker got the task once the server
  had started again. Every operation on a queue now leaves the entries of
  others alone
  ([#828](https://github.com/osvaldoandrade/codeq/issues/828)).
- `GET /v1/codeq/admin/queues` shows a tenant its queues of commands stored
  before v0.6.0 whose name has a slash, such as `reports/daily`. They were
  missing from the list, while the view of an operator across tenants had them.
  A queue of such a name that comes up later shows within a minute
  ([#828](https://github.com/osvaldoandrade/codeq/issues/828)).
- A task created under the ID of a task that was deleted while it waited is
  delivered once, by its own queue and not before its own delay ends. With
  another command it used to go to a worker of the old command, and the workers
  of its own command never got it. With the same command it was still counted as
  ready after its claim, until a restart or a change of leader
  ([#839](https://github.com/osvaldoandrade/codeq/issues/839)).
- The first claim after many waiting tasks were deleted gets the next task. A
  claim used to spend its inspection limit or its batch size on the deleted
  ones, so a client that polls got empty answers while a task was ready: about
  a hundred after 20,000 deletions, and more with batch claims
  ([#839](https://github.com/osvaldoandrade/codeq/issues/839)).

### Announced for the next release

- From v0.7.0 a claim for which neither the request nor the `eventTypes` of the
  token names a command gets `400 invalid_request`. Today a claim without commands
  under a grant with `*` is for `GENERATE_MASTER` and `GENERATE_CREATIVE`; then `*`
  no longer stands for any command there. Name the commands now: in each claim
  (`commands` over HTTP and in `Ready`, `Commands` in the Go client), or in
  `eventTypes` in place of `*`. Nothing changes for a grant without `*`. The server
  logs a warning about the claims to change, at most once an hour for each tenant,
  with the event `codeq_deprecated_claim`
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
