- A forgotten pause is easier to notice. The gauge `codeq_queue_paused{command}` is 1
  while a queue is paused, and `GET /v1/codeq/admin/queues` has an entry
  `codeq:q:<command>:<tenant>:paused` for it. One of the alerts in
  `deploy/observability` fires when a queue has been paused for a day
  ([#789](https://github.com/osvaldoandrade/codeq/issues/789)).
