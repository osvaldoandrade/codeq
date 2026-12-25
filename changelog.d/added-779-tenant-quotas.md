- Quotas bound what one tenant keeps on the server. `limits.maxQueuedPerQueue` is
  for the tasks that wait in one queue, which is one command of the tenant, and a
  create beyond it answers `429 queue_full`. `limits.maxSchedulesPerTenant` and
  `limits.maxTopicsPerTenant` are for its schedules and topics, and a new one
  beyond them answers `429 quota_exceeded`. All of them are off until you set
  them. They refuse only what is new: a task that is nacked, requeued or loses its
  lease always goes back to its queue, and a topic or a schedule that exists can
  be stored again. A schedule that is due while its queue is full misses that
  slot. `limits.maxSubscriptionsPerTopic` does nothing until topics have
  subscriptions. `codeq_quota_refused_total` counts the refusals, and
  `docs/limits.md` has the details
  ([#779](https://github.com/osvaldoandrade/codeq/issues/779)).
- A worker stream holds at most `limits.maxReadyPerStream` open `Ready` requests,
  1024 unless you change it, and refuses the next one with `rate_limited`. A
  worker has one open for each free slot, so this only concerns workers with a
  `Concurrency` above 1024. `0` is no limit
  ([#779](https://github.com/osvaldoandrade/codeq/issues/779)).
- Every setting under `rateLimit` has an environment variable:
  `rateLimit.worker.burstSize` is `RATE_LIMIT_WORKER_BURST_SIZE`. A limit with only
  one of its two numbers limits nothing, and the server and
  `codeq-server --validate` now warn about it
  ([#779](https://github.com/osvaldoandrade/codeq/issues/779)).
- v0.6 refuses a configuration with one of the new keys under `limits`. Set them
  once every node runs v0.7.0 or later, and remove them before a node goes back
  ([#779](https://github.com/osvaldoandrade/codeq/issues/779)).
