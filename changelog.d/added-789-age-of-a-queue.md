- `codeq_queue_oldest_ready_age_seconds{command}` says how long the task that waits
  longest in a queue has been ready. It grows while the workers do not keep up, also
  when none of them takes a task any more, which no histogram can show
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
