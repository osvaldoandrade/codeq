- `maxDispatchPerSecond` in the policy of a topic is how many tasks of its queue
  are delivered per second in the long run, and `dispatchBurst` how many may go
  out at once after a quiet time (default: what the rate allows in one second,
  and at least one task). A claim over the rate finds the queue empty and waits,
  and gets its task when the next one is due. The rate is kept in memory, so a
  new leader starts with a full burst. Below cluster version 2 a policy with
  these fields is refused with `503` `feature_unavailable`
  ([#778](https://github.com/osvaldoandrade/codeq/issues/778)).
- `GET /v1/codeq/admin/queues/{command}` adds `maxDispatchPerSecond` and
  `throttled`, and the new metric `codeq_dispatch_throttled_total{command}` counts
  the claims that the rate held back
  ([#778](https://github.com/osvaldoandrade/codeq/issues/778)).
