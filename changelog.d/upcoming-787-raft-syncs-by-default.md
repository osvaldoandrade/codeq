- From v0.8.0 a server with `raft.enabled: true` syncs every commit to disk
  unless `fsyncOnCommit` is set to `false`. Today it does so only with
  `fsyncOnCommit: true`, and without it a power failure on several nodes at once
  can take acknowledged writes. A commit then waits for the disks of a majority,
  so throughput depends on how fast they sync. Try `fsyncOnCommit: true` in
  `persistenceConfig` before you upgrade, or set it to `false` to keep what you
  have. Nothing changes for a server without Raft
  ([#787](https://github.com/osvaldoandrade/codeq/issues/787)).
