# Changelog

What changed in each release of codeQ, newest first, in the layout of
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/). A release that comes
before an incompatible change announces it under "Announced for the next
release"; [UPGRADING.md](UPGRADING.md) says what to do about it.

The sections are built at release time from the fragments that pull requests
add to [`changelog.d/`](changelog.d/README.md). A pull request adds a fragment
and leaves this file alone.

## [0.8.0-rc.1] - 2026-12-28

This candidate is made early, to try out how codeQ is built, signed and published
from v0.8.0 on. It has only a part of what v0.8.0 will have. Do not use it for data
that you want to keep: what the cluster version 3 means can still change, so a data
directory that this candidate has written may not open with v0.8.0.

### Breaking changes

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
  release on it keeps what it acknowledges. A node that goes back to v0.7.0 no
  longer syncs unless `fsyncOnCommit` is `true`, and refuses the tasks of a topic
  with `absoluteExpiry`
  ([#787](https://github.com/osvaldoandrade/codeq/issues/787)).

### Added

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

### Changed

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
