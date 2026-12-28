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
  not, so under load a new node can fall behind. Before you stop the next node, wait
  until the new one has caught up, or writes can stand still until it has
  ([how to see it](https://github.com/osvaldoandrade/codeq/blob/main/docs/upgrading.md#rolling-upgrade-of-a-raft-cluster)).
  A node that goes back to v0.7.0 no longer syncs unless `fsyncOnCommit` is `true`,
  and refuses the tasks of a topic with `absoluteExpiry`
  ([#787](https://github.com/osvaldoandrade/codeq/issues/787)).
