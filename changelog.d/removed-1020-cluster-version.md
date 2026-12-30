- The cluster version is gone. Every feature works from the first request to a
  cluster: no route answers `503` `feature_unavailable` because a node may run an
  earlier release, and nothing is kept back until every node runs this one. A
  cluster does not run builds of two data formats, so there is nothing to wait for
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- `raft.maxClusterVersion` and `RAFT_MAX_CLUSTER_VERSION` are gone. The server does
  not start with the setting in its file; delete it. There is no way back to an
  earlier release with the same data directory
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- `GET /version` no longer returns `clusterVersion`, `minClusterVersion`,
  `maxClusterVersion` and `pinnedClusterVersion`. It returns `dataFormatVersion`,
  the format of the data that the build reads and writes, and `formed`, which is
  true once the cluster has its ID. `adminclient.ServerVersion` has
  `DataFormatVersion` and `Formed` in place of the four fields, and the web console
  shows the data format. A program that read `clusterVersion` to see whether a
  feature is on needs no check any more
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- A new cluster gets its ID once its leader has heard from every member, as before.
  Until then `POST /v1/codeq/admin/cluster/backup`, `GET` and
  `POST /v1/codeq/admin/cluster/members`, `DELETE /v1/codeq/admin/cluster/members/{id}`
  without `force` and `POST /v1/codeq/admin/cluster/transfer` answer `503`
  `feature_unavailable` with `the cluster has no ID yet`. The leader logs
  `the cluster cannot get its record yet` with what it waits for
  ([the ID of the cluster](https://github.com/osvaldoandrade/codeq/blob/main/docs/cluster-operations.md#the-id-of-the-cluster),
  [#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- The manifest of a backup has no `clusterVersion`
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- The server no longer warns about a schedule whose command the rule for command
  names refuses (`codeq_schedule_old_command`), and reads no task, schedule,
  topic, idempotency key or queue entry in a form that only an earlier release
  wrote ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
- `make test-upgrade` and the job `upgrade` of CI are gone, with the scenarios that
  ran two releases in one cluster
  ([#1020](https://github.com/osvaldoandrade/codeq/issues/1020)).
