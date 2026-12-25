- From v0.8.0 the server ignores `raft.topicCatalogProtocol` and
  `raft.scheduleCatalogProtocol`; the cluster version alone turns queue topics
  and recurring schedules on. Before you upgrade to it, check that
  `clusterVersion` on `GET /version` is 1 or above on every node, and delete
  the two settings. A cluster that stays at version 0 names the reason in the
  log of its leader (`the cluster version cannot rise yet`); most often a node
  has no entry in `raft.peerHTTPAddrs`
  ([#772](https://github.com/osvaldoandrade/codeq/issues/772)).
