- `maxConsumers` in the policy of a topic is applied: it is the most tasks of the
  queue that may be in progress at once. A claim over it finds the queue empty
  and waits, and the end of a task wakes it. Until now the field was stored and
  had no effect, so check its value on your topics before you upgrade. Zero, or
  no topic, is no limit. A Raft cluster applies it from cluster version 2 on,
  which it reaches once every node runs v0.7.0 or later
  ([#776](https://github.com/osvaldoandrade/codeq/issues/776)).
- The new setting `limits.tenantMaxInFlight` (`LIMITS_TENANT_MAX_IN_FLIGHT`) is
  the most tasks one tenant may have in progress in all its queues together. The
  default of 0 is no limit. v0.6.x refuses a configuration file with a key it
  does not know: add the key once every node runs v0.7.0 or later, and remove it
  before a node goes back. The environment variable does no harm there
  ([#776](https://github.com/osvaldoandrade/codeq/issues/776)).
- `GET /v1/codeq/admin/queues/{command}` adds `inFlight`, `maxInFlight` and,
  with a limit per tenant, `tenantInFlight` and `tenantMaxInFlight`. A node that
  leads no shard leaves them out. The new metric `codeq_queue_inflight{command}`
  reports the tasks in progress
  ([#776](https://github.com/osvaldoandrade/codeq/issues/776)).
