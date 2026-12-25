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
