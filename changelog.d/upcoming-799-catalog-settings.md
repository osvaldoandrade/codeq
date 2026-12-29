- v1.0.0 does not start with `raft.topicCatalogProtocol` or
  `raft.scheduleCatalogProtocol`, as a key or as a variable. Since v0.7.0 the cluster
  version turns topics and schedules on by itself. Delete both settings once
  `clusterVersion` on `GET /version` is 1 or above; `codeq-server --validate` names the
  ones you have. v0.7.0 announced that v0.8.0 ignores them, but v0.8.0 and this release
  still obey them
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
