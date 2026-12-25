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
