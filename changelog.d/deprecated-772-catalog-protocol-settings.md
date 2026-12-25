- `raft.topicCatalogProtocol` and `raft.scheduleCatalogProtocol`
  (`RAFT_TOPIC_CATALOG_PROTOCOL`, `RAFT_SCHEDULE_CATALOG_PROTOCOL`) are
  deprecated, as v0.6.0 announced: the cluster version turns the two catalogs
  on. In this release they work as before. The server logs a warning
  (`codeq_deprecated_setting`) for each one that is set, and
  `codeq-server --validate` names it. Delete them once `clusterVersion` on
  `GET /version` is 1 or above on every node
  ([#772](https://github.com/osvaldoandrade/codeq/issues/772)).
