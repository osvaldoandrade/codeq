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
