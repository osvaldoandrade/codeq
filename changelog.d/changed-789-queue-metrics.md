- `codeq_queue_tasks{command,state}` replaces the gauge `codeq_queue_depth`. It says
  how many tasks of a queue are `ready`, `delayed`, `in_progress` and dead letters
  (`dlq`), as `GET /v1/codeq/admin/queues/{command}` does. In dashboards and alerts,
  write `sum by (command) (codeq_queue_tasks{state="ready"})` instead of
  `codeq_queue_depth{queue="ready"}`: every node reports the shards that it leads, so
  the sum over the nodes is the number in the cluster. See
  [Queues](https://github.com/osvaldoandrade/codeq/blob/main/docs/observability.md#queues)
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
