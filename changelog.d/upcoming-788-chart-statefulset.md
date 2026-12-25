- From v0.8.0 the Helm chart deploys a `StatefulSet` in place of the
  `Deployment`, `replicaCount` is 1 for a single node and 3 or 5 for a Raft
  cluster, and `autoscaling` is gone: a data directory belongs to one process.
  Install the chart of v0.7.0 first, because it makes Helm keep the volume with
  your tasks. If you set `replicaCount` above 1 or `autoscaling.enabled: true`,
  go back to one replica now; today such pods share one volume, and only one of
  them can open it
  ([#788](https://github.com/osvaldoandrade/codeq/issues/788)).
