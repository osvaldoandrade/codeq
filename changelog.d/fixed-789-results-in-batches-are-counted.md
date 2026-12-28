- `codeq_task_completed_total` and `codeq_task_processing_latency_seconds` count
  every result. Those that came with `POST /v1/codeq/tasks/batch/results`, or
  several at once on a worker stream (`Config.BatchSize` of the Go worker client),
  were missing. With the upgrade the rates of both go up where workers send
  batches ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
