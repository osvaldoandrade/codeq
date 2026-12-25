- From v0.7.0 a data directory records the number of shards it was created with,
  and the server refuses to start with another `numShards`. Today it starts, and
  the tasks stored under the old number cannot be reached. If you changed
  `numShards` on a directory that held data, set it back before you upgrade
  ([#772](https://github.com/osvaldoandrade/codeq/issues/772)).
- From v0.7.0 the settings `raft.topicCatalogProtocol` and
  `raft.scheduleCatalogProtocol` are deprecated: the cluster finds out by itself
  when every node can use a feature. They keep working in v0.7.0
  ([#772](https://github.com/osvaldoandrade/codeq/issues/772)).
