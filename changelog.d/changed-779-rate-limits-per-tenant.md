- The rate limits of the API (`rateLimit.producer`, `rateLimit.worker` and
  `rateLimit.admin`) count the requests of a tenant and no longer those of a
  token, and they also count what comes over the gRPC streams. A batch create over
  HTTP still counts once; on a producer stream every create in a batch counts, and
  on a worker stream every `Ready`. A run of a schedule and a cancel count as a
  create. Over the rate, a create on a stream has `rate_limited` in its ack, and a
  `Ready` waits, so the workers get their tasks more slowly. If you set these
  limits, check that the values fit everything a tenant sends, `rateLimit.worker`
  above all: it now also bounds how many tasks, or batches of tasks, all the
  stream workers of a tenant get in a minute. The example configuration had 500
  there ([#779](https://github.com/osvaldoandrade/codeq/issues/779)).
