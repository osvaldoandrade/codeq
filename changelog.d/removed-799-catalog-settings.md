- `raft.topicCatalogProtocol` and `raft.scheduleCatalogProtocol`
  (`RAFT_TOPIC_CATALOG_PROTOCOL`, `RAFT_SCHEDULE_CATALOG_PROTOCOL`) are gone, and the
  server does not start with one of them. The cluster version turns topics and schedules on
  by itself. Before you upgrade, look at `clusterVersion` on `GET /version` of your nodes.
  At 1 or above, delete the settings. At 0, topics and schedules work only because of the
  settings and answer `503 feature_unavailable` without them, so find out first [why the
  version does not
  rise](https://github.com/osvaldoandrade/codeq/blob/main/docs/upgrading.md#when-the-version-does-not-rise).
  `codeq-server --validate` of the new release names the settings that you have. A node
  without Raft never needed them
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
- In Go, `config.RaftConfig` no longer has `TopicCatalogProtocol` and
  `ScheduleCatalogProtocol`
  ([#799](https://github.com/osvaldoandrade/codeq/issues/799)).
