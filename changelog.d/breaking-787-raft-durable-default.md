- A server with `raft.enabled: true` syncs every commit to disk, unless
  `fsyncOnCommit` in `persistenceConfig` is `false`. A cluster keeps every write it
  has acknowledged, even when all of its nodes crash or lose their power at once,
  and a node no longer forgets a vote it gave. A write now waits for the disks of a
  majority, so throughput depends on how fast they sync. To keep what v0.7.0 does,
  set `fsyncOnCommit: false` on every node; the server then logs a warning when it
  starts (event `codeq_raft_unsynced`). Nothing changes for a server without Raft,
  nor for one that sets `fsyncOnCommit`
  ([what a crash can take](https://github.com/osvaldoandrade/codeq/blob/main/docs/storage-safety.md#when-an-acknowledged-write-is-on-the-disk),
  [#787](https://github.com/osvaldoandrade/codeq/issues/787)).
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
