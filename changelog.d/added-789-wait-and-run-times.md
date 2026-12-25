- Two histograms tell how long tasks wait for a worker and how long they take, per
  command. `codeq_task_wait_seconds` is the time that a task was ready before it was
  claimed, and `codeq_task_run_seconds` the time from the claim to the result or the
  nack. A task that is delivered again counts again. What each of them leaves out is
  in [How long tasks wait and run](https://github.com/osvaldoandrade/codeq/blob/main/docs/observability.md#how-long-tasks-wait-and-run)
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
