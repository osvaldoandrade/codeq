- From v0.8.0 the gauge `codeq_queue_depth` is deprecated, and
  `codeq_queue_tasks` replaces it. The old one is adjusted in memory when a task
  is created, claimed or requeued from the dead letters, so it is wrong after a
  restart, a `nack` or a change of the Raft leader. The new one has the counts of
  the store, for the states `ready`, `delayed`, `in_progress` and `dlq`. v0.8.0
  has both; change your dashboards and alerts then
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
